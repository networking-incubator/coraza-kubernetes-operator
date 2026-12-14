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
	"unicode/utf8"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

// readOnlyList lists objects the caller only counts or reads, such as for a
// metric. The cache does not deep-copy them: each item is a shallow copy whose
// maps, slices and pointers are the cache's own, so nothing reached through an
// item may be modified, sorted in place or kept. It saves copying every object
// of a namespace, with its rule text or data files, on each reconcile.
var readOnlyList = client.UnsafeDisableDeepCopy

// -----------------------------------------------------------------------------
// Logging Helpers
// -----------------------------------------------------------------------------

// debugLevel is the go-logr level for debug/verbose logging
const debugLevel = 1

const (
	conditionReady              = "Ready"
	conditionDegraded           = "Degraded"
	conditionProgressing        = "Progressing"
	conditionAccepted           = "Accepted"
	conditionObservabilityReady = "ObservabilityReady"
)

// logInfo logs an info-level message with consistent structured context.
func logInfo(log logr.Logger, req ctrl.Request, kind, msg string, keysAndValues ...any) {
	args := append([]any{"namespace", req.Namespace, "name", req.Name}, keysAndValues...)
	log.Info(fmt.Sprintf("%s: %s", kind, msg), args...)
}

// logDebug logs a debug-level message with consistent structured context.
func logDebug(log logr.Logger, req ctrl.Request, kind, msg string, keysAndValues ...any) {
	args := append([]any{"namespace", req.Namespace, "name", req.Name}, keysAndValues...)
	log.V(debugLevel).Info(fmt.Sprintf("%s: %s", kind, msg), args...)
}

// logError logs an error-level message with consistent structured context.
func logError(log logr.Logger, req ctrl.Request, kind string, err error, msg string, keysAndValues ...any) {
	args := append([]any{"namespace", req.Namespace, "name", req.Name}, keysAndValues...)
	log.Error(err, fmt.Sprintf("%s: %s", kind, msg), args...)
}

// logAPIError logs an error from a Kubernetes API call, enriching it with
// resourceVersion (from obj, when non-nil), HTTP status code, API reason,
// and retryAfterSeconds when the error is or wraps a *apierrors.StatusError.
//
// Workqueue retry/attempt count is not available inside Reconcile without a
// cross-cutting wrapper or metrics integration; that is left for a follow-up.
func logAPIError(log logr.Logger, req ctrl.Request, kind string, err error, msg string, obj client.Object, extra ...any) {
	if len(extra)%2 != 0 {
		logDebug(log, req, kind, "logAPIError called with odd number of extra key-value arguments; dropping trailing orphan")
		extra = extra[:len(extra)-1]
	}

	args := append([]any{"namespace", req.Namespace, "name", req.Name}, extra...)

	if obj != nil {
		if rv := obj.GetResourceVersion(); rv != "" {
			args = append(args, "resourceVersion", rv)
		}
	}

	args = append(args, extractStatusErrorFields(err)...)
	log.Error(err, fmt.Sprintf("%s: %s", kind, msg), args...)
}

// extractStatusErrorFields returns structured key/value pairs from a
// *apierrors.StatusError if err is or wraps one.
func extractStatusErrorFields(err error) []any {
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) {
		return nil
	}

	st := statusErr.Status()
	fields := []any{
		"apiStatusCode", st.Code,
		"apiReason", string(st.Reason),
	}

	if st.Details != nil && st.Details.RetryAfterSeconds > 0 {
		fields = append(fields, "retryAfterSeconds", st.Details.RetryAfterSeconds)
	}

	return fields
}

// -----------------------------------------------------------------------------
// Status Condition Helpers
// -----------------------------------------------------------------------------

// trackedConditionTypes are the operator-owned condition types whose transitions
// are logged at Info level.
var trackedConditionTypes = []string{conditionReady, conditionDegraded, conditionProgressing, conditionAccepted, conditionObservabilityReady}

// conditionSnapshot captures the Status and Reason of each tracked condition
// type before mutation. A nil entry means the condition was absent.
type conditionSnapshot map[string]*metav1.Condition

func snapshotConditions(conditions []metav1.Condition) conditionSnapshot {
	snap := make(conditionSnapshot, len(trackedConditionTypes))
	for _, ct := range trackedConditionTypes {
		if c := apimeta.FindStatusCondition(conditions, ct); c != nil {
			cpy := *c
			snap[ct] = &cpy
		}
	}
	return snap
}

// logConditionTransitions compares before and after snapshots and logs at Info
// for each tracked condition whose Status changed, appeared, or disappeared.
// Idempotent no-ops (same Status+Reason) are silent.
func logConditionTransitions(log logr.Logger, req ctrl.Request, kind string, before conditionSnapshot, after []metav1.Condition) {
	for _, ct := range trackedConditionTypes {
		prev := before[ct]
		cur := apimeta.FindStatusCondition(after, ct)

		switch {
		case prev == nil && cur == nil:
			continue
		case prev == nil && cur != nil:
			logInfo(log, req, kind, "Condition set",
				"condition", ct,
				"fromStatus", "",
				"toStatus", string(cur.Status),
				"reason", cur.Reason)
		case prev != nil && cur == nil:
			logInfo(log, req, kind, "Condition removed",
				"condition", ct,
				"fromStatus", string(prev.Status),
				"toStatus", "")
		default:
			if prev.Status == cur.Status && prev.Reason == cur.Reason {
				continue
			}
			logInfo(log, req, kind, "Condition changed",
				"condition", ct,
				"fromStatus", string(prev.Status),
				"toStatus", string(cur.Status),
				"reason", cur.Reason)
		}
	}
}

// isConditionCurrent reports whether a condition already has Status=True,
// the given reason, and observedGeneration. Used to short-circuit status patches
// and avoid emitting duplicate events on every reconcile.
func isConditionCurrent(conditions []metav1.Condition, condType, reason string, generation int64) bool {
	c := apimeta.FindStatusCondition(conditions, condType)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == reason && c.ObservedGeneration == generation
}

// setCondition sets conditionType to status, stamped with generation and a
// message truncated to the API limit.
func setCondition(conditions *[]metav1.Condition, generation int64, conditionType string, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            truncateMessage(message, maxConditionMessageBytes),
	})
}

// applyStatusConditionDegraded mutates conditions to a Degraded state. It does
// not log; call logConditionTransitions after a successful Status().Patch.
func applyStatusConditionDegraded(conditions *[]metav1.Condition, generation int64, reason, message string) {
	setCondition(conditions, generation, conditionReady, metav1.ConditionFalse, reason, message)
	setCondition(conditions, generation, conditionDegraded, metav1.ConditionTrue, reason, message)
	apimeta.RemoveStatusCondition(conditions, conditionProgressing)
}

// applyStatusProgressing mutates conditions to a Progressing state. It does not
// log; call logConditionTransitions after a successful Status().Patch.
func applyStatusProgressing(conditions *[]metav1.Condition, generation int64, reason, message string) {
	setCondition(conditions, generation, conditionReady, metav1.ConditionFalse, reason, message)
	setCondition(conditions, generation, conditionProgressing, metav1.ConditionTrue, reason, message)
}

// maxEventNoteBytes is the maximum size of the note field in events.k8s.io/v1.
// Events exceeding this limit are silently rejected by the API server.
const maxEventNoteBytes = 1024

// maxConditionMessageBytes is the API's limit on a condition message; a longer
// one fails the whole status patch.
const maxConditionMessageBytes = 32768

// truncateEventNote truncates a message to fit within the events v1 API note
// field limit.
func truncateEventNote(msg string) string {
	return truncateMessage(msg, maxEventNoteBytes)
}

// truncateMessage shortens msg to at most limit bytes, without splitting a
// UTF-8 character, and marks the cut with "...".
func truncateMessage(msg string, limit int) string {
	if len(msg) <= limit {
		return msg
	}
	cut := limit - len("...")
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "..."
}

// patchStatus takes the merge baseline, runs mutate, patches the status
// subresource and logs condition transitions once the patch succeeds. On
// failure it logs failMsg with the API error details and returns the error.
func patchStatus(
	ctx context.Context,
	statusWriter client.StatusWriter,
	log logr.Logger,
	req ctrl.Request,
	kind string,
	obj client.Object,
	conditions *[]metav1.Condition,
	failMsg string,
	mutate func(),
) error {
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	before := snapshotConditions(*conditions)
	mutate()
	if err := statusWriter.Patch(ctx, obj, patch); err != nil {
		logAPIError(log, req, kind, err, failMsg, obj)
		return err
	}
	logConditionTransitions(log, req, kind, before, *conditions)
	return nil
}

// patchDegraded marks a resource as Degraded at its current generation, emits
// a Warning event (even when the patch then fails), and patches the status.
// Optional mutations run after the merge baseline is taken, so a caller can
// drop fields (e.g. an accepted record that cannot be delivered) in the same
// patch.
func patchDegraded(
	ctx context.Context,
	statusWriter client.StatusWriter,
	recorder events.EventRecorder,
	log logr.Logger,
	req ctrl.Request,
	kind string,
	obj client.Object,
	conditions *[]metav1.Condition,
	reason, message string,
	mutate ...func(),
) error {
	recorder.Eventf(obj, nil, "Warning", reason, "Reconcile", truncateEventNote(message))
	return patchStatus(ctx, statusWriter, log, req, kind, obj, conditions, "Failed to patch status", func() {
		for _, m := range mutate {
			m()
		}
		applyStatusConditionDegraded(conditions, obj.GetGeneration(), reason, message)
	})
}

// applyStatusNotAccepted mutates conditions to signal that the Engine is not
// accepted (e.g., target not found or target conflict). It clears Progressing
// and Degraded and sets Ready=False.
func applyStatusNotAccepted(conditions *[]metav1.Condition, generation int64, reason, message string) {
	setCondition(conditions, generation, conditionAccepted, metav1.ConditionFalse, reason, message)
	setCondition(conditions, generation, conditionReady, metav1.ConditionFalse, reason, message)
	apimeta.RemoveStatusCondition(conditions, conditionDegraded)
	apimeta.RemoveStatusCondition(conditions, conditionProgressing)
}

// patchNotAccepted marks a resource as not accepted at its current
// generation, emits a Warning event, and patches the status in a single call.
func patchNotAccepted(
	ctx context.Context,
	statusWriter client.StatusWriter,
	recorder events.EventRecorder,
	log logr.Logger,
	req ctrl.Request,
	kind string,
	obj client.Object,
	conditions *[]metav1.Condition,
	reason, message string,
	mutate ...func(),
) error {
	recorder.Eventf(obj, nil, "Warning", reason, "Reconcile", truncateEventNote(message))
	return patchStatus(ctx, statusWriter, log, req, kind, obj, conditions, "Failed to patch status", func() {
		for _, m := range mutate {
			m()
		}
		applyStatusNotAccepted(conditions, obj.GetGeneration(), reason, message)
	})
}

// applyStatusReady mutates conditions to Ready=True, clears Degraded and
// Progressing. Accepted is managed separately by the Engine reconciler.
func applyStatusReady(conditions *[]metav1.Condition, generation int64, reason, message string) {
	setCondition(conditions, generation, conditionReady, metav1.ConditionTrue, reason, message)
	apimeta.RemoveStatusCondition(conditions, conditionDegraded)
	apimeta.RemoveStatusCondition(conditions, conditionProgressing)
}

// patchReady marks a resource as Ready at its current generation, emits a
// Normal event, and patches the status in a single call. It mirrors
// patchDegraded for the success path.
func patchReady(
	ctx context.Context,
	statusWriter client.StatusWriter,
	recorder events.EventRecorder,
	log logr.Logger,
	req ctrl.Request,
	kind string,
	obj client.Object,
	conditions *[]metav1.Condition,
	reason, message string,
) error {
	recorder.Eventf(obj, nil, "Normal", reason, "Reconcile", truncateEventNote(message))
	return patchStatus(ctx, statusWriter, log, req, kind, obj, conditions, "Failed to patch status", func() {
		applyStatusReady(conditions, obj.GetGeneration(), reason, message)
	})
}

// -----------------------------------------------------------------------------
// Watch Mapper Helpers
// -----------------------------------------------------------------------------

// collectRequests filters a slice of Kubernetes objects by a predicate and
// returns reconcile.Requests for each match.
func collectRequests[E any, P interface {
	*E
	client.Object
}](items []E, match func(P) bool) []reconcile.Request {
	var requests []reconcile.Request
	for i := range items {
		p := P(&items[i])
		if match(p) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      p.GetName(),
					Namespace: p.GetNamespace(),
				},
			})
		}
	}
	return requests
}

// listEngineRequests lists the Engines in namespace that match fields and
// returns a reconcile.Request for each. Callers decide how to report errors.
func listEngineRequests(ctx context.Context, c client.Reader, namespace string, fields client.MatchingFields) ([]reconcile.Request, error) {
	var engines wafv1alpha1.EngineList
	if err := c.List(ctx, &engines, client.InNamespace(namespace), fields); err != nil {
		return nil, err
	}
	return collectRequests(engines.Items, func(*wafv1alpha1.Engine) bool { return true }), nil
}

// -----------------------------------------------------------------------------
// Predicate Helpers
// -----------------------------------------------------------------------------

// annotationChangedPredicate returns a predicate that triggers on Update events
// when the value of the specified annotation key differs between old and new objects.
func annotationChangedPredicate(key string) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return e.ObjectOld.GetAnnotations()[key] != e.ObjectNew.GetAnnotations()[key]
		},
	}
}

// -----------------------------------------------------------------------------
// Client Operation Helpers
// -----------------------------------------------------------------------------

// fieldManager is the server-side apply field manager name for this operator.
const fieldManager = "coraza-kubernetes-operator"

// serverSideApply applies an unstructured Kubernetes object using server-side
// apply. This avoids the optimistic concurrency conflicts inherent in
// Get-then-Update patterns by using field ownership for conflict detection.
//
// The desired object must have its GVK and name set.
func serverSideApply(ctx context.Context, c client.Client, desired *unstructured.Unstructured) error {
	gvk := desired.GetObjectKind().GroupVersionKind()
	if gvk.Empty() {
		return errors.New("desired object must have GroupVersionKind set")
	}

	if desired.GetName() == "" {
		return errors.New("desired object must have a name set")
	}
	if desired.GetNamespace() == "" {
		desired.SetNamespace(corev1.NamespaceDefault)
	}

	if err := c.Patch(ctx, desired, client.Apply, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("server-side apply %s %s/%s: %w", gvk.Kind, desired.GetNamespace(), desired.GetName(), err)
	}
	return nil
}

// buildAcceptReadyMessage constructs the Ready condition message after a
// successful acceptance. When unsupportedMsg is non-empty (annotation override
// active), the detected unsupported rules are appended so they remain visible
// in the status.
func buildAcceptReadyMessage(namespace, name, unsupportedMsg string) string {
	msg := fmt.Sprintf("Successfully accepted rules for %s/%s", namespace, name)
	if unsupportedMsg != "" {
		msg += "\n[annotation override] " + unsupportedMsg
	}

	return msg
}
