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

package framework

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
)

func TestBuildHTTPRouteForGateway(t *testing.T) {
	route := BuildHTTPRouteForGateway("tenant", "route", "openshift-ingress", "gateway", "echo")

	assert.Equal(t, "tenant", route.Namespace)
	require.Len(t, route.Spec.ParentRefs, 1)
	assert.Equal(t, "gateway", string(route.Spec.ParentRefs[0].Name))
	require.NotNil(t, route.Spec.ParentRefs[0].Namespace)
	assert.Equal(t, "openshift-ingress", string(*route.Spec.ParentRefs[0].Namespace))
	require.Len(t, route.Spec.Rules, 1)
	require.Len(t, route.Spec.Rules[0].BackendRefs, 1)
	assert.Equal(t, "echo", string(route.Spec.Rules[0].BackendRefs[0].Name))
}

func TestOwnsNamespace(t *testing.T) {
	s := &Scenario{namespaces: []string{"owned-a", "owned-b"}}

	for _, ns := range []string{"owned-a", "owned-b"} {
		assert.True(t, s.ownsNamespace(ns), "ownsNamespace(%q)", ns)
	}
	assert.False(t, s.ownsNamespace("openshift-ingress"))
}

func TestCreateEchoBackendRegistersCleanupBeforeServiceCreate(t *testing.T) {
	const (
		namespace = "test-ns"
		name      = "echo"
	)

	kubeClient := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name + "-pod",
			Labels:    map[string]string{"app": name},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	})
	s := &Scenario{T: t, F: &Framework{KubeClient: kubeClient}}

	cleanupsDuringServiceCreate := -1
	kubeClient.PrependReactor("create", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
		cleanupsDuringServiceCreate = len(s.cleanups)
		return false, nil, nil
	})

	s.createEchoBackend(namespace, name, "example.invalid/echo:latest", 3000)

	assert.Equal(t, 1, cleanupsDuringServiceCreate,
		"Deployment cleanup must be registered before the Service is created")
	assert.Len(t, s.cleanups, 2)

	s.Cleanup()

	_, err := kubeClient.AppsV1().Deployments(namespace).Get(t.Context(), name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "Deployment should be deleted, got %v", err)
	_, err = kubeClient.CoreV1().Services(namespace).Get(t.Context(), name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "Service should be deleted, got %v", err)
}

func TestCreateGatewayServiceAccountPlacement(t *testing.T) {
	newScenario := func(t *testing.T, ownedNamespaces ...string) (*Scenario, *fake.Clientset) {
		t.Helper()
		kubeClient := fake.NewSimpleClientset()
		return &Scenario{
			T: t,
			F: &Framework{
				KubeClient:       kubeClient,
				GatewayAPIClient: gatewayfake.NewSimpleClientset(),
			},
			namespaces: ownedNamespaces,
		}, kubeClient
	}

	t.Run("scenario-owned namespace pre-creates the ServiceAccount", func(t *testing.T) {
		s, kubeClient := newScenario(t, "test-ns")
		s.CreateGatewayWithClass("test-ns", "gw", "istio")

		_, err := kubeClient.CoreV1().ServiceAccounts("test-ns").Get(
			t.Context(), "gw-istio", metav1.GetOptions{},
		)
		require.NoError(t, err)
	})

	t.Run("shared namespace leaves the ServiceAccount to the Gateway controller", func(t *testing.T) {
		s, kubeClient := newScenario(t)
		s.CreateGatewayWithClass("openshift-ingress", "gw", "openshift-default")

		accounts, err := kubeClient.CoreV1().ServiceAccounts("openshift-ingress").List(
			t.Context(), metav1.ListOptions{},
		)
		require.NoError(t, err)
		assert.Empty(t, accounts.Items)
	})
}
