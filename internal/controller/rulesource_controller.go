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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/validation"
)

// -----------------------------------------------------------------------------
// RuleSourceReconciler - RBAC
// -----------------------------------------------------------------------------

// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=waf.k8s.coraza.io,resources=rulesources/status,verbs=get;update;patch

// -----------------------------------------------------------------------------
// RuleSourceReconciler
// -----------------------------------------------------------------------------

// RuleSourceReconciler validates RuleSource spec.rules via Coraza and updates
// RuleSource status. RuleData (@pmFromFile) is not available here; aggregate
// validation on the RuleSet remains authoritative for file-backed rules.
type RuleSourceReconciler struct {
	client.Client
	APIReader    client.Reader
	Recorder     events.EventRecorder
	Metrics      *CorazaMetrics
	inputRetries inputConsistencyRetries
}

// SetupWithManager sets up the RuleSource controller.
func (r *RuleSourceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&wafv1alpha1.RuleSource{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			annotationChangedPredicate(wafv1alpha1.AnnotationSkipValidation),
		))).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](
				1*time.Second,
				1*time.Minute,
			),
		}).
		Named("rulesource").
		Complete(r)
}

// Reconcile validates the RuleSource and patches its status.
func (r *RuleSourceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	defer func() {
		if reconcileErr == nil && result.RequeueAfter == 0 {
			r.inputRetries.clear(req.NamespacedName)
		}
	}()

	log := logf.FromContext(ctx)

	var rs wafv1alpha1.RuleSource
	var cached wafv1alpha1.RuleSource
	if err := r.Get(ctx, req.NamespacedName, &cached); err != nil {
		if apierrors.IsNotFound(err) {
			r.Metrics.ForgetRuleSource(req.Namespace, req.Name)
			var list wafv1alpha1.RuleSourceList
			if listErr := r.List(ctx, &list, client.InNamespace(req.Namespace)); listErr == nil {
				r.Metrics.SetRuleSourcesTotal(req.Namespace, len(list.Items))
			}
			return ctrl.Result{}, nil
		}
		logAPIError(log, req, "RuleSource", err, "Failed to GET", nil)
		return ctrl.Result{}, err
	}
	if err := apiReaderOrClient(r.APIReader, r.Client).Get(ctx, req.NamespacedName, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logAPIError(log, req, "RuleSource", err, "Failed to GET", nil)
		return ctrl.Result{}, err
	}
	if err := requireRuleSourceContent(&rs); err != nil {
		logAPIError(log, req, "RuleSource", err, "Failed to load full rule content", &rs)
		return ctrl.Result{}, err
	}
	if !sameRuleSourceInputState(&cached, &rs) {
		return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
	}

	defer func() {
		if r.Metrics == nil {
			return
		}
		r.Metrics.RecordRuleSource(&rs)
		var list wafv1alpha1.RuleSourceList
		if err := r.List(ctx, &list, client.InNamespace(req.Namespace)); err == nil {
			r.Metrics.SetRuleSourcesTotal(req.Namespace, len(list.Items))
		}
	}()

	// Validation metrics are recorded only after a successful status transition
	// (not on informer resync when the condition is already current).
	skipValidation := rs.Annotations[wafv1alpha1.AnnotationSkipValidation] == "false"
	if skipValidation {
		if isConditionCurrent(rs.Status.Conditions, conditionReady, ruleSourceReadyReasonValidationSkipped, rs.Generation) {
			return ctrl.Result{}, nil
		}
		changed, checkErr := r.ruleSourceChanged(ctx, req.NamespacedName, &rs)
		if checkErr != nil {
			return ctrl.Result{}, checkErr
		}
		if changed {
			return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
		}
		if patchErr := patchReady(ctx, r.Status(), r.Recorder, log, req, "RuleSource", &rs, &rs.Status.Conditions, rs.Generation, ruleSourceReadyReasonValidationSkipped, "Per-fragment validation skipped by annotation", client.MergeFromWithOptimisticLock{}); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		r.Metrics.IncRuleSourceValidation(req.Namespace, "skipped")
		return ctrl.Result{}, nil
	}

	patchOnly := validation.IsPatchOnlyFragment(rs.Spec.Rules)
	// Patch-only fragments skip Coraza (aggregate RuleSet validation is
	// authoritative) but not the directive and Include guard.
	var validationDuration time.Duration

	validationStart := time.Now()
	if err := validation.ValidateRuleSourceRules(rs.Spec.Rules, rs.Name, nil); err != nil {
		validationDuration = time.Since(validationStart)
		if isConditionCurrent(rs.Status.Conditions, conditionDegraded, ruleSourceDegradedReasonInvalidRules, rs.Generation) {
			return ctrl.Result{}, nil
		}
		changed, checkErr := r.ruleSourceChanged(ctx, req.NamespacedName, &rs)
		if checkErr != nil {
			return ctrl.Result{}, checkErr
		}
		if changed {
			return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
		}
		if patchErr := patchDegradedWithOptions(ctx, r.Status(), r.Recorder, log, req, "RuleSource", &rs, &rs.Status.Conditions, rs.Generation, ruleSourceDegradedReasonInvalidRules, err.Error(), []client.MergeFromOption{client.MergeFromWithOptimisticLock{}}); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		r.Metrics.IncRuleSourceValidation(req.Namespace, "invalid")
		r.Metrics.ObserveRuleSourceValidation(req.Namespace, "invalid", validationDuration)
		return ctrl.Result{}, nil
	}
	validationDuration = time.Since(validationStart)

	if isConditionCurrent(rs.Status.Conditions, conditionReady, ruleSourceReadyReasonValidated, rs.Generation) {
		return ctrl.Result{}, nil
	}
	changed, err := r.ruleSourceChanged(ctx, req.NamespacedName, &rs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		return ctrl.Result{RequeueAfter: r.inputRetries.delay(req.NamespacedName)}, nil
	}
	if patchErr := patchReady(ctx, r.Status(), r.Recorder, log, req, "RuleSource", &rs, &rs.Status.Conditions, rs.Generation, ruleSourceReadyReasonValidated, "Rules validated successfully", client.MergeFromWithOptimisticLock{}); patchErr != nil {
		return ctrl.Result{}, patchErr
	}
	if patchOnly {
		r.Metrics.IncRuleSourceValidation(req.Namespace, "skipped")
	} else {
		r.Metrics.IncRuleSourceValidation(req.Namespace, "valid")
		r.Metrics.ObserveRuleSourceValidation(req.Namespace, "valid", validationDuration)
	}
	return ctrl.Result{}, nil
}

func (r *RuleSourceReconciler) ruleSourceChanged(
	ctx context.Context,
	key types.NamespacedName,
	expected *wafv1alpha1.RuleSource,
) (bool, error) {
	var cached, live wafv1alpha1.RuleSource
	if err := r.Get(ctx, key, &cached); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if err := apiReaderOrClient(r.APIReader, r.Client).Get(ctx, key, &live); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	return !sameRuleSourceInputState(expected, &cached) || !sameRuleSourceInputState(expected, &live), nil
}

// RuleSource status condition reasons (RuleSourceReconciler and RuleSet gating).
const (
	ruleSourceReadyReasonValidated         = "Validated"
	ruleSourceReadyReasonValidationSkipped = "ValidationSkipped"
	ruleSourceDegradedReasonInvalidRules   = "InvalidRules"
)

// ruleSourceInvalidForGeneration reports whether the RuleSource is degraded
// for invalid rules at the given spec generation.
func ruleSourceInvalidForGeneration(conditions []metav1.Condition, generation int64) bool {
	c := apimeta.FindStatusCondition(conditions, conditionDegraded)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == ruleSourceDegradedReasonInvalidRules && c.ObservedGeneration == generation
}

// ruleSourceValidatedForGeneration reports whether RuleSource validation (or
// explicit skip) has completed for the current spec generation.
func ruleSourceValidatedForGeneration(conditions []metav1.Condition, generation int64, skipFragmentValidation bool) bool {
	if skipFragmentValidation {
		return isConditionCurrent(conditions, conditionReady, ruleSourceReadyReasonValidationSkipped, generation)
	}
	return isConditionCurrent(conditions, conditionReady, ruleSourceReadyReasonValidated, generation)
}
