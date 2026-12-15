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

// Package framework provides integration test utilities for the Coraza
// Kubernetes Operator.
//
// It handles cluster connection (kind or generic kubeconfig), resource
// lifecycle, status assertions, and HTTP traffic verification through
// Gateway port-forwarding.
//
// Usage:
//
//	fw, err := framework.New()
//	// ... in a test function:
//	s := fw.NewScenario(t)
//	s.CreateNamespace("my-test")
//	s.CreateRuleSource("my-test", "rules", rulesData)
//	s.CreateRuleSet("my-test", "ruleset", sourceNames, dataNames)
//	s.CreateEngine("my-test", "engine", framework.EngineOpts{...})
//	s.ExpectEngineReady("my-test", "engine")
//	gw := s.ProxyToGateway("my-test", "gateway-name")
//	gw.ExpectBlocked("/?attack=payload")
package framework

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	gwapiclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

// -----------------------------------------------------------------------------
// Vars
// -----------------------------------------------------------------------------

var (
	// portCounter allocates unique local ports for port forwarding.
	// Starts at 29000 to avoid conflicts with hard-coded ports in legacy tests.
	portCounter uint32 = 29000
)

// -----------------------------------------------------------------------------
// Framework
// -----------------------------------------------------------------------------

// Framework provides cluster access and test utilities for integration tests.
type Framework struct {
	// RestConfig is the Kubernetes REST client configuration.
	RestConfig *rest.Config

	// KubeClient is the typed Kubernetes client.
	KubeClient kubernetes.Interface

	// GatewayAPI client is the typed client for GatewayAPI
	GatewayAPIClient gwapiclient.Interface

	// DynamicClient is the dynamic Kubernetes client for unstructured resources.
	DynamicClient dynamic.Interface

	// EngineClient is used for Engine creation and deletion. E2E tests configure
	// it to impersonate the operator service account.
	EngineClient dynamic.Interface

	engineServiceAccount *rbacv1.Subject

	// ClusterName is the cluster identifier (kind cluster name or "external").
	ClusterName string

	// IstioGatewayRevision is the value for metadata.labels["istio.io/rev"] on
	// Gateways built by BuildGateway. Empty means omit the label (default-revision
	// Istio). Set via ISTIO_GATEWAY_REVISION (e.g. "coraza" for kind, "openshift-gateway" for OCP).
	IstioGatewayRevision string
}

// New creates a Framework by detecting the cluster environment.
//
// Detection order:
//  1. KIND_CLUSTER_NAME env var: connects to a kind cluster via `kind get kubeconfig`
//  2. KUBECONFIG env var or ~/.kube/config: connects using standard kubeconfig
func New() (*Framework, error) {
	clusterName := os.Getenv("KIND_CLUSTER_NAME")

	var config *rest.Config
	var err error

	if clusterName != "" {
		cmd := exec.Command("kind", "get", "kubeconfig", "--name", clusterName)
		output, cmdErr := cmd.Output()
		if cmdErr != nil {
			return nil, fmt.Errorf("failed to get kind kubeconfig for cluster %q: %w", clusterName, cmdErr)
		}
		config, err = clientcmd.RESTConfigFromKubeConfig(output)
		if err != nil {
			return nil, fmt.Errorf("failed to parse kind kubeconfig: %w", err)
		}
	} else {
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		config, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules, &clientcmd.ConfigOverrides{},
		).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to load kubeconfig: %w", err)
		}
		clusterName = "external"
	}

	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	gatewayAPIClient, err := gwapiclient.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create GatewayAPI client: %w", err)
	}

	fw := &Framework{
		RestConfig:           config,
		KubeClient:           kubeClient,
		DynamicClient:        dynamicClient,
		EngineClient:         dynamicClient,
		GatewayAPIClient:     gatewayAPIClient,
		ClusterName:          clusterName,
		IstioGatewayRevision: strings.TrimSpace(os.Getenv("ISTIO_GATEWAY_REVISION")),
	}

	// Set up operator metrics RBAC for integration tests
	if err := fw.setupMetricsRBAC(); err != nil {
		return nil, fmt.Errorf("failed to setup metrics RBAC: %w", err)
	}

	return fw, nil
}

// OperatorDeployment finds the operator manager Deployment by its chart label.
func (f *Framework) OperatorDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	deployments, err := f.KubeClient.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: "control-plane=coraza-controller-manager",
	})
	if err != nil {
		return nil, fmt.Errorf("list operator manager Deployments: %w", err)
	}
	if len(deployments.Items) != 1 {
		return nil, fmt.Errorf("expected one operator manager Deployment, found %d", len(deployments.Items))
	}
	return &deployments.Items[0], nil
}

// UseOperatorForEngineWrites configures the Engine client for the e2e suite.
// The test runner needs permission to impersonate the operator service account.
func (f *Framework) UseOperatorForEngineWrites(ctx context.Context) error {
	deployment, err := f.OperatorDeployment(ctx)
	if err != nil {
		return err
	}
	serviceAccount := deployment.Spec.Template.Spec.ServiceAccountName
	if serviceAccount == "" {
		return fmt.Errorf("operator Deployment %s/%s has no serviceAccountName", deployment.Namespace, deployment.Name)
	}

	config := rest.CopyConfig(f.RestConfig)
	config.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", deployment.Namespace, serviceAccount),
	}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create impersonated Engine client: %w", err)
	}
	f.EngineClient = client
	f.engineServiceAccount = &rbacv1.Subject{
		Kind:      rbacv1.ServiceAccountKind,
		Namespace: deployment.Namespace,
		Name:      serviceAccount,
	}
	return nil
}

// setupMetricsRBAC creates RBAC to allow the operator service account to access
// its own /metrics endpoint for integration testing. The operator already has
// tokenreviews/subjectaccessreviews permissions from the production manifests
// (needed to validate incoming tokens), so we only need to grant access to the
// /metrics non-resource URL.
func (f *Framework) setupMetricsRBAC() error {
	const (
		operatorNamespace    = "coraza-system"
		operatorSA           = "coraza-kubernetes-operator"
		metricsReaderRole    = "coraza-metrics-reader-test"
		metricsReaderBinding = "coraza-metrics-reader-test"
	)

	// ClusterRole for accessing /metrics endpoint
	metricsRole := `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: ` + metricsReaderRole + `
rules:
  - nonResourceURLs: ["/metrics"]
    verbs: ["get"]`

	metricsBinding := `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ` + metricsReaderBinding + `
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: ` + metricsReaderRole + `
subjects:
  - kind: ServiceAccount
    name: ` + operatorSA + `
    namespace: ` + operatorNamespace

	allResources := metricsRole + "\n---\n" + metricsBinding

	// Use framework's Kubectl helper to ensure correct cluster context.
	// Empty namespace because these are cluster-scoped resources.
	cmd := f.Kubectl("", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(allResources)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl apply failed: %w\noutput: %s", err, string(output))
	}

	return nil
}

// CleanupMetricsRBAC removes the metrics RBAC resources created during framework initialization.
func (f *Framework) CleanupMetricsRBAC() {
	// Use framework's Kubectl helper to ensure cleanup targets the same cluster
	// context as the tests. Empty namespace because these are cluster-scoped.
	_ = f.Kubectl("", "delete", "clusterrolebinding", "coraza-metrics-reader-test").Run()
	_ = f.Kubectl("", "delete", "clusterrole", "coraza-metrics-reader-test").Run()
}
