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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

// createTestGateway creates a Gateway resource in the envtest cluster for target
// validation tests. The resource is cleaned up via t.Cleanup. The returned
// object can be used for manual deletion in tests that need to remove the
// Gateway mid-test (the cleanup will log but not fail on NotFound).
func createTestGateway(t *testing.T, ctx context.Context, c client.Client, name, namespace string) *gatewayv1.Gateway {
	t.Helper()
	gw := &gatewayv1.Gateway{}
	gw.SetName(name)
	gw.SetNamespace(namespace)
	gw.Spec = gatewayv1.GatewaySpec{
		GatewayClassName: "istio",
		Listeners: []gatewayv1.Listener{
			{
				Name:     "http",
				Port:     gatewayv1.PortNumber(80),
				Protocol: gatewayv1.HTTPProtocolType,
			},
		},
	}
	require.NoError(t, c.Create(ctx, gw))
	t.Cleanup(func() {
		if err := c.Delete(ctx, gw); err != nil && !apierrors.IsNotFound(err) {
			t.Logf("Failed to delete gateway: %v", err)
		}
	})
	return gw
}

func TestEngineReconciler_ReconcileNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating reconciler for non-existent engine test")
	reconciler := newTestEngineReconciler(ns)

	t.Log("Reconciling non-existent engine - should not error")
	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "non-existent",
			Namespace: ns,
		},
	})

	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestEngineReconciler_ReconcileMissingRuleSet(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "test-gw", ns)

	t.Log("Creating test engine referencing non-existent RuleSet")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "test-engine-missing-ruleset",
		Namespace:   ns,
		RuleSetName: "non-existent-ruleset",
	})
	createAll(t, ctx, engine)

	t.Log("Reconciling Engine with missing RuleSet")
	reconciler := newTestEngineReconciler(ns)
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues after a short delay
	// (metadata-only changes don't bump generation, so the predicate would
	// filter out the update event).
	result, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile detects the missing RuleSet and marks Engine degraded.
	result, err = reconciler.Reconcile(ctx, req)

	t.Log("Verifying reconciliation behavior")
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestEngineReconciler_ReconcileIstioDriver(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "test-gw", ns)

	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "test-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)
	acceptTestRuleSet(t, ctx, ruleset, testAcceptRuleText)

	t.Log("Creating test engine with Istio driver")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:      "test-engine",
		Namespace: ns,
	})
	createAll(t, ctx, engine)

	t.Log("Reconciling Istio Engine")
	recorder := utils.NewFakeRecorder()
	// The operator namespace differs from the Engine's, as in a real install.
	reconciler := newTestEngineReconciler(testNamespace)
	reconciler.Recorder = recorder
	engineReq := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues after a short delay.
	result, err := reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile provisions the configuration and attachment.
	result, err = reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "a fail-closed Engine needs no deferred bootstrap requeue")

	t.Log("Verifying engine status")
	var updated wafv1alpha1.Engine
	err = k8sClient.Get(ctx, types.NamespacedName{
		Name:      engine.Name,
		Namespace: engine.Namespace,
	}, &updated)
	require.NoError(t, err)
	require.NotNil(t, updated.Status)
	require.NotNil(t, updated.Status.AcceptedConfiguration, "acceptedConfiguration should be recorded")
	requireCondition(t, updated.Status.Conditions, "Ready", metav1.ConditionTrue, reasonConfigurationAccepted)
	acceptedCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Accepted")
	require.NotNil(t, acceptedCond)
	assert.Equal(t, metav1.ConditionTrue, acceptedCond.Status)

	requireEnvoyFilterExists(t, ctx, engine.Name, engine.Namespace)

	assert.True(t, recorder.HasEvent("Normal", reasonConfigurationAccepted),
		"expected Normal/%s event; got: %v", reasonConfigurationAccepted, recorder.Events)
}

func TestEngineReconciler_StatusUpdateHandling(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "test-gw", ns)

	t.Log("Creating test engine for status update testing")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:      "status-test",
		Namespace: ns,
	})
	createAll(t, ctx, engine)

	t.Log("Reconciling engine to verify status update")
	reconciler := newTestEngineReconciler(ns)
	engineReq := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues after a short delay.
	result, err := reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile proceeds with status updates.
	_, err = reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)

	t.Log("Verifying status conditions were set")
	var updated wafv1alpha1.Engine
	err = k8sClient.Get(ctx, types.NamespacedName{
		Name:      engine.Name,
		Namespace: engine.Namespace,
	}, &updated)
	require.NoError(t, err)
	require.NotNil(t, updated.Status)
	if len(updated.Status.Conditions) > 0 {
		condition := updated.Status.Conditions[0]
		assert.NotEmpty(t, condition.Type)
		assert.NotEmpty(t, condition.Status)
		assert.NotEmpty(t, condition.Reason)
	}
}

// getNestedMap retrieves a nested map from an unstructured object
func getNestedMap(obj map[string]any, key string) (map[string]any, bool, error) {
	val, found := obj[key]
	if !found {
		return nil, false, nil
	}
	mapVal, ok := val.(map[string]any)
	if !ok {
		return nil, false, assert.AnError
	}
	return mapVal, true, nil
}

func TestEngineReconciler_HandleInvalidDriverConfiguration_NilStatus(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	engine := &wafv1alpha1.Engine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nil-status-engine",
			Namespace: ns,
		},
		Spec: wafv1alpha1.EngineSpec{
			RuleSet: wafv1alpha1.RuleSetReference{Name: "test-ruleset"},
		},
	}
	// Status is nil (zero value for *EngineStatus).
	require.Nil(t, engine.Status, "precondition: Status must be nil")

	reconciler := newTestEngineReconciler(ns)

	// handleInvalidDriverConfiguration must not panic when engine.Status is nil.
	err := reconciler.handleInvalidDriverConfiguration(ctx, ctrl.Log, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}, engine)
	require.Error(t, err, "should return an error for unsupported driver type")
	assert.Contains(t, err.Error(), "unsupported driver type")
	assert.NotNil(t, engine.Status, "Status should be initialized after the call")
}

func TestEngineReconciler_SelectDriver_NilDriverDefaultsToWasm(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "selectdriver-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)

	validEngine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "selectdriver-nil-driver",
		Namespace:   ns,
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, validEngine)

	// Fetch back and strip the driver — should default to wasm.
	var fetched wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{
		Name:      validEngine.Name,
		Namespace: validEngine.Namespace,
	}, &fetched))
	fetched.Spec.Driver = wafv1alpha1.DriverConfig{}
	if fetched.Status == nil {
		fetched.Status = &wafv1alpha1.EngineStatus{}
	}

	reconciler := newTestEngineReconciler(ns)

	// selectDriver with nil driver should default to wasm and not panic.
	_, err := reconciler.selectDriver(ctx, ctrl.Log, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      fetched.Name,
			Namespace: fetched.Namespace,
		},
	}, &fetched)
	require.NoError(t, err)
}

func TestEngineReconciler_NilTargetRef_MarksDegraded(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	// Create a valid engine so the status patch inside
	// provisionWasmDriver can talk to the API server.
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "nil-ws-engine",
		Namespace:   ns,
		RuleSetName: "test-ruleset",
	})
	createAll(t, ctx, engine)

	reconciler := newTestEngineReconciler(ns)
	engineReq := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// Fetch the persisted engine and clear TargetRef in-memory to
	// simulate bypassed CRD validation (e.g. direct API write). We cannot
	// use k8sClient.Update because the CRD webhook rejects the change.
	var fetched wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, engineReq.NamespacedName, &fetched))
	fetched.Spec.Target = wafv1alpha1.EngineTarget{}
	if fetched.Status == nil {
		fetched.Status = &wafv1alpha1.EngineStatus{}
	}

	// Call provisionWasmDriver directly — it should detect the empty
	// TargetRef and mark the Engine Degraded instead of creating an
	// EnvoyFilter without a valid Gateway target reference.
	_, err := reconciler.provisionWasmDriver(ctx, ctrl.Log, engineReq, &fetched)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "target is required")

	var updated wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, engineReq.NamespacedName, &updated))
	require.NotNil(t, updated.Status)

	degradedCond := requireCondition(t, updated.Status.Conditions, "Degraded", metav1.ConditionTrue, "InvalidConfiguration")
	assert.Contains(t, degradedCond.Message, "target is required")
}

func TestEngineReconciler_ValidationRejection(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	tests := []struct {
		name          string
		engineFunc    func() *wafv1alpha1.Engine
		expectedError string
	}{
		{
			name: "ruleset with empty name",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.RuleSet = wafv1alpha1.RuleSetReference{
					Name: "",
				}
				return engine
			},
			expectedError: "spec.ruleSet: Required value",
		},
		{
			name: "targetRef missing",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target = wafv1alpha1.EngineTarget{}
				return engine
			},
			expectedError: "spec.target: Required value",
		},
		{
			name: "targetRef name exceeds label value limit (64 chars)",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Name = "a234567890123456789012345678901234567890123456789012345678901234"
				return engine
			},
			expectedError: "spec.target.name",
		},
		{
			name: "target name with spaces rejected",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Name = "my gateway"
				return engine
			},
			expectedError: "spec.target.name",
		},
		{
			name: "target name starting with hyphen rejected",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Name = "-my-gw"
				return engine
			},
			expectedError: "spec.target.name",
		},
		{
			name: "target name with dots rejected",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Name = "my.gateway"
				return engine
			},
			expectedError: "name must be a valid DNS-1035 label",
		},
		{
			name: "target name starting with digit rejected",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Name = "123-gw"
				return engine
			},
			expectedError: "name must be a valid DNS-1035 label",
		},
		{
			name: "invalid provider rejected",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Provider = "InvalidProvider"
				return engine
			},
			expectedError: "spec.target.provider",
		},
		{
			name: "provider Istio accepted with Gateway target type",
			engineFunc: func() *wafv1alpha1.Engine {
				engine := utils.NewTestEngine(utils.EngineOptions{})
				engine.Spec.Target.Provider = wafv1alpha1.EngineTargetProviderIstio
				engine.Spec.Target.Type = wafv1alpha1.EngineTargetTypeGateway
				return engine
			},
			expectedError: "",
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := tt.engineFunc()
			engine.Name = fmt.Sprintf("validation-test-%d", i)
			engine.Namespace = ns

			err := k8sClient.Create(ctx, engine)
			if tt.expectedError == "" {
				require.NoError(t, err, "expected creation to succeed")
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			}
		})
	}
}

func TestEngineReconciler_ProviderImmutable(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:      "immutable-provider-test",
		Namespace: ns,
	})
	createAll(t, ctx, engine)

	var fetched wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(engine), &fetched))

	fetched.Spec.Target.Provider = "Istio"
	err := k8sClient.Update(ctx, &fetched)
	require.NoError(t, err, "updating with the same provider value should succeed")

	// NOTE: We cannot test rejection of a different provider value via the
	// API server because the enum validation (Enum=Istio) rejects unknown
	// values before the transition rule evaluates. The oldSelf CEL rule
	// will be exercised once additional providers are added to the enum.
}

func TestEngineReconciler_DegradedWhenRuleSetDegraded(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "test-gw", ns)

	t.Log("Creating RuleSet with a Degraded status condition")
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "degraded-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleSet)

	t.Log("Setting RuleSet status to Degraded")
	patch := client.MergeFrom(ruleSet.DeepCopy())
	apimeta.SetStatusCondition(&ruleSet.Status.Conditions, metav1.Condition{
		Type:               "Degraded",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: ruleSet.Generation,
		Reason:             "UnsupportedRules",
		Message:            "rule 950150: response body inspection is unsupported",
		LastTransitionTime: metav1.Now(),
	})
	apimeta.SetStatusCondition(&ruleSet.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: ruleSet.Generation,
		Reason:             "UnsupportedRules",
		Message:            "rule 950150: response body inspection is unsupported",
		LastTransitionTime: metav1.Now(),
	})
	require.NoError(t, k8sClient.Status().Patch(ctx, ruleSet, patch))

	t.Log("Creating Engine referencing the degraded RuleSet")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "engine-with-degraded-ruleset",
		Namespace:   ns,
		RuleSetName: ruleSet.Name,
	})
	engine.Spec.Observability.Mode = wafv1alpha1.ObservabilityModeDisabled
	createAll(t, ctx, engine)

	t.Log("Reconciling Engine")
	recorder := utils.NewFakeRecorder()
	reconciler := newTestEngineReconciler(ns)
	reconciler.Recorder = recorder
	engineReq := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues after a short delay.
	result, err := reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile detects the degraded RuleSet.
	result, err = reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	t.Log("Verifying Engine is marked Degraded with reason RuleSetDegraded")
	var updated wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{
		Name:      engine.Name,
		Namespace: engine.Namespace,
	}, &updated))

	require.NotNil(t, updated.Status)
	degradedCond := requireCondition(t, updated.Status.Conditions, "Degraded", metav1.ConditionTrue, "RuleSetDegraded")
	assert.Contains(t, degradedCond.Message, ruleSet.Name)

	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
	require.NotNil(t, readyCond)
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)

	assert.True(t, recorder.HasEvent("Warning", "RuleSetDegraded"),
		"expected Warning/RuleSetDegraded event; got: %v", recorder.Events)
}

func TestEngineReconciler_NetworkPolicyCreated(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "test-gw", ns)

	t.Log("Creating RuleSet for NetworkPolicy test")
	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "netpol-test-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)
	acceptTestRuleSet(t, ctx, ruleset, testAcceptRuleText)

	t.Log("Creating test engine with gateway workload selector")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "netpol-test-engine",
		Namespace:   ns,
		RuleSetName: ruleset.Name,
		GatewayName: "test-gw",
	})
	createAll(t, ctx, engine)

	t.Log("Reconciling engine with operator namespace set")
	reconciler := newTestEngineReconciler(ns)
	engineReq := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues after a short delay
	// (metadata-only changes don't bump generation, so the predicate would
	// filter out the update event).
	result, err := reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "first reconcile should requeue after adding finalizer")

	t.Log("Verifying finalizer was added to Engine")
	var updatedEngine wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: engine.Name, Namespace: engine.Namespace}, &updatedEngine))
	assert.Contains(t, updatedEngine.Finalizers, "waf.k8s.coraza.io/network-policy-cleanup",
		"Engine should have the NetworkPolicy cleanup finalizer")

	// Second reconcile proceeds with provisioning.
	result, err = reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	t.Log("Verifying NetworkPolicy was created")
	var npList networkingv1.NetworkPolicyList
	err = k8sClient.List(ctx, &npList,
		client.InNamespace(ns),
		engineNetworkPolicyLabels(engine.Namespace, engine.Name),
	)
	require.NoError(t, err)
	require.Len(t, npList.Items, 1, "exactly one NetworkPolicy should exist for the Engine")
	np := npList.Items[0]

	t.Log("Verifying NetworkPolicy is named after its Engine")
	assert.Equal(t, "coraza-ecds-"+engine.Namespace+"."+engine.Name, np.Name)

	t.Log("Verifying NetworkPolicy labels")
	assert.Equal(t, engine.Name, np.Labels["waf.k8s.coraza.io/engine-name"])
	assert.Equal(t, engine.Namespace, np.Labels["waf.k8s.coraza.io/engine-namespace"])
	assert.Equal(t, "coraza-kubernetes-operator", np.Labels["app.kubernetes.io/managed-by"])

	t.Log("Verifying NetworkPolicy targets operator pods")
	assert.Equal(t, operatorPodLabelValue, np.Spec.PodSelector.MatchLabels[operatorPodLabelKey])

	t.Log("Verifying NetworkPolicy allows ingress only from gateway pods")
	require.Len(t, np.Spec.PolicyTypes, 1)
	assert.Equal(t, networkingv1.PolicyTypeIngress, np.Spec.PolicyTypes[0])
	require.Len(t, np.Spec.Ingress, 1)
	require.Len(t, np.Spec.Ingress[0].From, 1)

	peer := np.Spec.Ingress[0].From[0]
	require.NotNil(t, peer.NamespaceSelector)
	assert.Equal(t, engine.Namespace, peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"])
	require.NotNil(t, peer.PodSelector)
	assert.Equal(t, "test-gw", peer.PodSelector.MatchLabels["gateway.networking.k8s.io/gateway-name"])

	t.Log("Verifying NetworkPolicy allows only the ECDS listener port")
	require.Len(t, np.Spec.Ingress[0].Ports, 1)
	assert.Equal(t, int32(DefaultXDSListenPort), np.Spec.Ingress[0].Ports[0].Port.IntVal)

	t.Log("Verifying finalizer blocks deletion and cleans up NetworkPolicy")
	require.NoError(t, k8sClient.Delete(ctx, engine))

	// The Engine should still exist (blocked by finalizer) but have a DeletionTimestamp.
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: engine.Name, Namespace: engine.Namespace}, &updatedEngine))
	assert.False(t, updatedEngine.DeletionTimestamp.IsZero(), "Engine should have a deletion timestamp")

	// Reconcile processes the finalizer: cleans up NetworkPolicy and removes the finalizer.
	_, err = reconciler.Reconcile(ctx, engineReq)
	require.NoError(t, err)

	err = k8sClient.List(ctx, &npList,
		client.InNamespace(ns),
		engineNetworkPolicyLabels(engine.Namespace, engine.Name),
	)
	require.NoError(t, err)
	assert.Empty(t, npList.Items, "NetworkPolicy should be deleted after finalizer runs")
}

// engineNetworkPolicyLabels selects the NetworkPolicies labelled for an Engine.
func engineNetworkPolicyLabels(engineNamespace, engineName string) client.MatchingLabels {
	return client.MatchingLabels{
		engineNameLabel:                   engineName,
		networkPolicyEngineLabelNamespace: engineNamespace,
	}
}

type networkPolicyFixture struct {
	ctx        context.Context
	ns         string
	engine     *wafv1alpha1.Engine
	reconciler *EngineReconciler
	req        ctrl.Request
	log        logr.Logger
	direct     client.Client
}

func newNetworkPolicyFixture(t *testing.T) *networkPolicyFixture {
	t.Helper()
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	engine := utils.NewTestEngine(utils.EngineOptions{Name: "named-netpol-engine", Namespace: ns, GatewayName: "test-gw"})
	return &networkPolicyFixture{
		ctx:    ctx,
		ns:     ns,
		engine: engine,
		reconciler: &EngineReconciler{
			Client:            k8sClient,
			operatorNamespace: ns,
			xdsConfig:         ECDSConfig{ListenPort: 19090},
		},
		req:    ctrl.Request{NamespacedName: types.NamespacedName{Name: engine.Name, Namespace: engine.Namespace}},
		log:    testr.New(t),
		direct: k8sClient.(*indexedTestClient).Client,
	}
}

// waitCached waits until the reconciler's client sees the policy at resourceVersion
// (any version when empty), as apply reads through the cache.
func (f *networkPolicyFixture) waitCached(t *testing.T, name, resourceVersion string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var np networkingv1.NetworkPolicy
		err := f.reconciler.Get(f.ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &np)
		return err == nil && (resourceVersion == "" || np.ResourceVersion == resourceVersion)
	}, 5*time.Second, 10*time.Millisecond)
}

func (f *networkPolicyFixture) list(t *testing.T) []networkingv1.NetworkPolicy {
	t.Helper()
	var policies networkingv1.NetworkPolicyList
	require.NoError(t, f.direct.List(f.ctx, &policies, client.InNamespace(f.ns)))
	return policies.Items
}

func (f *networkPolicyFixture) labelledPolicy(name string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: f.ns,
		Labels: map[string]string{
			engineNameLabel:                   f.engine.Name,
			networkPolicyEngineLabelNamespace: f.engine.Namespace,
		},
	}}
}

func TestEngineReconciler_UpdatesNamedNetworkPolicy(t *testing.T) {
	f := newNetworkPolicyFixture(t)
	name := networkPolicyName(f.engine.Namespace, f.engine.Name)

	existing := f.labelledPolicy(name)
	existing.Labels["other-writer/label"] = "kept"
	existing.Annotations = map[string]string{"other-writer/annotation": "kept"}
	existing.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "ConfigMap", Name: "other-writer", UID: "other-writer-uid",
	}}
	createAll(t, f.ctx, existing)
	f.waitCached(t, name, "")

	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))

	policies := f.list(t)
	require.Len(t, policies, 1, "the named policy should be updated instead of duplicated")
	got := policies[0]
	assert.Equal(t, name, got.Name)
	require.Len(t, got.Spec.Ingress, 1)
	require.Len(t, got.Spec.Ingress[0].Ports, 1)
	assert.Equal(t, int32(19090), got.Spec.Ingress[0].Ports[0].Port.IntVal)
	// Another writer's metadata is kept, or the two would undo each other's
	// update for as long as both run.
	assert.Equal(t, "kept", got.Labels["other-writer/label"])
	assert.Equal(t, "kept", got.Annotations["other-writer/annotation"])
	require.Len(t, got.OwnerReferences, 1)
	assert.Equal(t, "other-writer", got.OwnerReferences[0].Name)
	assert.Equal(t, "coraza-kubernetes-operator", got.Labels["app.kubernetes.io/managed-by"])

	f.waitCached(t, name, got.ResourceVersion)
	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))
	policies = f.list(t)
	require.Len(t, policies, 1)
	assert.Equal(t, got.ResourceVersion, policies[0].ResourceVersion, "a policy that matches is not written again")
}

func TestEngineReconciler_NetworkPolicyLabelRemovalLeavesOnePolicy(t *testing.T) {
	f := newNetworkPolicyFixture(t)
	name := networkPolicyName(f.engine.Namespace, f.engine.Name)

	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))
	f.waitCached(t, name, "")

	var np networkingv1.NetworkPolicy
	require.NoError(t, f.direct.Get(f.ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &np))
	delete(np.Labels, engineNameLabel)
	delete(np.Labels, networkPolicyEngineLabelNamespace)
	require.NoError(t, f.direct.Update(f.ctx, &np))
	f.waitCached(t, name, np.ResourceVersion)

	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))

	policies := f.list(t)
	require.Len(t, policies, 1, "a policy that lost its labels must not be duplicated")
	assert.Equal(t, name, policies[0].Name)
	assert.Equal(t, f.engine.Name, policies[0].Labels[engineNameLabel])
	assert.Equal(t, f.engine.Namespace, policies[0].Labels[networkPolicyEngineLabelNamespace])
}

func TestEngineReconciler_CleanupDeletesUnlabelledNetworkPolicy(t *testing.T) {
	f := newNetworkPolicyFixture(t)
	name := networkPolicyName(f.engine.Namespace, f.engine.Name)
	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))
	f.waitCached(t, name, "")

	var np networkingv1.NetworkPolicy
	require.NoError(t, f.direct.Get(f.ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &np))
	np.Labels = nil
	require.NoError(t, f.direct.Update(f.ctx, &np))
	f.waitCached(t, name, np.ResourceVersion)

	require.NoError(t, f.reconciler.cleanupNetworkPolicy(f.ctx, f.log, f.req))
	assert.Empty(t, f.list(t), "the named policy should be deleted even without its labels")
}

// policyMissingClient misses every NetworkPolicy on Get, as a cache that has
// not seen the policy yet.
type policyMissingClient struct{ client.Client }

func (c policyMissingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
		return apierrors.NewNotFound(networkingv1.Resource("networkpolicies"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestEngineReconciler_NetworkPolicyMissingFromCacheIsUpdated(t *testing.T) {
	f := newNetworkPolicyFixture(t)
	name := networkPolicyName(f.engine.Namespace, f.engine.Name)
	stale := f.labelledPolicy(name)
	createAll(t, f.ctx, stale)

	f.reconciler.Client = policyMissingClient{f.direct}
	f.reconciler.APIReader = f.direct

	require.NoError(t, f.reconciler.applyNetworkPolicy(f.ctx, f.log, f.req, f.engine))

	policies := f.list(t)
	require.Len(t, policies, 1)
	require.Len(t, policies[0].Spec.Ingress, 1)
	require.Len(t, policies[0].Spec.Ingress[0].Ports, 1)
	assert.Equal(t, int32(19090), policies[0].Spec.Ingress[0].Ports[0].Port.IntVal)
	assert.Equal(t, "coraza-kubernetes-operator", policies[0].Labels["app.kubernetes.io/managed-by"])
}

// -----------------------------------------------------------------------------
// Target Status Tests
// -----------------------------------------------------------------------------

func TestEngineReconciler_TargetNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Engine targeting a non-existent Gateway")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "target-notfound-engine",
		Namespace:   ns,
		GatewayName: "gateway-does-not-exist",
	})
	createAll(t, ctx, engine)

	recorder := utils.NewFakeRecorder()
	reconciler := newTestEngineReconciler(ns)
	reconciler.Recorder = recorder
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer and requeues.
	result, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile detects the missing Gateway.
	result, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue when target is not found")

	t.Log("Verifying Engine has Accepted=False with reason TargetNotFound")
	var updated wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status)

	acceptedCond := requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetNotFound")
	assert.Contains(t, acceptedCond.Message, "gateway-does-not-exist")

	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
	require.NotNil(t, readyCond, "Engine should have Ready condition")
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)

	t.Log("Verifying no WAF attachment was created")
	requireNoEnvoyFilter(t, ctx, engine.Name, engine.Namespace)

	assert.True(t, recorder.HasEvent("Warning", "TargetNotFound"),
		"expected Warning/TargetNotFound event; got: %v", recorder.Events)
}

func TestEngineReconciler_TargetNotFound_Resolves(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Engine targeting a Gateway that does not yet exist")
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "target-resolves-engine",
		Namespace:   ns,
		GatewayName: "gw-resolves-later",
	})
	createAll(t, ctx, engine)

	reconciler := newTestEngineReconciler(ns)
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile adds the finalizer.
	result, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile hits TargetNotFound.
	result, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetNotFound",
		"Engine should have Accepted=False before Gateway exists")

	t.Log("Creating the missing Gateway")
	createTestGateway(t, ctx, k8sClient, "gw-resolves-later", ns)

	// Third reconcile: Gateway now exists, Engine should progress past target check.
	// It will hit the RuleSet check next (test-ruleset does not exist), resulting
	// in a Degraded condition with reason RuleSetNotFound. This proves the Engine
	// is no longer blocked by TargetNotFound.
	result, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status)

	acceptedCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Accepted")
	require.NotNil(t, acceptedCond, "Engine should have Accepted condition after target resolves")
	assert.Equal(t, metav1.ConditionTrue, acceptedCond.Status,
		"Accepted should be True after the target is found")

	requireCondition(t, updated.Status.Conditions, "Degraded", metav1.ConditionTrue, "RuleSetNotFound",
		"Engine should be degraded due to missing RuleSet, not blocked by TargetNotFound")
}

func TestEngineReconciler_TargetConflict(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Gateway for conflict test")
	createTestGateway(t, ctx, k8sClient, "conflict-gw", ns)

	t.Log("Creating RuleSet for conflict test")
	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "conflict-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)

	t.Log("Creating Engine A (the older engine that wins)")
	engineA := utils.NewTestEngine(utils.EngineOptions{
		Name:        "conflict-engine-a",
		Namespace:   ns,
		GatewayName: "conflict-gw",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineA)

	recorderA := utils.NewFakeRecorder()
	reconciler := newTestEngineReconciler(ns)
	reconciler.Recorder = recorderA
	reqA := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engineA.Name,
			Namespace: engineA.Namespace,
		},
	}

	// Reconcile Engine A: finalizer + provisioning.
	result, err := reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	result, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	t.Log("Verifying Engine A is Accepted and Ready")
	var updatedA wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqA.NamespacedName, &updatedA))
	require.NotNil(t, updatedA.Status)
	acceptedA := apimeta.FindStatusCondition(updatedA.Status.Conditions, "Accepted")
	require.NotNil(t, acceptedA, "Engine A should have Accepted condition")
	assert.Equal(t, metav1.ConditionTrue, acceptedA.Status)

	t.Log("Creating Engine B (the newer engine that loses)")
	engineB := utils.NewTestEngine(utils.EngineOptions{
		Name:        "conflict-engine-b",
		Namespace:   ns,
		GatewayName: "conflict-gw",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineB)

	recorderB := utils.NewFakeRecorder()
	reconcilerB := newTestEngineReconciler(ns)
	reconcilerB.Recorder = recorderB
	reqB := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engineB.Name,
			Namespace: engineB.Namespace,
		},
	}

	// Reconcile Engine B: finalizer + conflict detection.
	result, err = reconcilerB.Reconcile(ctx, reqB)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	result, err = reconcilerB.Reconcile(ctx, reqB)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "conflicted Engine should not requeue")

	t.Log("Verifying Engine B has Accepted=False with reason TargetConflict")
	var updatedB wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqB.NamespacedName, &updatedB))
	require.NotNil(t, updatedB.Status)

	acceptedB := requireCondition(t, updatedB.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetConflict")
	assert.Contains(t, acceptedB.Message, engineA.Name,
		"conflict message should mention the winning Engine's name")

	readyB := apimeta.FindStatusCondition(updatedB.Status.Conditions, "Ready")
	require.NotNil(t, readyB)
	assert.Equal(t, metav1.ConditionFalse, readyB.Status)

	assert.True(t, recorderB.HasEvent("Warning", "TargetConflict"),
		"expected Warning/TargetConflict event; got: %v", recorderB.Events)
}

func TestEngineReconciler_TargetConflict_NameTiebreak(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Gateway and RuleSet for name-tiebreak conflict test")
	createTestGateway(t, ctx, k8sClient, "tiebreak-gw", ns)

	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "tiebreak-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)

	// Create "zzz" first, then "aaa" immediately after. When timestamps are
	// equal (second-granularity in envtest), lexicographic name breaks the tie:
	// "aaa" < "zzz", so "aaa" wins even though it was created second.
	//
	// creationTimestamp is read-only in the Kubernetes API (mutating it via
	// Update is silently ignored by the server), so the two creates must land
	// in the same second for the tiebreak path to be exercised. A second
	// boundary can fall between them: the pair is then deleted and created
	// again. Neither Engine has been reconciled, so neither has a finalizer.
	var engineZ, engineA *wafv1alpha1.Engine
	var fetchedZ, fetchedA wafv1alpha1.Engine
	for attempt := 1; ; attempt++ {
		engineZ = utils.NewTestEngine(utils.EngineOptions{
			Name:        "tiebreak-zzz",
			Namespace:   ns,
			GatewayName: "tiebreak-gw",
			RuleSetName: ruleset.Name,
		})
		engineA = utils.NewTestEngine(utils.EngineOptions{
			Name:        "tiebreak-aaa",
			Namespace:   ns,
			GatewayName: "tiebreak-gw",
			RuleSetName: ruleset.Name,
		})
		createAll(t, ctx, engineZ, engineA)

		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: engineZ.Name, Namespace: ns}, &fetchedZ))
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: engineA.Name, Namespace: ns}, &fetchedA))
		if fetchedZ.CreationTimestamp.Equal(&fetchedA.CreationTimestamp) {
			break
		}
		require.Less(t, attempt, 5, "the two Engines never shared a creationTimestamp")
		for _, engine := range []*wafv1alpha1.Engine{engineZ, engineA} {
			require.NoError(t, k8sClient.Delete(ctx, engine))
			require.Eventually(t, func() bool {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(engine), &wafv1alpha1.Engine{})
				return apierrors.IsNotFound(err)
			}, 5*time.Second, 10*time.Millisecond)
		}
	}
	assert.Equal(t, fetchedZ.CreationTimestamp, fetchedA.CreationTimestamp,
		"Both engines should have the same creationTimestamp to exercise the name tiebreak")

	reconciler := newTestEngineReconciler(ns)

	// Reconcile "zzz" — should lose because "aaa" wins the tiebreak.
	reqZ := ctrl.Request{NamespacedName: types.NamespacedName{Name: engineZ.Name, Namespace: ns}}
	result, err := reconciler.Reconcile(ctx, reqZ)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	_, err = reconciler.Reconcile(ctx, reqZ)
	require.NoError(t, err)

	var updatedZ wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqZ.NamespacedName, &updatedZ))
	require.NotNil(t, updatedZ.Status)
	acceptedZ := requireCondition(t, updatedZ.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetConflict",
		"Engine zzz should lose the tiebreak to aaa")
	assert.Contains(t, acceptedZ.Message, "tiebreak-aaa",
		"conflict message should mention the winner (aaa)")

	// Reconcile "aaa" — should win.
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: engineA.Name, Namespace: ns}}
	result, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	_, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	var updatedA wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqA.NamespacedName, &updatedA))
	require.NotNil(t, updatedA.Status)
	acceptedA := apimeta.FindStatusCondition(updatedA.Status.Conditions, "Accepted")
	require.NotNil(t, acceptedA, "Engine aaa should have Accepted condition")
	assert.Equal(t, metav1.ConditionTrue, acceptedA.Status,
		"Engine aaa should win the tiebreak by lexicographic name")
}

func TestEngineReconciler_TargetConflict_Resolves(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Gateway for conflict resolution test")
	createTestGateway(t, ctx, k8sClient, "conflict-resolve-gw", ns)

	t.Log("Creating RuleSet for conflict resolution test")
	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "conflict-resolve-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)

	t.Log("Creating Engine A (the older winner)")
	engineA := utils.NewTestEngine(utils.EngineOptions{
		Name:        "resolve-engine-a",
		Namespace:   ns,
		GatewayName: "conflict-resolve-gw",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineA)

	reconciler := newTestEngineReconciler(ns)
	reqA := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engineA.Name,
			Namespace: engineA.Namespace,
		},
	}

	// Reconcile Engine A: finalizer + provision.
	result, err := reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	_, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	t.Log("Creating Engine B (the newer loser)")
	engineB := utils.NewTestEngine(utils.EngineOptions{
		Name:        "resolve-engine-b",
		Namespace:   ns,
		GatewayName: "conflict-resolve-gw",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineB)

	reconcilerB := newTestEngineReconciler(ns)
	reqB := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engineB.Name,
			Namespace: engineB.Namespace,
		},
	}

	// Reconcile Engine B: finalizer + conflict.
	result, err = reconcilerB.Reconcile(ctx, reqB)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	result, err = reconcilerB.Reconcile(ctx, reqB)
	require.NoError(t, err)

	var updatedB wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqB.NamespacedName, &updatedB))
	require.NotNil(t, updatedB.Status)
	requireCondition(t, updatedB.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetConflict")

	t.Log("Deleting Engine A to resolve the conflict")
	require.NoError(t, k8sClient.Delete(ctx, engineA))

	// The finalizer on Engine A will block deletion until reconciled.
	// Reconcile Engine A to run its finalizer cleanup.
	_, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	t.Log("Reconciling Engine B after Engine A is deleted")
	result, err = reconcilerB.Reconcile(ctx, reqB)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, reqB.NamespacedName, &updatedB))
	require.NotNil(t, updatedB.Status)

	requireCondition(t, updatedB.Status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted",
		"Engine B should be Accepted after competing Engine A is deleted")
}

func TestEngineReconciler_TargetConflict_ResolvesOnRetarget(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Gateways and RuleSet for retarget conflict test")
	createTestGateway(t, ctx, k8sClient, "retarget-gw-x", ns)
	createTestGateway(t, ctx, k8sClient, "retarget-gw-y", ns)

	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "retarget-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)

	t.Log("Creating Engine A targeting Gateway X (older, wins)")
	engineA := utils.NewTestEngine(utils.EngineOptions{
		Name:        "retarget-engine-a",
		Namespace:   ns,
		GatewayName: "retarget-gw-x",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineA)

	reconciler := newTestEngineReconciler(ns)
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: engineA.Name, Namespace: ns}}

	// Reconcile Engine A: finalizer + provisioning.
	result, err := reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	_, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	t.Log("Creating Engine B targeting Gateway X (newer, loses)")
	engineB := utils.NewTestEngine(utils.EngineOptions{
		Name:        "retarget-engine-b",
		Namespace:   ns,
		GatewayName: "retarget-gw-x",
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engineB)

	reqB := ctrl.Request{NamespacedName: types.NamespacedName{Name: engineB.Name, Namespace: ns}}

	// Reconcile Engine B: finalizer + conflict.
	result, err = reconciler.Reconcile(ctx, reqB)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)
	_, err = reconciler.Reconcile(ctx, reqB)
	require.NoError(t, err)

	var updatedB wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqB.NamespacedName, &updatedB))
	require.NotNil(t, updatedB.Status)
	requireCondition(t, updatedB.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetConflict",
		"precondition: Engine B should be rejected")

	t.Log("Retargeting Engine A from Gateway X to Gateway Y")
	var latestA wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, reqA.NamespacedName, &latestA))
	latestA.Spec.Target.Name = "retarget-gw-y"
	require.NoError(t, k8sClient.Update(ctx, &latestA))

	// Reconcile Engine A on the new target.
	_, err = reconciler.Reconcile(ctx, reqA)
	require.NoError(t, err)

	// In a real controller, the competingEngineHandler would enqueue Engine B
	// after Engine A's spec update (generation changed). Simulate that requeue.
	_, err = reconciler.Reconcile(ctx, reqB)
	require.NoError(t, err)

	t.Log("Verifying Engine B is now Accepted on Gateway X")
	require.NoError(t, k8sClient.Get(ctx, reqB.NamespacedName, &updatedB))
	require.NotNil(t, updatedB.Status)
	requireCondition(t, updatedB.Status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted",
		"Engine B should be Accepted after Engine A retargets away from Gateway X")
}

func TestEngineReconciler_ReadyToTargetNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating Gateway and RuleSet for ready-to-notfound test")
	gwName := "ready-notfound-gw"
	gw := createTestGateway(t, ctx, k8sClient, gwName, ns)

	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "ready-notfound-ruleset",
		Namespace: ns,
	})
	createAll(t, ctx, ruleset)
	acceptTestRuleSet(t, ctx, ruleset, testAcceptRuleText)

	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "ready-notfound-engine",
		Namespace:   ns,
		GatewayName: gwName,
		RuleSetName: ruleset.Name,
	})
	createAll(t, ctx, engine)

	reconciler := newTestEngineReconciler(ns)
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      engine.Name,
			Namespace: engine.Namespace,
		},
	}

	// First reconcile: finalizer.
	result, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	// Second reconcile: full provisioning → Ready.
	result, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status)
	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
	require.NotNil(t, readyCond)
	assert.Equal(t, metav1.ConditionTrue, readyCond.Status, "precondition: Engine should be Ready")
	acceptedCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Accepted")
	require.NotNil(t, acceptedCond)
	assert.Equal(t, metav1.ConditionTrue, acceptedCond.Status, "precondition: Engine should be Accepted")

	t.Log("Deleting the Gateway to trigger TargetNotFound")
	require.NoError(t, k8sClient.Delete(ctx, gw))

	// Reconcile after Gateway deletion.
	recorder := utils.NewFakeRecorder()
	reconciler.Recorder = recorder
	result, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter, "should not requeue when target is not found")

	t.Log("Verifying Engine transitions to Accepted=False, Ready=False")
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, &updated))
	require.NotNil(t, updated.Status)

	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, "TargetNotFound")

	readyCond = apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
	require.NotNil(t, readyCond, "Engine should have Ready condition")
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)

	degradedCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Degraded")
	assert.Nil(t, degradedCond, "Degraded should be cleared by applyStatusNotAccepted")

	progressingCond := apimeta.FindStatusCondition(updated.Status.Conditions, "Progressing")
	assert.Nil(t, progressingCond, "Progressing should be cleared by applyStatusNotAccepted")

	assert.True(t, recorder.HasEvent("Warning", "TargetNotFound"),
		"expected Warning/TargetNotFound event; got: %v", recorder.Events)

	t.Log("Verifying EnvoyFilter was deleted")
	requireNoEnvoyFilter(t, ctx, engine.Name, engine.Namespace)
}

// -----------------------------------------------------------------------------
// Engine reconciler — metrics integration tests
// -----------------------------------------------------------------------------

// TestEngineReconciler_MetricsRecordOnSuccess verifies that after a successful
// reconcile the RecordEngine path fires and coraza_engine_info is emitted.
// Because EngineReconciler uses a finalizer, two Reconcile calls are required:
// the first adds the finalizer, the second does the actual work.
func TestEngineReconciler_MetricsRecordOnSuccess(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	createTestGateway(t, ctx, k8sClient, "metrics-gw", ns)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "metrics-engine-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "non-existent-src"}},
	})
	createAll(t, ctx, ruleSet)

	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "metrics-engine",
		Namespace:   ns,
		GatewayName: "metrics-gw",
		RuleSetName: "metrics-engine-rs",
	})
	createAll(t, ctx, engine)

	m, reg := newTestMetrics(t)

	reconciler := newTestEngineReconciler(ns)
	reconciler.Metrics = m
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: engine.Name, Namespace: engine.Namespace}}

	// First reconcile adds the finalizer.
	result, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "first reconcile must requeue after finalizer add")

	// Second reconcile performs the actual work and fires the defer RecordEngine.
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	// The defer in Reconcile fires RecordEngine: info gauge must be 1.
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_engine_info"),
		"coraza_engine_info must be emitted after successful Engine reconcile")
	// All engineConditionTypes must be emitted (Ready, Progressing, Degraded, Accepted).
	assert.Equal(t, len(engineConditionTypes), testutil.CollectAndCount(reg, "coraza_engine_condition"),
		"coraza_engine_condition must emit one series per engineConditionType")
}

// TestEngineReconciler_MetricsForgetOnNotFound verifies that a not-found
// reconcile (simulating deletion) calls ForgetEngine and removes the info and
// condition series from the registry.
func TestEngineReconciler_MetricsForgetOnNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	m, reg := newTestMetrics(t)

	// Pre-populate the series to simulate a previously-recorded Engine.
	m.RecordEngine(minimalEngine(ns, "engine-gone", "gw"))
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_engine_info"),
		"pre-condition: info series must exist before reconcile")

	reconciler := newTestEngineReconciler(ns)
	reconciler.Metrics = m

	// Resource does not exist — should trigger the ForgetEngine path.
	_, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "engine-gone", Namespace: ns},
	})
	require.NoError(t, err)

	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_engine_info"),
		"coraza_engine_info must be gone after not-found reconcile")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_engine_condition"),
		"coraza_engine_condition must be gone after not-found reconcile")
}
