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
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/ecds/render"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/assemble"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/validation"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/xds"
)

// -----------------------------------------------------------------------------
// RuleSetReconciler - RBAC
// -----------------------------------------------------------------------------

// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesets,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=ruledata,verbs=get;list;watch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=ruledata/status,verbs=get;update;patch

// -----------------------------------------------------------------------------
// RuleSetReconciler
// -----------------------------------------------------------------------------

// ruleSourceValidationRequeue is used when a RuleSet is waiting on RuleSource
// validation status before aggregate validation can run.
const ruleSourceValidationRequeue = 3 * time.Second

// RuleSetReconciler reconciles a RuleSet object
type RuleSetReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Metrics   *CorazaMetrics
	// RulePolicy is the cluster rule policy applied to content not accepted yet.
	RulePolicy validation.RulePolicy
	// Limits are the delivery limits Engines enforce. The RuleSet refuses
	// content past them, so an Engine never has to withdraw what it serves.
	Limits xds.Limits
	// MaxRules bounds the rules of one RuleSet; zero means DefaultMaxRules.
	MaxRules     int
	inputCache   *ruleSetInputCache
	inputRetries inputConsistencyRetries

	// results holds each RuleSet's contentResults.
	resultsMu sync.Mutex
	results   map[types.NamespacedName]contentResults
}

// SetupWithManager sets up the controller with the Manager.
func (r *RuleSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &wafv1alpha1.RuleSet{}, "spec.sources.name", func(obj client.Object) []string {
		rs := obj.(*wafv1alpha1.RuleSet)
		names := make([]string, len(rs.Spec.Sources))
		for i, src := range rs.Spec.Sources {
			names[i] = src.Name
		}
		return names
	}); err != nil {
		return fmt.Errorf("index spec.sources.name: %w", err)
	}

	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &wafv1alpha1.RuleSet{}, "spec.data.name", func(obj client.Object) []string {
		rs := obj.(*wafv1alpha1.RuleSet)
		names := make([]string, len(rs.Spec.Data))
		for i, d := range rs.Spec.Data {
			names[i] = d.Name
		}
		return names
	}); err != nil {
		return fmt.Errorf("index spec.data.name: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&wafv1alpha1.RuleSet{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			annotationChangedPredicate(wafv1alpha1.AnnotationSkipUnsupportedRulesCheck),
		))).
		Watches(
			&wafv1alpha1.RuleSource{},
			handler.EnqueueRequestsFromMapFunc(r.findRuleSetsForRuleSource),
			builder.WithPredicates(ruleSourceWatchPredicate()),
		).
		Watches(
			&wafv1alpha1.RuleData{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueForRuleDataChange),
			builder.WithPredicates(ruleDataWatchPredicate()),
		).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](
				1*time.Second,
				1*time.Minute,
			),
		}).
		Named("ruleset").
		Complete(r)
}

// -----------------------------------------------------------------------------
// RuleSetReconciler - Reconcile
// -----------------------------------------------------------------------------

// Reconcile handles reconciliation of RuleSet resources
func (r *RuleSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	defer func() {
		r.clearInputConsistencyRetryWhenReady(req, result, reconcileErr)
	}()

	log := logf.FromContext(ctx)

	logDebug(log, req, "RuleSet", "Starting reconciliation")
	var ruleset wafv1alpha1.RuleSet
	if err := r.Get(ctx, req.NamespacedName, &ruleset); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetContentResults(req.NamespacedName)
			r.inputCache.invalidate(req.NamespacedName)
			r.Metrics.ForgetRuleSet(req.Namespace, req.Name)
			r.reconcileRuleDataMetrics(ctx, req.Namespace)
			return ctrl.Result{}, nil
		}
		logAPIError(log, req, "RuleSet", err, "Failed to GET", nil)
		return ctrl.Result{}, err
	}

	defer func() {
		if r.Metrics == nil {
			return
		}
		r.Metrics.RecordRuleSet(&ruleset)
		r.reconcileRuleDataMetrics(ctx, req.Namespace)
	}()

	logDebug(log, req, "RuleSet", "Preparing inputs")
	prepared, result, err := r.prepareRuleSetInputs(ctx, log, req, &ruleset)
	if prepared == nil {
		return result, err
	}
	inputs := prepared.inputs
	content := prepared.content
	contentHash := prepared.contentHash
	assembleDur := prepared.assembleDur
	alreadyInvalid := prepared.alreadyInvalid

	// The directive and Include guard is cheap and runs before the accepted
	// fast path: content accepted by an older build may still carry a host
	// writing directive or an alias the plugin cannot resolve. Rejecting it
	// marks the RuleSet Degraded, which stops the Engine from publishing new
	// configuration from it. The Engine also clears its accepted configuration,
	// unlike a wait state: acceptedRecordUnjustified treats a rejected RuleSet
	// as un-reconstructable.
	guardStart := time.Now()
	guardErr := validation.ValidateIncludes(content.Rules, content.DataFiles)
	if guardErr == nil {
		// The plugin refuses a policy whose effective request-body limit is
		// outside (0, 16 MiB] while body access is on, which is its default, or
		// whose SecRequestBodyInMemoryLimit is neither 0 nor equal to that limit.
		// The directives may live in another source or an included RuleData
		// file, so only the assembled content shows the effective values.
		guardErr = validation.ValidateAssembledBodyLimits(content.Rules, content.DataFiles)
	}
	if guardErr != nil {
		if err := r.markRulesInvalid(ctx, log, req, &ruleset, ruleSetDegradedReasonRejectedContent, contentHash, guardErr); !errors.Is(err, errRuleSetRulesInvalid) {
			return ctrl.Result{}, err
		}
		if !alreadyInvalid {
			r.Metrics.IncRuleSetValidation(req.Namespace, "invalid")
			r.Metrics.ObserveRuleSetValidation(req.Namespace, "invalid", assembleDur+time.Since(guardStart))
		}
		return ctrl.Result{}, nil
	}

	// The limits run after the guard, so content that must be withdrawn
	// reports RejectedContent, and before the accepted fast path, so content
	// accepted under other limits is refused too.
	if err := r.checkContentLimits(req.NamespacedName, contentHash, content); err != nil {
		return ctrl.Result{}, r.markDegraded(ctx, log, req, &ruleset, ruleSetDegradedReasonContentTooLarge, err.Error())
	}

	alreadyAccepted := isConditionCurrent(ruleset.Status.Conditions, conditionReady, ruleSetReadyReasonRulesAccepted, ruleset.Generation) &&
		isRuleSetContentAccepted(&ruleset, contentHash)
	if alreadyAccepted {
		// Accepted content is checked on every reconcile against what
		// envoy-coraza reads differently from Coraza, so content an earlier
		// build accepted stops reporting Ready. As with unsupported rules, the
		// accepted record is kept, and the Engine keeps its accepted
		// configuration.
		parityStart := time.Now()
		if parityErr := validation.CheckGatewayParity(content.Rules, content.DataFiles); parityErr != nil {
			if err := r.markParityInvalid(ctx, log, req, &ruleset, parityErr); !errors.Is(err, errRuleSetRulesInvalid) {
				return ctrl.Result{}, err
			}
			if !alreadyInvalid {
				r.Metrics.IncRuleSetValidation(req.Namespace, "invalid")
				r.Metrics.ObserveRuleSetValidation(req.Namespace, "invalid", assembleDur+time.Since(parityStart))
			}
			return ctrl.Result{}, nil
		}
		// Annotation-only reconciles (e.g. removing skip-unsupported-rules-check) do not
		// bump generation; still re-run unsupported-rule policy before skipping work.
		if ruleset.Annotations[wafv1alpha1.AnnotationSkipUnsupportedRulesCheck] != "true" {
			foundUnsupportedRules, _, err := r.rejectUnsupportedRules(ctx, log, req, &ruleset, content.Rules)
			if err != nil {
				return ctrl.Result{}, err
			}
			if foundUnsupportedRules {
				return ctrl.Result{}, nil
			}
		}
		changed, err := r.ruleSetInputsChanged(ctx, &ruleset, prepared.inputView)
		if err != nil {
			return ctrl.Result{}, err
		}
		if changed {
			r.inputCache.invalidate(req.NamespacedName)
			return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
		}
		r.rememberAcceptedRuleSetInputs(ctx, &ruleset, prepared.inputView, contentHash)
		return ctrl.Result{}, nil
	}

	logInfo(log, req, "RuleSet", "Validating aggregated rules")

	corazaDur, err := r.validateAggregatedRules(ctx, log, req, &ruleset, contentHash, content)
	if err != nil {
		if errors.Is(err, errRuleSetRulesInvalid) {
			if !alreadyInvalid {
				r.Metrics.IncRuleSetValidation(req.Namespace, "invalid")
				r.Metrics.ObserveRuleSetValidation(req.Namespace, "invalid", assembleDur+corazaDur)
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	validationDur := assembleDur + corazaDur

	logDebug(log, req, "RuleSet", "Checking for unsupported rules")
	foundUnsupportedRules, unsupportedMsg, err := r.rejectUnsupportedRules(ctx, log, req, &ruleset, content.Rules)
	if err != nil {
		return ctrl.Result{}, err
	}
	if foundUnsupportedRules {
		return ctrl.Result{}, nil
	}

	changed, err := r.ruleSetInputsChanged(ctx, &ruleset, prepared.inputView)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		r.inputCache.invalidate(req.NamespacedName)
		return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
	}

	logInfo(log, req, "RuleSet", "Accepting rules")
	accepted, err := r.acceptRules(ctx, log, req, &ruleset, content, inputs, unsupportedMsg)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !accepted {
		r.inputCache.invalidate(req.NamespacedName)
		return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
	}
	r.rememberAcceptedRuleSetInputs(ctx, &ruleset, prepared.inputView, contentHash)
	r.Metrics.IncRuleSetValidation(req.Namespace, "valid")
	r.Metrics.ObserveRuleSetValidation(req.Namespace, "valid", validationDur)
	return ctrl.Result{}, nil
}

func (r *RuleSetReconciler) clearInputConsistencyRetryWhenReady(
	req ctrl.Request,
	result ctrl.Result,
	err error,
) {
	if err == nil && (result.RequeueAfter == 0 || result.RequeueAfter == ruleSourceValidationRequeue) {
		r.inputRetries.clear(req.NamespacedName)
	}
}

// preparedRuleSet is the assembled content and its validation timing.
type preparedRuleSet struct {
	inputs         assemble.Inputs
	inputView      ruleSetInputView
	content        assemble.Content
	contentHash    string
	assembleDur    time.Duration
	alreadyInvalid bool
}

// prepareRuleSetInputs initializes status, loads the referenced inputs and
// assembles the rule text. A nil result means reconcile should return the
// given result.
func (r *RuleSetReconciler) prepareRuleSetInputs(ctx context.Context, log logr.Logger, req ctrl.Request, ruleset *wafv1alpha1.RuleSet) (*preparedRuleSet, ctrl.Result, error) {
	logDebug(log, req, "RuleSet", "Initializing status")
	if err := r.initializeStatus(ctx, log, req, ruleset); err != nil {
		return nil, ctrl.Result{}, err
	}

	if msg := findDuplicateReferences(ruleset); msg != "" {
		logInfo(log, req, "RuleSet", "Duplicate references detected", "detail", msg)
		if patchErr := patchDegraded(ctx, r.Status(), r.Recorder, log, req, "RuleSet", ruleset, &ruleset.Status.Conditions, ruleset.Generation, "DuplicateReference", msg); patchErr != nil {
			return nil, ctrl.Result{}, patchErr
		}
		return nil, ctrl.Result{}, nil
	}

	logDebug(log, req, "RuleSet", "Loading RuleSource objects")
	inputView, result, err := r.resolveRuleSetInputView(ctx, log, req, ruleset)
	if inputView == nil {
		return nil, result, err
	}
	inputs := inputView.inputs

	// Content past what one configuration can carry is refused before it is
	// assembled.
	if err := checkInputsSize(inputs); err != nil {
		return nil, ctrl.Result{}, r.markDegraded(ctx, log, req, ruleset, ruleSetDegradedReasonContentTooLarge, err.Error())
	}

	alreadyInvalid := isConditionCurrent(ruleset.Status.Conditions, conditionDegraded, ruleSetDegradedReasonInvalidRuleSet, ruleset.Generation) ||
		isConditionCurrent(ruleset.Status.Conditions, conditionDegraded, ruleSetDegradedReasonRejectedContent, ruleset.Generation)

	logInfo(log, req, "RuleSet", "Assembling rules")
	assembleStart := time.Now()
	content, err := assemble.Assemble(inputs)
	if err != nil {
		// Compared with the stored message, which is truncated.
		msg := truncateMessage(fmt.Sprintf("Ruleset is invalid\n%v", err), maxConditionMessageBytes)
		if !alreadyInvalid || degradedConditionMessage(ruleset, ruleSetDegradedReasonInvalidRuleSet) != msg {
			assembleDur := time.Since(assembleStart)
			if patchErr := patchDegraded(ctx, r.Status(), r.Recorder, log, req, "RuleSet", ruleset, &ruleset.Status.Conditions, ruleset.Generation, ruleSetDegradedReasonInvalidRuleSet, msg); patchErr != nil {
				return nil, ctrl.Result{}, patchErr
			}
			r.Metrics.IncRuleSetValidation(req.Namespace, "invalid")
			r.Metrics.ObserveRuleSetValidation(req.Namespace, "invalid", assembleDur)
		}
		return nil, ctrl.Result{}, nil
	}
	assembleDur := time.Since(assembleStart)

	contentHash, err := render.RuleSetContentHash(content)
	if err != nil {
		return nil, ctrl.Result{}, err
	}

	return &preparedRuleSet{
		inputs:         inputs,
		inputView:      *inputView,
		content:        content,
		contentHash:    contentHash,
		assembleDur:    assembleDur,
		alreadyInvalid: alreadyInvalid,
	}, ctrl.Result{}, nil
}

// -----------------------------------------------------------------------------
// RuleSetReconciler - Metrics Helpers
// -----------------------------------------------------------------------------

// reconcileRuleDataMetrics updates namespace-level RuleData metrics: the total
// count of all RuleData objects, and cleanup of per-object series for RuleData
// not referenced by any RuleSet. Called from both the not-found path (RuleSet
// deleted) and the defer block (normal reconcile).
//
// Because there is no dedicated RuleData reconciler, namespace totals refresh when
// a RuleSet in the same namespace reconciles, or when a RuleData watch event has
// no referencing RuleSet (enqueueForRuleDataChange).
func (r *RuleSetReconciler) reconcileRuleDataMetrics(ctx context.Context, ns string) {
	if r.Metrics == nil {
		return
	}
	var rsList wafv1alpha1.RuleSetList
	if err := r.List(ctx, &rsList, client.InNamespace(ns)); err != nil {
		return
	}
	r.Metrics.SetRuleSetsTotal(ns, len(rsList.Items))

	referencedData := make(map[string]struct{})
	for i := range rsList.Items {
		for _, d := range rsList.Items[i].Spec.Data {
			referencedData[d.Name] = struct{}{}
		}
	}

	// coraza_ruledatas = raw count of ALL RuleData objects in the namespace.
	// This intentionally differs from coraza_ruledata_info, which only covers
	// RuleData objects referenced by at least one RuleSet. The raw total is
	// useful for detecting unreferenced (orphaned) RuleData objects.
	var rdList wafv1alpha1.RuleDataList
	if err := r.List(ctx, &rdList, client.InNamespace(ns)); err != nil {
		return
	}
	r.Metrics.SetRuleDatasTotal(ns, len(rdList.Items))
	for i := range rdList.Items {
		if _, referenced := referencedData[rdList.Items[i].Name]; !referenced {
			r.Metrics.ForgetRuleData(ns, rdList.Items[i].Name)
		}
	}
}

// -----------------------------------------------------------------------------
// RuleSetReconciler - Status Initialization
// -----------------------------------------------------------------------------

// initializeStatus sets the initial Progressing condition if the RuleSet has
// never been reconciled before.
func (r *RuleSetReconciler) initializeStatus(ctx context.Context, log logr.Logger, req ctrl.Request, ruleset *wafv1alpha1.RuleSet) error {
	if apimeta.FindStatusCondition(ruleset.Status.Conditions, conditionReady) != nil {
		return nil
	}

	patch := client.MergeFrom(ruleset.DeepCopy())
	before := snapshotConditions(ruleset.Status.Conditions)
	applyStatusProgressing(&ruleset.Status.Conditions, ruleset.Generation, "Reconciling", "Starting reconciliation")
	if err := r.Status().Patch(ctx, ruleset, patch); err != nil {
		logAPIError(log, req, "RuleSet", err, "Failed to patch initial status", ruleset)
		return err
	}
	logConditionTransitions(log, req, "RuleSet", before, ruleset.Status.Conditions)
	return nil
}

// patchRuleSetAwaitingRuleSources marks the RuleSet as Progressing while
// referenced RuleSources are not yet validated by the RuleSource controller.
func (r *RuleSetReconciler) patchRuleSetAwaitingRuleSources(ctx context.Context, log logr.Logger, req ctrl.Request, ruleset *wafv1alpha1.RuleSet, message string) error {
	patch := client.MergeFrom(ruleset.DeepCopy())
	before := snapshotConditions(ruleset.Status.Conditions)
	applyStatusProgressing(&ruleset.Status.Conditions, ruleset.Generation, "AwaitingRuleSourceValidation", message)
	if err := r.Status().Patch(ctx, ruleset, patch); err != nil {
		logAPIError(log, req, "RuleSet", err, "Failed to patch status", ruleset)
		return err
	}
	logConditionTransitions(log, req, "RuleSet", before, ruleset.Status.Conditions)
	return nil
}

// -----------------------------------------------------------------------------
// RuleSet Controller - Watch Predicates
// -----------------------------------------------------------------------------

// findRuleSetsForRuleSource maps a RuleSource to the RuleSets that reference it
// using the spec.sources.name field index registered in SetupWithManager.
func (r *RuleSetReconciler) findRuleSetsForRuleSource(ctx context.Context, ruleSource client.Object) []reconcile.Request {
	return r.findRuleSetsBy(ctx, ruleSource.GetNamespace(), "spec.sources.name", ruleSource.GetName())
}

// findRuleSetsForRuleData maps a RuleData to the RuleSets that reference it
// using the spec.data.name field index registered in SetupWithManager.
func (r *RuleSetReconciler) findRuleSetsForRuleData(ctx context.Context, ruleData client.Object) []reconcile.Request {
	return r.findRuleSetsBy(ctx, ruleData.GetNamespace(), "spec.data.name", ruleData.GetName())
}

// enqueueForRuleDataChange maps RuleData events to RuleSet reconciles when
// referenced, and refreshes namespace-level ruledata totals when not.
func (r *RuleSetReconciler) enqueueForRuleDataChange(ctx context.Context, ruleData client.Object) []reconcile.Request {
	reqs := r.findRuleSetsForRuleData(ctx, ruleData)
	if len(reqs) > 0 {
		return reqs
	}
	r.reconcileRuleDataMetrics(ctx, ruleData.GetNamespace())
	return nil
}

// findRuleSetsBy lists RuleSets matching a field index value and returns
// reconcile requests for each.
func (r *RuleSetReconciler) findRuleSetsBy(ctx context.Context, namespace, indexKey, indexValue string) []reconcile.Request {
	log := logf.FromContext(ctx)

	var ruleSetList wafv1alpha1.RuleSetList
	if err := r.List(ctx, &ruleSetList,
		client.InNamespace(namespace),
		client.MatchingFields{indexKey: indexValue},
	); err != nil {
		log.Error(err, "RuleSet: Failed to list RuleSets", "namespace", namespace, "index", indexKey, "value", indexValue)
		return nil
	}

	return collectRequests(ruleSetList.Items, func(_ *wafv1alpha1.RuleSet) bool { return true })
}

// ruleSourceWatchPredicate enqueues referencing RuleSets when a RuleSource's
// spec changes (generation), validation annotation changes, or status changes
// (e.g. RuleSourceReconciler validation outcome) without a spec bump.
func ruleSourceWatchPredicate() predicate.Predicate {
	statusChanged := predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRS, ok1 := e.ObjectOld.(*wafv1alpha1.RuleSource)
			newRS, ok2 := e.ObjectNew.(*wafv1alpha1.RuleSource)
			if !ok1 || !ok2 {
				return false
			}
			return !apiequality.Semantic.DeepEqual(oldRS.Status, newRS.Status)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		annotationChangedPredicate(wafv1alpha1.AnnotationSkipValidation),
		statusChanged,
	)
}

// ruleDataWatchPredicate enqueues on spec changes and externally changed status;
// the RuleSet's own Ready=Loaded write is already handled by its reconcile.
func ruleDataWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			DeleteFunc: func(event.DeleteEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldData, ok1 := e.ObjectOld.(*wafv1alpha1.RuleData)
				newData, ok2 := e.ObjectNew.(*wafv1alpha1.RuleData)
				return ok1 && ok2 &&
					!apiequality.Semantic.DeepEqual(oldData.Status, newData.Status) &&
					!ruleDataLoadedStatusTransition(oldData, newData)
			},
			GenericFunc: func(event.GenericEvent) bool { return false },
		},
	)
}

// ruleDataLoadedStatusTransition is the Ready update that the RuleSet reconciler
// just wrote after recording status and metrics for this RuleData.
func ruleDataLoadedStatusTransition(oldData, newData *wafv1alpha1.RuleData) bool {
	if oldData.Generation != newData.Generation ||
		isConditionCurrent(oldData.Status.Conditions, conditionReady, "Loaded", newData.Generation) ||
		!isConditionCurrent(newData.Status.Conditions, conditionReady, "Loaded", newData.Generation) {
		return false
	}

	oldConditions := append([]metav1.Condition(nil), oldData.Status.Conditions...)
	newConditions := append([]metav1.Condition(nil), newData.Status.Conditions...)
	apimeta.RemoveStatusCondition(&oldConditions, conditionReady)
	apimeta.RemoveStatusCondition(&newConditions, conditionReady)
	return apiequality.Semantic.DeepEqual(oldConditions, newConditions)
}
