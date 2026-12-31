//go:build e2e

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

package e2e

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

// -----------------------------------------------------------------------------
// OLMv1 types
// -----------------------------------------------------------------------------

var (
	clusterCatalogGVR = schema.GroupVersionResource{
		Group:    "olm.operatorframework.io",
		Version:  "v1",
		Resource: "clustercatalogs",
	}
	clusterExtensionGVR = schema.GroupVersionResource{
		Group:    "olm.operatorframework.io",
		Version:  "v1",
		Resource: "clusterextensions",
	}
	crdGVR = schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}
)

const (
	// olmv1PackageName is the package the catalog advertises.
	olmv1PackageName = "coraza-kubernetes-operator"

	// olmv1ResourceName names both the ClusterCatalog and the ClusterExtension.
	// Both are cluster-scoped, so this test must not run in parallel with
	// another that installs the operator.
	olmv1ResourceName = "coraza-kubernetes-operator-e2e"

	// catalogServingTimeout covers catalogd pulling and unpacking the catalog
	// image. It pulls the image itself rather than through the kubelet, so a
	// preloaded node image does not shorten this.
	catalogServingTimeout = 5 * time.Minute

	// extensionInstallTimeout covers resolution, the bundle image pull, and
	// applying the bundle's contents.
	extensionInstallTimeout = 5 * time.Minute
)

// TestE2E_OLMv1Install verifies the OLMv1 install path end to end: a
// ClusterCatalog serving the operator's FBC, a ClusterExtension resolving the
// package from it, and the resulting operator actually reconciling.
//
// This is the install path documented as recommended in
// docs/content/explanation/olm-install-paths.md. It exists because nothing
// else in the suite exercises it: the other e2e tests run against the
// Helm-installed operator, which shares no machinery with OLM.
//
// The cluster must have been created with SKIP_OPERATOR_INSTALL=true. A
// Helm-installed operator would reconcile the same CRDs as the one installed
// here and the two would fight over every resource.
func TestE2E_OLMv1Install(t *testing.T) {
	catalogImage := os.Getenv("OLMV1_CATALOG_IMAGE")
	if catalogImage == "" {
		t.Skip("OLMV1_CATALOG_IMAGE is not set; run `make test.e2e.olmv1`")
	}

	s := fw.NewScenario(t)
	requireOLMv1(t, s)

	// Fixed, and created by `hack/olmv1_cluster.py install` rather than here:
	// the service CA shim it sets up has to exist before the operator pod is
	// scheduled, so the namespace cannot be generated per run.
	installNS := os.Getenv("OLMV1_INSTALL_NAMESPACE")
	if installNS == "" {
		installNS = "coraza-system"
	}

	// -------------------------------------------------------------------------
	// Step 1: Serve the catalog
	// -------------------------------------------------------------------------

	s.Step("create ClusterCatalog")
	createClusterCatalog(t, s, catalogImage)

	s.Step("wait for catalog to serve")
	expectClusterCondition(t, s, clusterCatalogGVR, olmv1ResourceName, "Serving", "True", catalogServingTimeout)

	// -------------------------------------------------------------------------
	// Step 2: Install the operator from it
	// -------------------------------------------------------------------------

	s.Step("create ClusterExtension")
	createClusterExtension(t, s, installNS)

	s.Step("wait for extension to install")
	expectClusterCondition(t, s, clusterExtensionGVR, olmv1ResourceName, "Installed", "True", extensionInstallTimeout)

	// -------------------------------------------------------------------------
	// Step 3: The bundle's contents landed
	// -------------------------------------------------------------------------

	s.Step("verify the operator's CRDs were installed")
	for _, crd := range []string{
		"engines.waf.k8s.coraza.io",
		"rulesets.waf.k8s.coraza.io",
		"rulesources.waf.k8s.coraza.io",
		"ruledata.waf.k8s.coraza.io",
	} {
		_, err := s.F.DynamicClient.Resource(crdGVR).Get(t.Context(), crd, metav1.GetOptions{})
		require.NoErrorf(t, err, "CRD %s should exist after the ClusterExtension installed", crd)
	}

	// The bundle is rendered with openshift.enabled=true, so its Deployment
	// mounts a CA bundle that the OpenShift service-ca-operator would inject
	// into this ConfigMap. KIND has no such operator, and the ConfigMap only
	// exists once the ClusterExtension has applied the bundle, so the key is
	// filled in here from the certificate the shim issued. Without it the pod
	// stays in ContainerCreating on a failed mount.
	s.Step("inject the service CA bundle")
	injectServiceCABundle(t, s, installNS)

	s.Step("verify the operator deployment is available")
	expectDeploymentAvailable(t, s, installNS, "coraza-kubernetes-operator")

	// -------------------------------------------------------------------------
	// Step 4: The installed operator actually reconciles
	//
	// An Available deployment only proves the pod started. Driving a RuleSet to
	// Ready proves the OLM-installed manager is watching and reconciling, which
	// is the part an install-path regression would break. No Gateway is needed:
	// RuleSet validation is independent of any Engine.
	// -------------------------------------------------------------------------

	s.Step("verify the installed operator reconciles")
	workloadNS := s.GenerateNamespace("olmv1-workload")

	s.CreateRuleSource(workloadNS, "base-rules", `SecRuleEngine On`)
	s.CreateRuleSource(workloadNS, "block-rules", framework.SimpleBlockRule(1234, "blocked"))
	s.CreateRuleSet(workloadNS, "ruleset", []string{"base-rules", "block-rules"}, nil)

	s.ExpectRuleSetReady(workloadNS, "ruleset")
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// requireOLMv1 fails when the cluster has no OLMv1 control plane.
//
// It fails rather than skips because the only caller has already established
// that OLMv1 was asked for: OLMV1_CATALOG_IMAGE is set, which make
// test.e2e.olmv1 does only after publishing a catalog. Skipping here would let
// that target report success on a cluster where the install path was never
// exercised. Ordinary `make test.e2e` runs never reach this point, because the
// missing-image check skips the test first.
func requireOLMv1(t *testing.T, s *framework.Scenario) {
	t.Helper()
	_, err := s.F.DynamicClient.Resource(crdGVR).Get(
		t.Context(), "clusterextensions.olm.operatorframework.io", metav1.GetOptions{},
	)
	if apierrors.IsNotFound(err) {
		t.Fatal("OLMV1_CATALOG_IMAGE is set but the cluster has no OLMv1: " +
			"the ClusterExtension CRD is absent. Create the cluster with `make cluster.kind.olmv1`.")
	}
	require.NoError(t, err, "checking for the ClusterExtension CRD")
}

// deleteClusterScoped removes a cluster-scoped OLMv1 object and waits for it
// to go away.
//
// It deliberately does not use t.Context(): this runs from cleanup, by which
// point that context is cancelled, and a cancelled context turns the delete
// into a silent no-op that leaves the object behind to collide with the next
// run. It is also called before create, so a run aborted part-way (Ctrl-C,
// panic) does not wedge every subsequent run.
func deleteClusterScoped(t *testing.T, s *framework.Scenario, gvr schema.GroupVersionResource) {
	t.Helper()
	const name = olmv1ResourceName
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	client := s.F.DynamicClient.Resource(gvr)
	if err := client.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		t.Logf("deleting %s %s: %v", gvr.Resource, name, err)
		return
	}

	// Deletion is not instant: operator-controller unwinds the bundle's
	// objects first, and recreating the resource while that runs fails.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err := client.Get(ctx, name, metav1.GetOptions{})
		assert.Truef(collect, apierrors.IsNotFound(err), "%s %s still present", gvr.Resource, name)
	}, 5*time.Minute, framework.DefaultInterval)
}

func createClusterCatalog(t *testing.T, s *framework.Scenario, image string) {
	t.Helper()
	catalog := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "olm.operatorframework.io/v1",
		"kind":       "ClusterCatalog",
		"metadata":   map[string]any{"name": olmv1ResourceName},
		"spec": map[string]any{
			"priority": int64(100),
			"source": map[string]any{
				"type":  "Image",
				"image": map[string]any{"ref": image},
			},
		},
	}}

	deleteClusterScoped(t, s, clusterCatalogGVR)

	_, err := s.F.DynamicClient.Resource(clusterCatalogGVR).Create(t.Context(), catalog, metav1.CreateOptions{})
	require.NoError(t, err, "creating ClusterCatalog")

	s.OnCleanup(func() {
		deleteClusterScoped(t, s, clusterCatalogGVR)
	})
}

func createClusterExtension(t *testing.T, s *framework.Scenario, namespace string) {
	t.Helper()
	extension := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "olm.operatorframework.io/v1",
		"kind":       "ClusterExtension",
		"metadata":   map[string]any{"name": olmv1ResourceName},
		"spec": map[string]any{
			"namespace": namespace,
			"source": map[string]any{
				"sourceType": "Catalog",
				"catalog": map[string]any{
					"packageName": olmv1PackageName,
					// Pin resolution to this test's catalog so an unrelated
					// ClusterCatalog carrying the same package cannot satisfy it.
					"selector": map[string]any{
						"matchLabels": map[string]any{
							"olm.operatorframework.io/metadata.name": olmv1ResourceName,
						},
					},
				},
			},
		},
	}}

	deleteClusterScoped(t, s, clusterExtensionGVR)

	_, err := s.F.DynamicClient.Resource(clusterExtensionGVR).Create(t.Context(), extension, metav1.CreateOptions{})
	require.NoError(t, err, "creating ClusterExtension")

	// Deleting the ClusterExtension removes everything the bundle installed,
	// CRDs included.
	s.OnCleanup(func() {
		deleteClusterScoped(t, s, clusterExtensionGVR)
	})
}

// injectServiceCABundle copies the shim certificate's CA into the ConfigMap
// the bundle's Deployment mounts, which is what the OpenShift
// service-ca-operator does on a real OpenShift cluster.
func injectServiceCABundle(t *testing.T, s *framework.Scenario, namespace string) {
	t.Helper()

	const (
		certSecret     = "coraza-kubernetes-operator-service-ca-cert"
		caConfigMap    = "coraza-kubernetes-operator-service-ca"
		caBundleKey    = "service-ca.crt"
		secretCAKeyRef = "ca.crt"
	)

	secret, err := s.F.KubeClient.CoreV1().Secrets(namespace).Get(t.Context(), certSecret, metav1.GetOptions{})
	require.NoErrorf(t, err, "the service CA shim secret %s/%s should exist; run `make cluster.kind.olmv1`", namespace, certSecret)

	ca, ok := secret.Data[secretCAKeyRef]
	require.Truef(t, ok, "secret %s/%s has no %s", namespace, certSecret, secretCAKeyRef)

	// The ClusterExtension creates the ConfigMap, so it may lag the Installed
	// condition by a moment.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		cm, err := s.F.KubeClient.CoreV1().ConfigMaps(namespace).Get(t.Context(), caConfigMap, metav1.GetOptions{})
		if !assert.NoError(collect, err, "get configmap %s/%s", namespace, caConfigMap) {
			return
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[caBundleKey] = string(ca)
		_, err = s.F.KubeClient.CoreV1().ConfigMaps(namespace).Update(t.Context(), cm, metav1.UpdateOptions{})
		assert.NoError(collect, err, "update configmap %s/%s", namespace, caConfigMap)
	}, 2*time.Minute, framework.DefaultInterval)
}

// expectClusterCondition polls a cluster-scoped resource for a condition.
//
// Scenario.ExpectCondition is namespaced and uses DefaultTimeout, which is far
// too short for an image pull and unpack.
func expectClusterCondition(
	t *testing.T,
	s *framework.Scenario,
	gvr schema.GroupVersionResource,
	name, condType, status string,
	timeout time.Duration,
) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		obj, err := s.F.DynamicClient.Resource(gvr).Get(t.Context(), name, metav1.GetOptions{})
		if !assert.NoError(collect, err, "get %s %s", gvr.Resource, name) {
			return
		}

		conditions, _, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
		if !assert.NoError(collect, err, "reading %s/%s conditions", gvr.Resource, name) {
			return
		}

		for _, raw := range conditions {
			cond, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if cond["type"] == condType {
				assert.Equalf(collect, status, cond["status"],
					"%s %s: condition %s, reason=%v message=%v",
					gvr.Resource, name, condType, cond["reason"], cond["message"])
				return
			}
		}
		assert.Failf(collect, "condition missing",
			"%s %s has no %s condition; got %v", gvr.Resource, name, condType, conditions)
	}, timeout, framework.DefaultInterval)
}

func expectDeploymentAvailable(t *testing.T, s *framework.Scenario, namespace, name string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		deployment, err := s.F.KubeClient.AppsV1().Deployments(namespace).Get(
			t.Context(), name, metav1.GetOptions{},
		)
		if !assert.NoError(collect, err, "get deployment %s/%s", namespace, name) {
			return
		}
		assert.Positivef(collect, deployment.Status.AvailableReplicas,
			"deployment %s/%s has no available replicas", namespace, name)
	}, extensionInstallTimeout, framework.DefaultInterval)
}
