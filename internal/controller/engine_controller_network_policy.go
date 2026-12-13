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
	"maps"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy RBAC
// -----------------------------------------------------------------------------

// namespace=system is a kubebuilder placeholder replaced during manifest
// generation with the operator's actual namespace, restricting NetworkPolicy
// RBAC to the operator namespace only.
//
// +kubebuilder:rbac:groups=networking.k8s.io,namespace=system,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Constants
// -----------------------------------------------------------------------------

const (
	// networkPolicyFinalizer is added to Engine resources to guarantee that the
	// cross-namespace NetworkPolicy is deleted before the Engine is removed.
	// Without this, the Engine and NetworkPolicy live in different namespaces so
	// ownerReference-based garbage collection cannot be used.
	networkPolicyFinalizer = "waf.k8s.coraza.io/network-policy-cleanup"

	// NetworkPolicyGenerateName is the prefix used with GenerateName for all
	// created NetworkPolicy resources.
	NetworkPolicyGenerateName = "coraza-ecds-"

	// operatorPodLabelKey and operatorPodLabelValue identify the operator pods
	// targeted by the ECDS NetworkPolicy. These match the labels set by
	// the Helm chart's selectorLabels template.
	operatorPodLabelKey   = "control-plane"
	operatorPodLabelValue = "coraza-controller-manager"

	// networkPolicyEngineLabelNamespace identifies the owning Engine's namespace
	// because the NetworkPolicy lives in the operator namespace.
	networkPolicyEngineLabelNamespace = "waf.k8s.coraza.io/engine-namespace"
)

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Lookup
// -----------------------------------------------------------------------------

// engineNetworkPolicyLabels returns the label selector used to find the
// NetworkPolicy owned by a given Engine.
func engineNetworkPolicyLabels(engineNamespace, engineName string) client.MatchingLabels {
	return client.MatchingLabels{
		engineNameLabel:                   engineName,
		networkPolicyEngineLabelNamespace: engineNamespace,
	}
}

// findNetworkPolicyForEngine lists NetworkPolicies in the operator namespace
// that belong to the given Engine. Returns the first match or nil.
func (r *EngineReconciler) findNetworkPolicyForEngine(ctx context.Context, engineNamespace, engineName string) (*networkingv1.NetworkPolicy, error) {
	var list networkingv1.NetworkPolicyList
	if err := r.List(ctx, &list,
		client.InNamespace(r.operatorNamespace),
		engineNetworkPolicyLabels(engineNamespace, engineName),
	); err != nil {
		return nil, fmt.Errorf("list NetworkPolicies: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	return &list.Items[0], nil
}

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Finalizer
// -----------------------------------------------------------------------------

// ensureNetworkPolicyFinalizer adds the finalizer to the Engine if it is not
// already present. Returns true if the Engine was patched.
func (r *EngineReconciler) ensureNetworkPolicyFinalizer(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) (bool, error) {
	if controllerutil.ContainsFinalizer(engine, networkPolicyFinalizer) {
		return false, nil
	}

	patch := client.MergeFrom(engine.DeepCopy())
	controllerutil.AddFinalizer(engine, networkPolicyFinalizer)
	if err := r.Patch(ctx, engine, patch); err != nil {
		logAPIError(log, req, "Engine", err, "Failed to add NetworkPolicy finalizer", engine)
		return false, err
	}
	logDebug(log, req, "Engine", "Added NetworkPolicy finalizer")
	return true, nil
}

// handleNetworkPolicyDeletion cleans up the NetworkPolicy and removes the
// finalizer so the Engine can be garbage-collected. Returns true when the
// Engine is being deleted and the caller should stop reconciling.
func (r *EngineReconciler) handleNetworkPolicyDeletion(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) (bool, error) {
	if engine.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if !controllerutil.ContainsFinalizer(engine, networkPolicyFinalizer) {
		return true, nil
	}

	if err := r.cleanupNetworkPolicy(ctx, log, req); err != nil {
		return true, err
	}

	patch := client.MergeFrom(engine.DeepCopy())
	controllerutil.RemoveFinalizer(engine, networkPolicyFinalizer)
	if err := r.Patch(ctx, engine, patch); err != nil {
		logAPIError(log, req, "Engine", err, "Failed to remove NetworkPolicy finalizer", engine)
		return true, err
	}
	logDebug(log, req, "Engine", "Removed NetworkPolicy finalizer")
	return true, nil
}

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Apply / Delete
// -----------------------------------------------------------------------------

// applyNetworkPolicy creates or updates a NetworkPolicy in the operator namespace
// that allows ingress from the Engine's gateway pods to the ECDS listener.
func (r *EngineReconciler) applyNetworkPolicy(ctx context.Context, log logr.Logger, req ctrl.Request, engine *wafv1alpha1.Engine) error {
	ws := targetLabelSelector(engine)
	if ws == nil || (len(ws.MatchLabels) == 0 && len(ws.MatchExpressions) == 0) {
		return fmt.Errorf("cannot derive a valid workload selector from spec.target: ensure target type and name are set")
	}

	existing, err := r.findNetworkPolicyForEngine(ctx, engine.Namespace, engine.Name)
	if err != nil {
		return err
	}

	desired := r.buildNetworkPolicy(engine)

	if existing != nil {
		// Update the existing NetworkPolicy in place.
		desired.Name = existing.Name
		desired.GenerateName = ""
		desired.ResourceVersion = existing.ResourceVersion
		// Metadata another writer set is kept: removing it would have the
		// Engine and that writer undo each other's update. The Engine sets no
		// owner reference or finalizer on the policy.
		desired.Labels = withForeignMetadata(desired.Labels, existing.Labels)
		desired.Annotations = withForeignMetadata(desired.Annotations, existing.Annotations)
		desired.OwnerReferences = existing.OwnerReferences
		desired.Finalizers = existing.Finalizers
		if networkPolicyMatches(existing, desired) {
			return nil
		}
		logDebug(log, req, "Engine", "Updating ECDS NetworkPolicy", "networkPolicyName", existing.Name)
		if err := r.Update(ctx, desired); err != nil {
			logAPIError(log, req, "Engine", err, "Failed to update NetworkPolicy", desired)
			return err
		}
		logInfo(log, req, "Engine", "NetworkPolicy updated", "networkPolicyName", desired.Name, "networkPolicyNamespace", desired.Namespace)
		return nil
	}

	logDebug(log, req, "Engine", "Creating ECDS NetworkPolicy")
	if err := r.Create(ctx, desired); err != nil {
		logAPIError(log, req, "Engine", err, "Failed to create NetworkPolicy", desired)
		return err
	}
	logInfo(log, req, "Engine", "NetworkPolicy created", "networkPolicyName", desired.Name, "networkPolicyNamespace", desired.Namespace)
	return nil
}

// withForeignMetadata returns desired with the keys of existing it does not set.
func withForeignMetadata(desired, existing map[string]string) map[string]string {
	if len(existing) == 0 {
		return desired
	}
	merged := maps.Clone(existing)
	maps.Copy(merged, desired)
	return merged
}

func networkPolicyMatches(existing, desired *networkingv1.NetworkPolicy) bool {
	return existing.DeletionTimestamp.IsZero() &&
		existing.Name == desired.Name &&
		existing.Namespace == desired.Namespace &&
		apiequality.Semantic.DeepEqual(existing.Labels, desired.Labels) &&
		apiequality.Semantic.DeepEqual(existing.Annotations, desired.Annotations) &&
		apiequality.Semantic.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) &&
		apiequality.Semantic.DeepEqual(existing.Finalizers, desired.Finalizers) &&
		apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec)
}

// cleanupNetworkPolicy removes NetworkPolicies associated with an Engine.
func (r *EngineReconciler) cleanupNetworkPolicy(ctx context.Context, log logr.Logger, req ctrl.Request) error {
	var list networkingv1.NetworkPolicyList
	if err := r.List(ctx, &list,
		client.InNamespace(r.operatorNamespace),
		engineNetworkPolicyLabels(req.Namespace, req.Name),
	); err != nil {
		logAPIError(log, req, "Engine", err, "Failed to list NetworkPolicies for cleanup", nil,
			"operatorNamespace", r.operatorNamespace)
		return err
	}

	for i := range list.Items {
		if err := r.Delete(ctx, &list.Items[i]); err != nil {
			if client.IgnoreNotFound(err) != nil {
				logAPIError(log, req, "Engine", err, "Failed to cleanup NetworkPolicy", &list.Items[i])
				return err
			}
		} else {
			logInfo(log, req, "Engine", "NetworkPolicy cleaned up", "networkPolicyName", list.Items[i].Name)
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Builder
// -----------------------------------------------------------------------------

func (r *EngineReconciler) buildNetworkPolicy(engine *wafv1alpha1.Engine) *networkingv1.NetworkPolicy {
	protocol := corev1.ProtocolTCP
	listenPort := r.xdsConfig.ListenPort
	if listenPort <= 0 {
		listenPort = DefaultXDSListenPort
	}
	port := intstr.FromInt32(listenPort)

	ws := targetLabelSelector(engine)
	if ws == nil {
		ws = &metav1.LabelSelector{}
	}
	podSelector := ws.DeepCopy()

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: NetworkPolicyGenerateName,
			Namespace:    r.operatorNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":    "coraza-kubernetes-operator",
				engineNameLabel:                   engine.Name,
				networkPolicyEngineLabelNamespace: engine.Namespace,
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					operatorPodLabelKey: operatorPodLabelValue,
				},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From: []networkingv1.NetworkPolicyPeer{
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"kubernetes.io/metadata.name": engine.Namespace,
								},
							},
							PodSelector: podSelector,
						},
					},
					Ports: []networkingv1.NetworkPolicyPort{
						{
							Protocol: &protocol,
							Port:     &port,
						},
					},
				},
			},
		},
	}
}

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Watch Predicate
// -----------------------------------------------------------------------------

// networkPolicyPredicate filters NetworkPolicy watch events to reconcile on:
//   - Create and Delete of operator-managed policies
//   - Update of one when ownedObjectDriftPredicate passes it, enabling drift
//     detection. The policy may carry the Engine label before or after the
//     update, so that the removal of the label is seen too.
//
// Managedfields-only updates (from server-side-apply) are not passed, so they
// won't trigger reconciles, preventing reconcile loops.
func networkPolicyPredicate() predicate.Predicate {
	hasLabel := func(obj client.Object) bool {
		if obj == nil {
			return false
		}
		_, ok := obj.GetLabels()[engineNameLabel]
		return ok
	}
	drift := ownedObjectDriftPredicate()

	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return hasLabel(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return hasLabel(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return hasLabel(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return (hasLabel(e.ObjectOld) || hasLabel(e.ObjectNew)) && drift.Update(e)
		},
	}
}

// -----------------------------------------------------------------------------
// Engine Controller - NetworkPolicy Watch Mapper
// -----------------------------------------------------------------------------

func (r *EngineReconciler) findEnginesForNetworkPolicy(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	name := labels[engineNameLabel]
	ns := labels[networkPolicyEngineLabelNamespace]
	if name == "" || ns == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}}}
}
