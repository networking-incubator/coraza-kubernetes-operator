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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

const testSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newEngineWithWasm(namespace, name string, wasm *wafv1alpha1.WasmDriverConfig) *wafv1alpha1.Engine {
	return &wafv1alpha1.Engine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: wafv1alpha1.EngineSpec{
			RuleSet: wafv1alpha1.RuleSetReference{Name: "ruleset"},
			Target: wafv1alpha1.EngineTarget{
				Type: wafv1alpha1.EngineTargetTypeGateway,
				Name: "gateway",
			},
			Driver: wafv1alpha1.DriverConfig{
				Type: wafv1alpha1.DriverTypeWasm,
				Wasm: wasm,
			},
		},
	}
}

func TestEngineWasmDriverCEL(t *testing.T) {
	tests := []struct {
		name    string
		wasm    *wafv1alpha1.WasmDriverConfig
		wantErr string
	}{
		{
			name: "https url with sha256",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://example.com/plugin.wasm",
				SHA256: testSHA256,
			},
		},
		{
			name: "bracketed IPv6 URL",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://[2001:db8::1]:18080/plugin.wasm",
				SHA256: testSHA256,
			},
		},
		{
			name: "both omitted uses bundled module",
			wasm: &wafv1alpha1.WasmDriverConfig{},
		},
		{
			name:    "url without sha256",
			wasm:    &wafv1alpha1.WasmDriverConfig{URL: "https://example.com/plugin.wasm"},
			wantErr: "url and sha256 must be set together",
		},
		{
			name:    "sha256 without url",
			wasm:    &wafv1alpha1.WasmDriverConfig{SHA256: testSHA256},
			wantErr: "url and sha256 must be set together",
		},
		{
			name: "http url",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "http://example.com/plugin.wasm",
				SHA256: testSHA256,
			},
			wantErr: "url must be an https URL",
		},
		{
			name: "url with query",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://example.com/plugin.wasm?version=1",
				SHA256: testSHA256,
			},
			wantErr: "url must be an https URL without userinfo, query, or fragment",
		},
		{
			name: "url with fragment",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://example.com/plugin.wasm#fragment",
				SHA256: testSHA256,
			},
			wantErr: "url must be an https URL without userinfo, query, or fragment",
		},
		{
			name: "url with userinfo",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://user:password@example.com/plugin.wasm",
				SHA256: testSHA256,
			},
			wantErr: "url must be an https URL without userinfo, query, or fragment",
		},
		{
			name: "uppercase sha256",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://example.com/plugin.wasm",
				SHA256: strings.ToUpper(testSHA256),
			},
			wantErr: "sha256 must be 64 lowercase hexadecimal characters",
		},
		{
			name: "short sha256",
			wasm: &wafv1alpha1.WasmDriverConfig{
				URL:    "https://example.com/plugin.wasm",
				SHA256: testSHA256[:63],
			},
			wantErr: "sha256 must be 64 lowercase hexadecimal characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ns := setupTestNamespace(t, ctx)
			name := "cel-engine"

			err := k8sClient.Create(ctx, newEngineWithWasm(ns, name, tt.wasm))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Create() error = %v, want success", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Create() error = nil, want rejection")
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("Create() error = %v, want Invalid", err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Create() error = %q, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestEngineWasmDriverCELUpdate(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	name := "cel-engine-update"

	engine := newEngineWithWasm(ns, name, &wafv1alpha1.WasmDriverConfig{
		URL:    "https://example.com/plugin.wasm",
		SHA256: testSHA256,
	})
	if err := k8sClient.Create(ctx, engine); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	var current wafv1alpha1.Engine
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &current); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	current.Spec.Driver.Wasm.SHA256 = "not-a-digest"

	err := k8sClient.Update(ctx, &current)
	if err == nil {
		t.Fatal("Update() error = nil, want rejection")
	}
	if !strings.Contains(err.Error(), "sha256 must be 64 lowercase hexadecimal characters") {
		t.Fatalf("Update() error = %q, want sha256 rejection", err)
	}
}

func TestRuleDataCELRejectsReservedFileNames(t *testing.T) {
	tests := []struct {
		name     string
		object   string
		fileName string
	}{
		{name: "current directory", object: "cel-reserved-dot", fileName: "."},
		{name: "parent directory", object: "cel-reserved-dotdot", fileName: ".."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ns := setupTestNamespace(t, ctx)
			data := utils.NewTestRuleData(tt.object, ns, map[string]string{tt.fileName: "x"})

			err := k8sClient.Create(ctx, data)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not '.' or '..'")
		})
	}
}

// The Engine name is copied into label values, so a name over 63 characters
// is refused at admission instead of failing later in the NetworkPolicy apply.
func TestEngineNameLengthCEL(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	wasm := &wafv1alpha1.WasmDriverConfig{}

	require.NoError(t, k8sClient.Create(ctx, newEngineWithWasm(ns, strings.Repeat("a", 63), wasm)))

	err := k8sClient.Create(ctx, newEngineWithWasm(ns, strings.Repeat("a", 64), wasm))
	require.Error(t, err)
	assert.True(t, apierrors.IsInvalid(err), "Create() error = %v, want Invalid", err)
	assert.Contains(t, err.Error(), "metadata.name must be at most 63 characters")
}

// The name rule applies on create only. A rule that also ran on update would
// refuse status writes and finalizer removal for Engines created before the
// rule existed, so deleting them would hang.
func TestEngineNameLengthCELAllowsExistingLongNames(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	crds := apiextensionsclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions()

	crd, err := crds.Get(ctx, "engines.waf.k8s.coraza.io", metav1.GetOptions{})
	require.NoError(t, err)
	installed := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.XValidations
	require.NotEmpty(t, installed, "Engine CRD has no root validation rules")
	setRootRules := func(rules apiextensionsv1.ValidationRules) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current, err := crds.Get(ctx, crd.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.Versions[0].Schema.OpenAPIV3Schema.XValidations = rules
			_, err = crds.Update(ctx, current, metav1.UpdateOptions{})
			return err
		})
	}
	// createAllowed reports whether a dry-run create of a long name passes,
	// which tells when the API server serves the changed rules.
	createAllowed := func() bool {
		probe := newEngineWithWasm(ns, strings.Repeat("p", 64), &wafv1alpha1.WasmDriverConfig{})
		return k8sClient.Create(ctx, probe, client.DryRunAll) == nil
	}
	t.Cleanup(func() { _ = setRootRules(installed) })

	// Create a long-named Engine as if it existed before the rule.
	require.NoError(t, setRootRules(nil))
	require.Eventually(t, createAllowed, 30*time.Second, 100*time.Millisecond)
	engine := newEngineWithWasm(ns, strings.Repeat("a", 64), &wafv1alpha1.WasmDriverConfig{})
	engine.Finalizers = []string{"test.waf.k8s.coraza.io/hold"}
	require.NoError(t, k8sClient.Create(ctx, engine))

	require.NoError(t, setRootRules(installed))
	require.Eventually(t, func() bool { return !createAllowed() }, 30*time.Second, 100*time.Millisecond)

	engine.Status = &wafv1alpha1.EngineStatus{}
	meta.SetStatusCondition(&engine.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Test", Message: "status write",
	})
	require.NoError(t, k8sClient.Status().Update(ctx, engine), "status update of an existing long-named Engine")

	require.NoError(t, k8sClient.Delete(ctx, engine))
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: engine.Name}, engine))
	controllerutil.RemoveFinalizer(engine, "test.waf.k8s.coraza.io/hold")
	require.NoError(t, k8sClient.Update(ctx, engine), "finalizer removal of an existing long-named Engine")

	err = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: engine.Name}, engine)
	assert.True(t, apierrors.IsNotFound(err), "Get() error = %v, want NotFound after finalizer removal", err)
}
