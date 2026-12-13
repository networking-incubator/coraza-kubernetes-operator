/*
Copyright Coraza Kubernetes Operator contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"time"

	rbacv3 "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/xds"
)

// -----------------------------------------------------------------------------
// Engine Controller - RBAC
// -----------------------------------------------------------------------------

// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=engines,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=engines/finalizers,verbs=update
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=engines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesets,verbs=get;list;watch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesets/status,verbs=get
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch

// -----------------------------------------------------------------------------
// EngineReconciler
// -----------------------------------------------------------------------------

// EngineReconciler reconciles an Engine object
type EngineReconciler struct {
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Metrics  *CorazaMetrics

	client.Client
	APIReader     client.Reader
	istioRevision string
	// xdsConfig carries the ECDS endpoint and CA material injected into the
	// EnvoyFilter.
	xdsConfig ECDSConfig
	// assetBaseURL is the base URL Envoy fetches the WASM asset from. The
	// bundled module is served at <assetBaseURL>/wasm/<sha256>.wasm.
	assetBaseURL      string
	operatorNamespace string
	renderCache       engineRenderCache
	wafLogCollector   wafLogCollectorConfig
	// Limits bounds the configuration an Engine may accept. Acceptance must
	// reject content the ECDS serving plane could not deliver.
	Limits xds.Limits
}

const (
	engineTargetIndex     = "spec.target"
	engineRuleSetIndex    = "spec.ruleSet.name"
	engineTargetNameIndex = "spec.target.name"
)

// engineNameLabel associates managed resources with their owning Engine.
const engineNameLabel = "waf.k8s.coraza.io/engine-name"

// engineTargetKey returns the composite index key for an Engine's target.
func engineTargetKey(targetType wafv1alpha1.EngineTargetType, name string) string {
	return string(targetType) + "/" + name
}

func engineRuleSetIndexValues(obj client.Object) []string {
	name := obj.(*wafv1alpha1.Engine).Spec.RuleSet.Name
	if name == "" {
		return nil
	}
	return []string{name}
}

func engineTargetNameIndexValues(obj client.Object) []string {
	engine := obj.(*wafv1alpha1.Engine)
	if engine.Spec.Target.Type != wafv1alpha1.EngineTargetTypeGateway || engine.Spec.Target.Name == "" {
		return nil
	}
	return []string{engine.Spec.Target.Name}
}

// ownedObjectDriftPredicate passes the updates of an object the Engine applies
// that can undo what it applied: a change of spec (generation), labels,
// annotations or owner references. A no-op server-side apply changes none of
// them, and status or managedFields updates do not either, so the operator's
// own apply cannot loop. Finalizers are left out: the Engine sets none on these
// objects and leaves those of others in place.
func ownedObjectDriftPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld != nil && e.ObjectNew != nil &&
				!apiequality.Semantic.DeepEqual(e.ObjectOld.GetOwnerReferences(), e.ObjectNew.GetOwnerReferences())
		}},
	)
}

// SetupWithManager sets up the controller with the Manager.
func (r *EngineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &wafv1alpha1.Engine{}, engineTargetIndex, func(obj client.Object) []string {
		engine := obj.(*wafv1alpha1.Engine)
		if engine.Spec.Target.Name == "" {
			return nil
		}
		return []string{engineTargetKey(engine.Spec.Target.Type, engine.Spec.Target.Name)}
	}); err != nil {
		return fmt.Errorf("index %s: %w", engineTargetIndex, err)
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &wafv1alpha1.Engine{}, engineRuleSetIndex, engineRuleSetIndexValues); err != nil {
		return fmt.Errorf("index %s: %w", engineRuleSetIndex, err)
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &wafv1alpha1.Engine{}, engineTargetNameIndex, engineTargetNameIndexValues); err != nil {
		return fmt.Errorf("index %s: %w", engineTargetNameIndex, err)
	}

	envoyFilter := &unstructured.Unstructured{}
	envoyFilter.SetGroupVersionKind(envoyFilterGVK)

	return ctrl.NewControllerManagedBy(mgr).
		For(&wafv1alpha1.Engine{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(envoyFilter, builder.WithPredicates(ownedObjectDriftPredicate())).
		// GenerationChanged only: status/managedFields updates must not requeue Engines.
		Watches(&gatewayv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.findEnginesForGateway),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&wafv1alpha1.RuleSet{}, handler.EnqueueRequestsFromMapFunc(r.findEnginesForRuleSet)).
		Watches(&wafv1alpha1.Engine{}, r.competingEngineHandler(), builder.WithPredicates(
			predicate.Funcs{
				CreateFunc: func(event.CreateEvent) bool { return true },
				DeleteFunc: func(event.DeleteEvent) bool { return true },
				UpdateFunc: func(e event.UpdateEvent) bool {
					if e.ObjectOld == nil || e.ObjectNew == nil {
						return false
					}
					return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
				},
				GenericFunc: func(event.GenericEvent) bool { return false },
			},
		)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.findEnginesForPod), builder.WithPredicates(
			predicate.NewPredicateFuncs(func(object client.Object) bool {
				_, hasGWAPI := object.GetLabels()[gatewayNameLabel]
				return hasGWAPI
			}),
		)).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(r.findEnginesForNetworkPolicy), builder.WithPredicates(
			networkPolicyPredicate(),
		)).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](
				1*time.Second,
				1*time.Minute,
			),
		}).
		Named("engine").
		Complete(r)
}

// -----------------------------------------------------------------------------
// EngineReconciler - Reconciler
// -----------------------------------------------------------------------------

// Reconcile handles reconciliation of Engine resources
func (r *EngineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var engine wafv1alpha1.Engine

	reconcileAccessLog := func() error {
		if err := r.reconcileWAFAccessLog(ctx, &engine); err != nil {
			logError(log, req, "Engine", err, "Failed to reconcile optional WAF access log")
			return err
		}
		return nil
	}

	logDebug(log, req, "Engine", "Starting reconciliation")
	if err := r.Get(ctx, req.NamespacedName, &engine); err != nil {
		if apierrors.IsNotFound(err) {
			logDebug(log, req, "Engine", "Resource not found")
			r.renderCache.delete(req.NamespacedName)
			r.Metrics.ForgetEngine(req.Namespace, req.Name)
			var list wafv1alpha1.EngineList
			if listErr := r.List(ctx, &list, client.InNamespace(req.Namespace)); listErr == nil {
				r.Metrics.SetEnginesTotal(req.Namespace, len(list.Items))
			}

			// Best-effort cleanup: remove any orphaned NetworkPolicy that may
			// remain if the Engine was deleted before the finalizer was added
			// (e.g., race during upgrade or legacy Engine without finalizer).
			if cleanupErr := r.cleanupNetworkPolicy(ctx, log, req); cleanupErr != nil {
				return ctrl.Result{}, cleanupErr
			}
			return ctrl.Result{}, nil
		}

		logAPIError(log, req, "Engine", err, "Failed to get", nil)
		return ctrl.Result{}, err
	}

	defer func() {
		if r.Metrics == nil {
			return
		}
		r.Metrics.RecordEngine(&engine)
		var list wafv1alpha1.EngineList
		if err := r.List(ctx, &list, client.InNamespace(req.Namespace)); err == nil {
			r.Metrics.SetEnginesTotal(req.Namespace, len(list.Items))
		}
	}()

	// Handle deletion: clean up cross-namespace NetworkPolicy before removing
	// the finalizer so the Engine can be garbage-collected.
	if deleting, err := r.handleNetworkPolicyDeletion(ctx, log, req, &engine); deleting || err != nil {
		r.renderCache.delete(req.NamespacedName)
		return ctrl.Result{}, err
	}

	// Ensure the finalizer is present so we get a chance to clean up
	// the cross-namespace NetworkPolicy before the Engine is deleted.
	if added, err := r.ensureNetworkPolicyFinalizer(ctx, log, req, &engine); err != nil {
		return ctrl.Result{}, err
	} else if added {
		// The finalizer patch updated the Engine on the API server. Because
		// the Engine watch uses GenerationChangedPredicate (metadata-only
		// changes don't bump generation), we must explicitly requeue rather
		// than relying on the update event to trigger a fresh reconcile.
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}

	logDebug(log, req, "Engine", "Applying conditions")
	if engine.Status == nil {
		engine.Status = &wafv1alpha1.EngineStatus{}
	}
	if apimeta.FindStatusCondition(engine.Status.Conditions, conditionReady) == nil {
		patch := client.MergeFrom(engine.DeepCopy())
		before := snapshotConditions(engine.Status.Conditions)
		applyStatusProgressing(&engine.Status.Conditions, engine.Generation, "Reconciling", "Starting reconciliation")
		if err := r.Status().Patch(ctx, &engine, patch); err != nil {
			logAPIError(log, req, "Engine", err, "Failed to patch initial status", &engine)
			return ctrl.Result{}, err
		}
		logConditionTransitions(log, req, "Engine", before, engine.Status.Conditions)
	}

	logDebug(log, req, "Engine", "Checking target availability")
	if notFound, err := r.isTargetNotFound(ctx, log, req, &engine); err != nil {
		return ctrl.Result{}, err
	} else if notFound {
		msg := fmt.Sprintf("Gateway %q not found in namespace %q", engine.Spec.Target.Name, engine.Namespace)
		if err := r.rejectTarget(ctx, log, req, &engine, "TargetNotFound", msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	logDebug(log, req, "Engine", "Checking target conflict")
	if conflict, winnerName, err := r.hasTargetConflict(ctx, log, req, &engine); err != nil {
		return ctrl.Result{}, err
	} else if conflict {
		msg := fmt.Sprintf("Target %s %q is already claimed by Engine %q", engine.Spec.Target.Type, engine.Spec.Target.Name, winnerName)
		if err := r.rejectTarget(ctx, log, req, &engine, "TargetConflict", msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Target is valid and uncontested — ensure Accepted=True. This clears any
	// stale Accepted=False from a prior TargetNotFound or TargetConflict state.
	if needsAcceptedUpdate(engine.Status.Conditions, engine.Generation) {
		patch := client.MergeFrom(engine.DeepCopy())
		before := snapshotConditions(engine.Status.Conditions)
		setConditionTrue(&engine.Status.Conditions, engine.Generation, conditionAccepted, "Accepted", "Target is available and not conflicting")
		if err := r.Status().Patch(ctx, &engine, patch); err != nil {
			logAPIError(log, req, "Engine", err, "Failed to patch Accepted status", &engine)
			return ctrl.Result{}, err
		}
		logConditionTransitions(log, req, "Engine", before, engine.Status.Conditions)
	}

	logDebug(log, req, "Engine", "Checking referenced RuleSet status")
	if degraded, err := r.isRuleSetDegraded(ctx, log, req, &engine); err != nil {
		return ctrl.Result{}, err
	} else if degraded {
		return accessLogRetryResult(ctrl.Result{}, reconcileAccessLog()), nil
	}

	logInfo(log, req, "Engine", "Selecting driver and provisioning")
	result, reconcileErr := r.selectDriver(ctx, log, req, &engine)
	if reconcileErr != nil {
		r.reconcileAccessLogAfterDriverFailure(ctx, log, req, &engine)
		return result, reconcileErr
	}
	accessLogErr := reconcileAccessLog()
	return accessLogRetryResult(result, accessLogErr), nil
}

// reconcileAccessLogAfterDriverFailure re-reads the committed Engine and
// reconciles the optional access log best effort, so an in-memory status
// mutation never leaks into its configuration.
func (r *EngineReconciler) reconcileAccessLogAfterDriverFailure(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) {
	var committed wafv1alpha1.Engine
	if r.APIReader == nil {
		logDebug(log, req, "Engine", "Skipping optional WAF access-log reconciliation without an API reader")
		return
	}
	if err := r.APIReader.Get(ctx, req.NamespacedName, &committed); err != nil {
		logError(log, req, "Engine", err, "Skipping optional WAF access-log reconciliation after API read failure")
		return
	}
	if committed.UID != engine.UID || committed.DeletionTimestamp != nil {
		logDebug(log, req, "Engine", "Skipping optional WAF access-log reconciliation for replaced or deleting Engine")
		return
	}
	*engine = committed
	if accessLogErr := r.reconcileWAFAccessLog(ctx, engine); accessLogErr != nil {
		logError(log, req, "Engine", accessLogErr, "Failed to reconcile optional WAF access log")
	}
}

// -----------------------------------------------------------------------------
// EngineReconciler - Driver Configuration
// -----------------------------------------------------------------------------

// handleInvalidDriverConfiguration marks the engine as degraded due to an
// unsupported driver type.
func (r *EngineReconciler) handleInvalidDriverConfiguration(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) error {
	err := fmt.Errorf("unsupported driver type %q: only %q is currently supported", engine.Spec.Driver.Type, wafv1alpha1.DriverTypeWasm)
	logError(log, req, "Engine", err, "Invalid driver configuration")

	if engine.Status == nil {
		engine.Status = &wafv1alpha1.EngineStatus{}
	}
	if patchErr := patchDegraded(ctx, r.Status(), r.Recorder, log, req, "Engine", engine, &engine.Status.Conditions, engine.Generation, "InvalidConfiguration", err.Error()); patchErr != nil {
		return fmt.Errorf("validation failed: %w (status patch also failed: %v)", err, patchErr)
	}

	return err
}

// -----------------------------------------------------------------------------
// EngineReconciler - Driver Provisioning
// -----------------------------------------------------------------------------

func (r *EngineReconciler) selectDriver(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) (ctrl.Result, error) {
	driverType := engine.Spec.Driver.Type
	if driverType == "" {
		driverType = defaultDriverTypeForProvider(engine.Spec.Target.Provider)
	}

	switch driverType {
	case wafv1alpha1.DriverTypeWasm:
		logDebug(log, req, "Engine", "Using WASM driver")
		return r.provisionWasmDriver(ctx, log, req, engine)
	default:
		return ctrl.Result{}, r.handleInvalidDriverConfiguration(ctx, log, req, engine)
	}
}

func defaultDriverTypeForProvider(provider wafv1alpha1.EngineTargetProvider) wafv1alpha1.DriverType {
	switch provider {
	case wafv1alpha1.EngineTargetProviderIstio, "":
		return wafv1alpha1.DriverTypeWasm
	default:
		return ""
	}
}

// -----------------------------------------------------------------------------
// EngineReconciler - RuleSet Status Check
// -----------------------------------------------------------------------------

// isRuleSetDegraded fetches the Engine's referenced RuleSet and returns true if
// it is currently Degraded. When degraded, it marks the Engine Degraded and
// returns (true, nil). A retriable system error returns (false, err).
func (r *EngineReconciler) isRuleSetDegraded(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) (bool, error) {
	var ruleSet wafv1alpha1.RuleSet
	if err := r.Get(ctx, types.NamespacedName{Name: engine.Spec.RuleSet.Name, Namespace: engine.Namespace}, &ruleSet); err != nil {
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("RuleSet %s not found", engine.Spec.RuleSet.Name)
			logInfo(log, req, "Engine", "RuleSet not found; marking Engine degraded", "ruleSet", engine.Spec.RuleSet.Name)
			if patchErr := patchDegraded(ctx, r.Status(), r.Recorder, log, req, "Engine", engine, &engine.Status.Conditions, engine.Generation, "RuleSetNotFound", msg, func() { clearAcceptedConfiguration(engine) }); patchErr != nil {
				return true, patchErr
			}
			return true, nil
		}
		logAPIError(log, req, "Engine", err, "Failed to get RuleSet", nil)
		return false, fmt.Errorf("failed to get RuleSet %s: %w", engine.Spec.RuleSet.Name, err)
	}

	degradedCond := apimeta.FindStatusCondition(ruleSet.Status.Conditions, conditionDegraded)
	if degradedCond == nil || degradedCond.Status != metav1.ConditionTrue || degradedCond.ObservedGeneration != ruleSet.Generation {
		return false, nil
	}

	msg := fmt.Sprintf("RuleSet %s is degraded: %s", engine.Spec.RuleSet.Name, degradedCond.Message)
	logInfo(log, req, "Engine", "RuleSet is degraded; marking Engine degraded", "ruleSet", engine.Spec.RuleSet.Name)
	// A degraded RuleSet is usually a wait state (RuleData not found yet). Keep
	// the accepted record: the previous snapshot keeps serving and the
	// publication readiness deadline is the safety net if it never recovers.
	// A recreated RuleSet (new UID) or one whose rules this build rejects is not
	// a wait state: the accepted record cannot be reconstructed, so it must be
	// dropped even though the RuleSet is Degraded.
	var clear []func()
	if acceptedRecordUnjustified(engine, &ruleSet) {
		clear = append(clear, func() { clearAcceptedConfiguration(engine) })
	}
	if patchErr := patchDegraded(ctx, r.Status(), r.Recorder, log, req, "Engine", engine, &engine.Status.Conditions, engine.Generation, "RuleSetDegraded", msg, clear...); patchErr != nil {
		return true, patchErr
	}

	return true, nil
}

// Bootstrap policies. A fail-closed bootstrap denies traffic until the first
// accepted configuration arrives; fail-open allows it.
const (
	bootstrapPolicyFail  = "fail"
	bootstrapPolicyAllow = "allow"

	rbacActionDeny = "DENY"
)

// bootstrapPolicy returns the policy to apply now, given the previous applied
// policy, the desired policy, and whether a matching accepted configuration is
// already active. It implements the stricter-of rule.
//
// Tightening applies immediately. Weakening from fail to allow is deferred
// until the matching configuration is accepted and active, so a Gateway can
// never run with the weaker default before its WAF is live. Unknown values
// fail closed.
func bootstrapPolicy(previous, desired string, acceptedActive bool) string {
	if desired == bootstrapPolicyAllow {
		// Weakening requires either an already-weakened filter or an existing
		// filter plus an active accepted configuration. With no previous filter
		// the first attachment must be fail-closed, even if the Engine status
		// already records the accepted configuration.
		if previous == bootstrapPolicyAllow || (previous != "" && acceptedActive) {
			return bootstrapPolicyAllow
		}
	}
	return bootstrapPolicyFail
}

// bootstrapRBACActionEnum returns the typed action. ALLOW with no matching
// policy denies; DENY with no matching policy allows.
func bootstrapRBACActionEnum(policy string) rbacv3.RBAC_Action {
	if policy == bootstrapPolicyAllow {
		return rbacv3.RBAC_DENY
	}
	return rbacv3.RBAC_ALLOW
}
