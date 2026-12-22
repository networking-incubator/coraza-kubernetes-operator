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
	"strings"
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
	return rawMeshConfigMap(namespace, name, mesh)
}

func rawMeshConfigMap(namespace, name, mesh string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       map[string]string{"mesh": mesh},
	}
}

func istiodPod(namespace, revision string, suffix ...string) *corev1.Pod {
	labels := map[string]string{"app": "istiod"}
	name := "istiod-" + namespace
	if revision != "" {
		labels["istio.io/rev"] = revision
		name += "-" + revision
	}
	if len(suffix) > 0 {
		name += "-" + suffix[0]
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels:    labels,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func terminatingPod(pod *corev1.Pod) *corev1.Pod {
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	return pod
}

func failedPod(pod *corev1.Pod) *corev1.Pod {
	pod.Status = corev1.PodStatus{Phase: corev1.PodFailed}
	return pod
}

func TestResolveIstioRootNamespace(t *testing.T) {
	tests := []struct {
		name                string
		root                string
		gatewayClass        string
		revision            string
		objects             []runtime.Object
		forbidAPI           bool
		forbidPodList       bool
		forbidConfigMapList bool
		want                string
		wantErr             bool
	}{
		{
			name:     "explicit override skips cluster lookup",
			root:     "  custom-root  ",
			revision: "openshift-gateway",
			objects: []runtime.Object{
				meshConfigMap("openshift-ingress", "istio-openshift-gateway", "ignored"),
				istiodPod("openshift-ingress", "openshift-gateway"),
			},
			forbidAPI: true,
			want:      "custom-root",
		},
		{
			name:    "whitespace override does not bypass discovery",
			root:    "  ",
			wantErr: true,
		},
		{
			name:     "OpenShift mesh ConfigMap rootNamespace wins",
			revision: "openshift-gateway",
			objects:  []runtime.Object{meshConfigMap("openshift-ingress", "istio-openshift-gateway", "istio-system")},
			want:     "istio-system",
		},
		{
			name:     "OpenShift mesh ConfigMap without rootNamespace defaults to istio-system",
			revision: "openshift-gateway",
			objects:  []runtime.Object{meshConfigMap("openshift-ingress", "istio-openshift-gateway", "")},
			want:     "istio-system",
		},
		{
			name:     "kind mesh ConfigMap without rootNamespace defaults to istio-system",
			revision: "coraza",
			objects:  []runtime.Object{meshConfigMap("coraza-system", "istio-coraza", "")},
			want:     "istio-system",
		},
		{
			name:     "mesh ConfigMap rootNamespace is returned verbatim after trimming",
			revision: "coraza",
			objects:  []runtime.Object{meshConfigMap("coraza-system", "istio-coraza", "  coraza-system  ")},
			want:     "coraza-system",
		},
		{
			name:         "OpenShift GatewayClass infers openshift-gateway revision when ISTIO_GATEWAY_REVISION is unset",
			gatewayClass: "  openshift-default  ",
			objects: []runtime.Object{
				istiodPod("openshift-ingress", "openshift-gateway"),
				meshConfigMap("openshift-ingress", "istio-openshift-gateway", "openshift-ingress"),
			},
			want: "openshift-ingress",
		},
		{
			name:         "explicit default revision wins over OpenShift GatewayClass",
			gatewayClass: "openshift-default",
			revision:     "default",
			objects: []runtime.Object{
				istiodPod("istio-system", ""),
				istiodPod("openshift-ingress", "openshift-gateway"),
				meshConfigMap("istio-system", "istio", "default-root"),
				meshConfigMap("openshift-ingress", "istio-openshift-gateway", "openshift-ingress"),
			},
			want: "default-root",
		},
		{
			name:    "default revision reads istio ConfigMap in istio-system",
			objects: []runtime.Object{meshConfigMap("istio-system", "istio", "")},
			want:    "istio-system",
		},
		{
			name:     "default revision alias reads istio ConfigMap",
			revision: "default",
			objects:  []runtime.Object{meshConfigMap("custom-istio", "istio", "custom-root")},
			want:     "custom-root",
		},
		{
			name:    "no mesh ConfigMap fails instead of guessing",
			wantErr: true,
		},
		{
			name:     "OpenShift revision without a mesh ConfigMap fails instead of guessing",
			revision: "openshift-gateway",
			wantErr:  true,
		},
		{
			name:      "unreadable control plane fails instead of guessing",
			revision:  "coraza",
			forbidAPI: true,
			wantErr:   true,
		},
		{
			name:     "non-default revision never falls back to istio ConfigMap",
			revision: "openshift-gateway",
			objects: []runtime.Object{
				meshConfigMap("openshift-ingress", "istio", "wrong-root"),
			},
			wantErr: true,
		},
		{
			name:     "multiple ConfigMaps for one revision are ambiguous",
			revision: "coraza",
			objects: []runtime.Object{
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
				meshConfigMap("openshift-ingress", "istio-coraza", "openshift-ingress"),
			},
			wantErr: true,
		},
		{
			name:     "multiple istiod namespaces for one revision are ambiguous",
			revision: "coraza",
			objects: []runtime.Object{
				istiodPod("coraza-system", "coraza"),
				istiodPod("other-system", "coraza"),
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
				meshConfigMap("other-system", "istio-coraza", "other-root"),
			},
			wantErr: true,
		},
		{
			name:     "terminating or failed istiod pods in other namespaces are ignored",
			revision: "coraza",
			objects: []runtime.Object{
				istiodPod("coraza-system", "coraza"),
				terminatingPod(istiodPod("old-system", "coraza")),
				failedPod(istiodPod("failed-system", "coraza")),
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
				meshConfigMap("old-system", "istio-coraza", "stale-root"),
			},
			want: "coraza-system",
		},
		{
			name:     "terminating istiod pod cannot select a stale namespace",
			revision: "coraza",
			objects: []runtime.Object{
				terminatingPod(istiodPod("old-system", "coraza")),
				meshConfigMap("old-system", "istio-coraza", "stale-root"),
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
			},
			wantErr: true,
		},
		{
			name:     "multiple istiod pods in one namespace are not ambiguous",
			revision: "coraza",
			objects: []runtime.Object{
				istiodPod("coraza-system", "coraza", "a"),
				istiodPod("coraza-system", "coraza", "b"),
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
			},
			want: "coraza-system",
		},
		{
			name:     "active revision selects its namespace even with another ConfigMap",
			revision: "coraza",
			objects: []runtime.Object{
				istiodPod("coraza-system", "coraza"),
				meshConfigMap("coraza-system", "istio-coraza", "coraza-system"),
				meshConfigMap("openshift-ingress", "istio-coraza", "wrong-root"),
			},
			want: "coraza-system",
		},
		{
			name:     "active revision does not use a ConfigMap from another namespace",
			revision: "coraza",
			objects: []runtime.Object{
				istiodPod("coraza-system", "coraza"),
				meshConfigMap("openshift-ingress", "istio-coraza", "wrong-root"),
			},
			wantErr: true,
		},
		{
			name:     "default revision ignores other revision pods",
			revision: "default",
			objects: []runtime.Object{
				istiodPod("istio-system", ""),
				istiodPod("istio-system", "default"),
				istiodPod("other-system", "other"),
				meshConfigMap("istio-system", "istio", "default-root"),
				meshConfigMap("other-system", "istio", "wrong-root"),
			},
			want: "default-root",
		},
		{
			name:          "unique ConfigMap is used when pods cannot be listed",
			revision:      "coraza",
			objects:       []runtime.Object{meshConfigMap("coraza-system", "istio-coraza", "coraza-system")},
			forbidPodList: true,
			want:          "coraza-system",
		},
		{
			name:                "ConfigMap list failure is not hidden by a pod error",
			revision:            "coraza",
			forbidPodList:       true,
			forbidConfigMapList: true,
			wantErr:             true,
		},
		{
			name:     "invalid mesh YAML is rejected",
			revision: "coraza",
			objects: []runtime.Object{
				rawMeshConfigMap("coraza-system", "istio-coraza", "rootNamespace: ["),
			},
			wantErr: true,
		},
		{
			name:     "ConfigMap without a mesh key uses Istio default root namespace",
			revision: "coraza",
			objects: []runtime.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "coraza-system", Name: "istio-coraza"}},
			},
			want: "istio-system",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ISTIO_ROOT_NAMESPACE", tt.root)
			t.Setenv("GATEWAY_CLASS", tt.gatewayClass)
			t.Setenv("ISTIO_GATEWAY_REVISION", tt.revision)
			client := fake.NewSimpleClientset(tt.objects...)
			if tt.forbidAPI {
				client.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "*"}, "*", errors.New("rbac"),
					)
				})
			}
			if tt.forbidPodList {
				client.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "pods"}, "", errors.New("rbac"),
					)
				})
			}
			if tt.forbidConfigMapList {
				client.PrependReactor("list", "configmaps", func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "configmaps"}, "", errors.New("rbac"),
					)
				})
			}

			got, err := resolveIstioRootNamespace(t.Context(), client)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveIstioRootNamespace() = %q, nil; want error", got)
				}
				if !strings.Contains(err.Error(), "ISTIO_ROOT_NAMESPACE") {
					t.Errorf("error %q does not mention ISTIO_ROOT_NAMESPACE", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveIstioRootNamespace() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolveIstioRootNamespace() = %q, want %q", got, tt.want)
			}
		})
	}
}
