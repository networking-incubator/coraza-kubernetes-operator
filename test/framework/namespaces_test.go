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
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestOperatorNamespace(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{name: "defaults to coraza-system", env: "", want: "coraza-system"},
		{name: "explicit OLM namespace", env: "openshift-waf", want: "openshift-waf"},
		{name: "whitespace only falls back to default", env: "  ", want: "coraza-system"},
		{name: "surrounding whitespace is trimmed", env: "  openshift-waf  ", want: "openshift-waf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPERATOR_NAMESPACE", tt.env)
			if got := OperatorNamespace(); got != tt.want {
				t.Errorf("OperatorNamespace() = %q, want %q", got, tt.want)
			}
		})
	}
}

func meshConfigMap(namespace, name, rootNamespace string) *corev1.ConfigMap {
	mesh := "enableAutoMtls: true\n"
	if rootNamespace != "" {
		mesh += "rootNamespace: " + rootNamespace + "\n"
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       map[string]string{"mesh": mesh},
	}
}

func TestResolveIstioRootNamespace(t *testing.T) {
	tests := []struct {
		name         string
		root         string
		gatewayClass string
		revision     string
		objects      []runtime.Object
		forbidReads  bool
		want         string
	}{
		{
			name:         "explicit override skips cluster lookup",
			root:         "  custom-root  ",
			gatewayClass: "openshift-default",
			revision:     "openshift-gateway",
			forbidReads:  true,
			want:         "custom-root",
		},
		{
			name:         "whitespace override falls back to OpenShift detection",
			root:         "  ",
			gatewayClass: " openshift-default\t",
			want:         "openshift-ingress",
		},
		{
			name:         "OpenShift mesh ConfigMap rootNamespace wins",
			gatewayClass: "openshift-default",
			revision:     "openshift-gateway",
			objects:      []runtime.Object{meshConfigMap("openshift-ingress", "istio-openshift-gateway", "istio-system")},
			want:         "istio-system",
		},
		{
			name:         "OpenShift mesh ConfigMap without rootNamespace defaults to its namespace",
			gatewayClass: "openshift-default",
			revision:     "openshift-gateway",
			objects:      []runtime.Object{meshConfigMap("openshift-ingress", "istio-openshift-gateway", "")},
			want:         "openshift-ingress",
		},
		{
			name:     "kind mesh ConfigMap defaults to its namespace",
			revision: "coraza",
			objects:  []runtime.Object{meshConfigMap("coraza-system", "istio-coraza", "")},
			want:     "coraza-system",
		},
		{
			name:         "default revision reads istio ConfigMap in istio-system",
			gatewayClass: "istio",
			objects:      []runtime.Object{meshConfigMap("istio-system", "istio", "")},
			want:         "istio-system",
		},
		{
			name: "no mesh ConfigMap falls back to kind default",
			want: "coraza-system",
		},
		{
			name:     "OpenShift revision alone selects openshift-ingress fallback",
			revision: "openshift-gateway",
			want:     "openshift-ingress",
		},
		{
			name:        "RBAC forbidden lookup falls back to environment detection",
			revision:    "coraza",
			forbidReads: true,
			want:        "coraza-system",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ISTIO_ROOT_NAMESPACE", tt.root)
			t.Setenv("GATEWAY_CLASS", tt.gatewayClass)
			t.Setenv("ISTIO_GATEWAY_REVISION", tt.revision)
			client := fake.NewSimpleClientset(tt.objects...)
			if tt.forbidReads {
				client.PrependReactor("get", "configmaps", func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "configmaps"}, "istio", errors.New("rbac"),
					)
				})
			}
			if got := resolveIstioRootNamespace(t.Context(), client); got != tt.want {
				t.Errorf("resolveIstioRootNamespace() = %q, want %q", got, tt.want)
			}
		})
	}
}
