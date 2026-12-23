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
	"context"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

const (
	defaultOperatorNamespace = "coraza-system"
	istioSystemNamespace     = "istio-system"

	defaultIstioRevision     = "default"
	defaultIstioConfigMap    = "istio"
	openshiftGatewayClass    = "openshift-default"
	openshiftGatewayRevision = "openshift-gateway"
	istiodAppLabel           = "app"
	istiodAppName            = "istiod"
	istioRevisionLabel       = "istio.io/rev"
	istioMeshConfigDataKey   = "mesh"
)

// OperatorNamespace returns OPERATOR_NAMESPACE, or coraza-system when unset.
func OperatorNamespace() string {
	if ns := strings.TrimSpace(os.Getenv("OPERATOR_NAMESPACE")); ns != "" {
		return ns
	}
	return defaultOperatorNamespace
}

// IstioRootNamespace returns Istio's config root namespace (where unscoped
// EnvoyFilters apply mesh-wide). ISTIO_ROOT_NAMESPACE wins when set. Otherwise
// the mesh ConfigMap belonging to the active istiod revision is located and
// parsed; resolution fails rather than guessing when that is not unambiguous.
func (s *Scenario) IstioRootNamespace() string {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticTimeout)
	defer cancel()

	ns, err := resolveIstioRootNamespace(ctx, s.F.KubeClient)
	if err != nil {
		s.T.Fatalf("resolve Istio root namespace: %v", err)
		return ""
	}
	return ns
}

func resolveIstioRootNamespace(ctx context.Context, client kubernetes.Interface) (string, error) {
	if ns := strings.TrimSpace(os.Getenv("ISTIO_ROOT_NAMESPACE")); ns != "" {
		return ns, nil
	}

	revision := effectiveIstioRevision()
	if ns, ok := istioRootNamespaceFromMeshConfig(ctx, client, revision); ok {
		return ns, nil
	}
	return "", fmt.Errorf(
		"no valid, unambiguous mesh ConfigMap %q for Istio revision %q; set ISTIO_ROOT_NAMESPACE",
		meshConfigMapName(revision), revisionDisplayName(revision),
	)
}

func effectiveIstioRevision() string {
	if rev := strings.TrimSpace(os.Getenv("ISTIO_GATEWAY_REVISION")); rev != "" {
		return rev
	}
	// GatewayClass/openshift-default is reconciled by istiod-openshift-gateway.
	if strings.TrimSpace(os.Getenv("GATEWAY_CLASS")) == openshiftGatewayClass {
		return openshiftGatewayRevision
	}
	return ""
}

// istioRootNamespaceFromMeshConfig discovers the control plane for the
// requested revision and reads its mesh ConfigMap. It returns false for any
// missing, ambiguous, inaccessible, or invalid configuration; callers must not
// substitute a namespace guess.
func istioRootNamespaceFromMeshConfig(ctx context.Context, client kubernetes.Interface, revision string) (string, bool) {
	configMapName := meshConfigMapName(revision)

	namespaces, podErr := istiodNamespaces(ctx, client, revision)
	if podErr == nil && len(namespaces) > 1 {
		// Multiple control planes for one revision make the target ambiguous even
		// if only one of them happens to have a ConfigMap.
		return "", false
	}
	if podErr == nil && len(namespaces) == 1 {
		// A running revisioned istiod reads exactly this ConfigMap from its own
		// namespace (POD_NAMESPACE). Never substitute another namespace's copy.
		cm, err := client.CoreV1().ConfigMaps(namespaces[0]).Get(ctx, configMapName, metav1.GetOptions{})
		if err != nil {
			return "", false
		}
		return rootNamespaceFromMeshConfigMap(cm)
	}

	// If pods cannot be listed (or none match), a single cluster-wide
	// ConfigMap with the exact revision-specific name is still unambiguous.
	configMaps, err := findMeshConfigMaps(ctx, client, configMapName)
	if err != nil || len(configMaps) != 1 {
		return "", false
	}
	return rootNamespaceFromMeshConfigMap(&configMaps[0])
}

func meshConfigMapName(revision string) string {
	if revision == "" || revision == defaultIstioRevision {
		return defaultIstioConfigMap
	}
	return defaultIstioConfigMap + "-" + revision
}

func revisionDisplayName(revision string) string {
	if revision == "" {
		return defaultIstioRevision
	}
	return revision
}

func istiodNamespaces(ctx context.Context, client kubernetes.Interface, revision string) ([]string, error) {
	selector := labels.Set{istiodAppLabel: istiodAppName}
	namedRevision := revision != "" && revision != defaultIstioRevision
	if namedRevision {
		selector[istioRevisionLabel] = revision
	}

	pods, err := client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(selector).String(),
	})
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil || !isPodReady(&pods.Items[i]) {
			continue
		}
		podRevision := pods.Items[i].Labels[istioRevisionLabel]
		if namedRevision {
			if podRevision != revision {
				continue
			}
		} else if podRevision != "" && podRevision != defaultIstioRevision {
			continue
		}
		seen[pods.Items[i].Namespace] = struct{}{}
	}

	namespaces := make([]string, 0, len(seen))
	for namespace := range seen {
		namespaces = append(namespaces, namespace)
	}
	return namespaces, nil
}

func findMeshConfigMaps(ctx context.Context, client kubernetes.Interface, name string) ([]corev1.ConfigMap, error) {
	configMaps, err := client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(metav1.ObjectNameField, name).String(),
	})
	if err != nil {
		return nil, err
	}

	matches := make([]corev1.ConfigMap, 0, 1)
	for i := range configMaps.Items {
		if configMaps.Items[i].Name == name {
			matches = append(matches, configMaps.Items[i])
		}
	}
	return matches, nil
}

func rootNamespaceFromMeshConfigMap(cm *corev1.ConfigMap) (string, bool) {
	var mesh struct {
		RootNamespace string `json:"rootNamespace"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data[istioMeshConfigDataKey]), &mesh); err != nil {
		return "", false
	}
	if root := strings.TrimSpace(mesh.RootNamespace); root != "" {
		return root, true
	}

	// istiod starts from mesh.DefaultMeshConfig(), where RootNamespace is
	// constants.IstioSystemNamespace, then overlays the ConfigMap. An omitted
	// rootNamespace therefore means "istio-system", not cm.Namespace.
	return istioSystemNamespace, true
}
