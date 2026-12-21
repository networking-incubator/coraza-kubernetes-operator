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
	"os"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

const (
	defaultOperatorNamespace = "coraza-system"
	openshiftGatewayClass    = "openshift-default"
	openshiftGatewayRevision = "openshift-gateway"
	openshiftIstioNamespace  = "openshift-ingress"
	istioSystemNamespace     = "istio-system"
)

// OperatorNamespace returns OPERATOR_NAMESPACE, or coraza-system when unset.
func OperatorNamespace() string {
	if ns := strings.TrimSpace(os.Getenv("OPERATOR_NAMESPACE")); ns != "" {
		return ns
	}
	return defaultOperatorNamespace
}

// IstioRootNamespace returns Istio's config root namespace (where unscoped
// EnvoyFilters apply mesh-wide): ISTIO_ROOT_NAMESPACE when set, else the
// cluster's Istio mesh ConfigMap, else openshift-ingress / coraza-system.
func (s *Scenario) IstioRootNamespace() string {
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticTimeout)
	defer cancel()
	return resolveIstioRootNamespace(ctx, s.F.KubeClient)
}

func resolveIstioRootNamespace(ctx context.Context, client kubernetes.Interface) string {
	if ns := strings.TrimSpace(os.Getenv("ISTIO_ROOT_NAMESPACE")); ns != "" {
		return ns
	}
	if ns, ok := istioRootNamespaceFromMeshConfig(ctx, client); ok {
		return ns
	}
	return envIstioRootNamespace()
}

func envIstioRootNamespace() string {
	if strings.TrimSpace(os.Getenv("GATEWAY_CLASS")) == openshiftGatewayClass ||
		strings.TrimSpace(os.Getenv("ISTIO_GATEWAY_REVISION")) == openshiftGatewayRevision {
		return openshiftIstioNamespace
	}
	return defaultOperatorNamespace
}

func istioRootNamespaceFromMeshConfig(ctx context.Context, client kubernetes.Interface) (string, bool) {
	names := []string{"istio"}
	if rev := strings.TrimSpace(os.Getenv("ISTIO_GATEWAY_REVISION")); rev != "" && rev != "default" {
		names = []string{"istio-" + rev, "istio"}
	}
	namespaces := []string{defaultOperatorNamespace, openshiftIstioNamespace, istioSystemNamespace}
	if envIstioRootNamespace() == openshiftIstioNamespace {
		namespaces = []string{openshiftIstioNamespace, istioSystemNamespace, defaultOperatorNamespace}
	}

	for _, name := range names {
		for _, ns := range namespaces {
			cm, err := client.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return "", false
			}
			var mesh struct {
				RootNamespace string `json:"rootNamespace"`
			}
			// istiod defaults unset rootNamespace to the ConfigMap's own namespace.
			if yaml.Unmarshal([]byte(cm.Data["mesh"]), &mesh) == nil {
				if root := strings.TrimSpace(mesh.RootNamespace); root != "" {
					return root, true
				}
			}
			return cm.Namespace, true
		}
	}
	return "", false
}
