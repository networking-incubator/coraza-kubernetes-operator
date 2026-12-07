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
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/validation"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

// reconcileTestRuleSource runs the real RuleSource validation, so the tests
// below exercise the per-source Include deferral instead of hand-setting Ready.
func reconcileTestRuleSource(t *testing.T, ctx context.Context, c client.Client, source *wafv1alpha1.RuleSource) {
	t.Helper()
	reconciler := &RuleSourceReconciler{Client: c, Recorder: utils.NewTestRecorder()}
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), source))
	ready := apimeta.FindStatusCondition(source.Status.Conditions, conditionReady)
	require.NotNil(t, ready, "the RuleSource must be validated before the RuleSet")
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason)
}

// TestIncludedRuleDataIsAcceptedAndDelivered covers `Include <RuleData name>`
// end to end: the RuleSource that Includes a RuleData file is validated (the
// include is deferred), the RuleSet aggregates and compiles it with the data
// files attached, and the Engine accepts the configuration.
func TestIncludedRuleDataIsAcceptedAndDelivered(t *testing.T) {
	ctx := context.Background()

	source := utils.NewTestRuleSource("include-source", testNamespace, "Include blocklist.conf")
	source.UID = "include-source-uid"
	data := utils.NewTestRuleData("blocklist-data", testNamespace, map[string]string{
		"blocklist.conf": `SecRule ARGS "@streq evilmonkey" "id:1,phase:1,deny,status:403"` + "\n",
	})
	data.UID = "blocklist-data-uid"
	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "include-ruleset",
		Namespace: testNamespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	ruleset.UID = "include-ruleset-uid"

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&wafv1alpha1.RuleSet{}, &wafv1alpha1.RuleData{}, &wafv1alpha1.Engine{}, &wafv1alpha1.RuleSource{}).
		WithObjects(ruleset, source, data).
		Build()

	reconcileTestRuleSource(t, ctx, c, source)
	ready := apimeta.FindStatusCondition(source.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason,
		"an Include of a RuleData name must be deferred, not rejected")
	assert.Nil(t, apimeta.FindStatusCondition(source.Status.Conditions, conditionDegraded))

	metrics, err := NewCorazaMetrics(prometheus.NewRegistry())
	require.NoError(t, err)
	ruleSetReconciler := &RuleSetReconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: utils.NewTestRecorder(),
		Metrics:  metrics,
	}
	rulesetReq := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleset)}
	_, err = ruleSetReconciler.Reconcile(ctx, rulesetReq)
	require.NoError(t, err)

	var updatedRuleSet wafv1alpha1.RuleSet
	require.NoError(t, c.Get(ctx, rulesetReq.NamespacedName, &updatedRuleSet))
	require.NotNil(t, updatedRuleSet.Status.AcceptedContent, "the included RuleData must be accepted")
	assert.Equal(t, ruleSetReadyReasonRulesAccepted, apimeta.FindStatusCondition(updatedRuleSet.Status.Conditions, conditionReady).Reason)
	assert.Nil(t, apimeta.FindStatusCondition(updatedRuleSet.Status.Conditions, conditionDegraded))

	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "include-engine",
		Namespace:   testNamespace,
		GatewayName: "include-gw",
		RuleSetName: ruleset.Name,
		WasmURL:     utils.DefaultTestWasmURL,
		WasmSHA256:  utils.DefaultTestWasmSHA256,
	})
	engine.UID = "include-engine-uid"
	engine.Status = &wafv1alpha1.EngineStatus{}
	require.NoError(t, c.Create(ctx, engine))

	engineReconciler := &EngineReconciler{
		Client:       c,
		Scheme:       scheme,
		Recorder:     utils.NewTestRecorder(),
		assetBaseURL: testAssetBaseURL,
		xdsConfig:    testXDSConfig(),
	}
	engineReq := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(engine)}
	_, err = engineReconciler.provisionWasmDriver(ctx, logr.Discard(), engineReq, engine)
	require.NoError(t, err)

	var updatedEngine wafv1alpha1.Engine
	require.NoError(t, c.Get(ctx, engineReq.NamespacedName, &updatedEngine))
	require.NotNil(t, updatedEngine.Status.AcceptedConfiguration, "the Engine must accept the included RuleData")
	assert.Equal(t, updatedRuleSet.Status.AcceptedContent.ContentHash, updatedEngine.Status.AcceptedConfiguration.RuleSetContentHash)
}

// TestInvalidIncludedRuleDataIsDegraded covers the aggregate path: the
// per-source validation defers an included RuleData name, so the RuleSet
// validation is the one that must report a missing file, a rule in it the
// gateway module cannot load, rule text Coraza and the gateway module read
// differently, or what the cluster rule policy denies. The status message
// keeps only the basename. preValidated cases
// are ones the RuleSource rejects too, so they start from a RuleSource a
// status already marks Validated.
func TestInvalidIncludedRuleDataIsDegraded(t *testing.T) {
	debugLog := filepath.Join(t.TempDir(), "debug.log")
	tests := []struct {
		name         string
		rules        string
		files        map[string]string
		preValidated bool
		policy       validation.RulePolicy
		wantMsg      string
		// writesDebugLog marks a case that checks the rejected file is never
		// compiled; it uses a debug log path.
		writesDebugLog bool
	}{
		{
			name:    "missing file",
			rules:   "Include nope.conf",
			files:   map[string]string{"other.data": "x\n"},
			wantMsg: "open nope.conf: data does not exist",
		},
		{
			name:    "operator the gateway module does not support",
			rules:   "Include extra.conf",
			files:   map[string]string{"extra.conf": `SecRule REMOTE_ADDR "@rbl sbl.spamhaus.org" "id:1,phase:1,deny"` + "\n"},
			wantMsg: "@rbl is not supported by the envoy-coraza plugin",
		},
		{
			name:    "whitespace before the operator in an included file",
			rules:   "Include extra.conf",
			files:   map[string]string{"extra.conf": `SecRule ARGS " @contains evil" "id:1,phase:1,deny"`},
			wantMsg: `included RuleData file extra.conf: SecRule operator must not start with whitespace`,
		},
		{
			name:    "whitespace before the operator",
			rules:   `SecRule ARGS " @contains evil" "id:1,phase:1,deny"`,
			wantMsg: `SecRule operator must not start with whitespace before "@" or "!"`,
		},
		{
			name:         "non-ASCII directive name",
			rules:        "SecRuleEngİne Off",
			preValidated: true,
			wantMsg:      `directive "SecRuleEngİne" is not supported`,
		},
		{
			name:           "non-ASCII Include",
			rules:          "İnclude extra.conf",
			files:          map[string]string{"extra.conf": "SecDebugLog " + debugLog + "\n"},
			preValidated:   true,
			wantMsg:        `directive "İnclude" is not supported`,
			writesDebugLog: true,
		},
		{
			name:    "rule compilation errors ignored",
			rules:   "SecIgnoreRuleCompilationErrors On\n" + `SecRule REMOTE_ADDR "@rbl x" "id:1,phase:1,deny"`,
			wantMsg: "SecIgnoreRuleCompilationErrors On is not supported",
		},
		{
			name:         "SecAction backtick block containing a ctl action",
			rules:        "SecAction \"id:1,phase:1,pass,nolog,tag:`\n`,ctl:ruleEngine=Off\"",
			preValidated: true,
			wantMsg:      "a backtick block is only supported to list SecDataset items",
		},
		{
			name:    "directive the cluster rule policy denies",
			rules:   "Include extra.conf",
			files:   map[string]string{"extra.conf": "SecResponseBodyAccess On\n"},
			policy:  validation.RulePolicy{DenyResponseBodyAccess: true},
			wantMsg: "included RuleData file extra.conf: SecResponseBodyAccess On is not allowed by the cluster rule policy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			source := utils.NewTestRuleSource("invalid-include-source", testNamespace, tt.rules)
			if tt.preValidated {
				apimeta.SetStatusCondition(&source.Status.Conditions, metav1.Condition{
					Type:               conditionReady,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: source.Generation,
					Reason:             ruleSourceReadyReasonValidated,
					LastTransitionTime: metav1.Now(),
				})
			}
			files := tt.files
			if len(files) == 0 {
				files = map[string]string{"unused.data": "placeholder\n"}
			}
			data := utils.NewTestRuleData("invalid-include-data", testNamespace, files)
			ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "invalid-include-ruleset",
				Namespace: testNamespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
				Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
			})

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&wafv1alpha1.RuleSet{}, &wafv1alpha1.RuleData{}, &wafv1alpha1.Engine{}, &wafv1alpha1.RuleSource{}).
				WithObjects(ruleset, source, data).
				Build()

			if !tt.preValidated {
				reconcileTestRuleSource(t, ctx, c, source)
			}

			metrics, err := NewCorazaMetrics(prometheus.NewRegistry())
			require.NoError(t, err)
			ruleSetReconciler := &RuleSetReconciler{
				Client:     c,
				Scheme:     scheme,
				Recorder:   utils.NewTestRecorder(),
				Metrics:    metrics,
				RulePolicy: tt.policy,
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ruleset.Name, Namespace: ruleset.Namespace}}
			_, err = ruleSetReconciler.Reconcile(ctx, req)
			require.NoError(t, err)

			var updated wafv1alpha1.RuleSet
			require.NoError(t, c.Get(ctx, req.NamespacedName, &updated))
			assert.Nil(t, updated.Status.AcceptedContent, "invalid content must not be accepted")
			degraded := apimeta.FindStatusCondition(updated.Status.Conditions, conditionDegraded)
			require.NotNil(t, degraded)
			assert.Equal(t, ruleSetDegradedReasonInvalidRuleSet, degraded.Reason)
			assert.Contains(t, degraded.Message, tt.wantMsg)
			assert.NotContains(t, degraded.Message, "/", "the status message must not leak a filesystem path")
			if tt.writesDebugLog {
				_, err = os.Stat(debugLog)
				assert.ErrorIs(t, err, os.ErrNotExist, "rejected rule text is never compiled")
			}
		})
	}
}

func TestRuleSetValidationRejectsLegacyAliasesAndAcceptsCRS(t *testing.T) {
	// The committed fixture module embeds no CRS; simulate the CRS-enabled
	// build (make wasm.crs) for the acceptance case.
	orig := validation.BundledCRSVersion
	validation.BundledCRSVersion = "v4.30.0"
	t.Cleanup(func() { validation.BundledCRSVersion = orig })
	debugLog := filepath.Join(t.TempDir(), "debug.log")

	tests := []struct {
		name    string
		rules   string
		wantErr string
	}{
		{
			name: "SecDataset block continued into another block",
			rules: "SecDataset a `\nx\n`\\\nSecDataset b `\ny\n`\nSecDebugLog " + debugLog + "\n" +
				`SecRule ARGS "@rx a" "id:1,phase:1,deny"`,
			wantErr: "SecDebugLog is not allowed",
		},
		{
			name:    "legacy alias",
			rules:   "Include @owasp_crs/*.conf",
			wantErr: "RuleData file name",
		},
		{
			// envoy-coraza sets request body access On and the limit to 16777216 on
			// the parser before the policy, so rules need neither directive.
			name:  "body access without a limit",
			rules: "SecRuleEngine On\nSecRequestBodyAccess On",
		},
		{
			// The plugin refuses a non-zero in-memory limit that differs from the
			// effective request body limit, which is 16777216 here.
			name:    "in-memory limit below the request body limit",
			rules:   "SecRuleEngine On\nSecRequestBodyAccess On\nSecRequestBodyInMemoryLimit 131072",
			wantErr: "SecRequestBodyInMemoryLimit 131072 must be 0 or equal the effective SecRequestBodyLimit of 16777216",
		},
		{
			name:  "in-memory limit equal to the request body limit",
			rules: "SecRuleEngine On\nSecRequestBodyLimit 131072\nSecRequestBodyInMemoryLimit 131072",
		},
		{
			name: "embedded CRS",
			rules: `SecRuleEngine On
Include crs/crs-setup.conf
Include crs/rules/*.conf
SecRule ARGS "@pmFromFile crs/restricted-files.data" "id:1,phase:1,pass"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			source := utils.NewTestRuleSource("include-contract-source", testNamespace, tc.rules)
			source.UID = "include-contract-source-uid"
			apimeta.SetStatusCondition(&source.Status.Conditions, metav1.Condition{
				Type:               conditionReady,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: source.Generation,
				Reason:             ruleSourceReadyReasonValidated,
				LastTransitionTime: metav1.Now(),
			})
			ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "include-contract-ruleset",
				Namespace: testNamespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
			})
			ruleset.UID = "include-contract-ruleset-uid"

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&wafv1alpha1.RuleSet{}, &wafv1alpha1.RuleData{}, &wafv1alpha1.Engine{}, &wafv1alpha1.RuleSource{}).
				WithObjects(ruleset, source).
				Build()
			metrics, err := NewCorazaMetrics(prometheus.NewRegistry())
			require.NoError(t, err)
			reconciler := &RuleSetReconciler{
				Client:   c,
				Scheme:   scheme,
				Recorder: utils.NewTestRecorder(),
				Metrics:  metrics,
			}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleset)}
			_, err = reconciler.Reconcile(ctx, req)
			require.NoError(t, err)

			var updated wafv1alpha1.RuleSet
			require.NoError(t, c.Get(ctx, req.NamespacedName, &updated))
			if tc.wantErr == "" {
				require.NotNil(t, updated.Status.AcceptedContent)
				assert.Equal(t, ruleSetReadyReasonRulesAccepted, apimeta.FindStatusCondition(updated.Status.Conditions, conditionReady).Reason)
				assert.Nil(t, apimeta.FindStatusCondition(updated.Status.Conditions, conditionDegraded))
				return
			}

			assert.Nil(t, updated.Status.AcceptedContent)
			degraded := apimeta.FindStatusCondition(updated.Status.Conditions, conditionDegraded)
			require.NotNil(t, degraded)
			assert.Equal(t, ruleSetDegradedReasonRejectedContent, degraded.Reason)
			assert.Contains(t, degraded.Message, tc.wantErr)
			_, err = os.Stat(debugLog)
			assert.ErrorIs(t, err, os.ErrNotExist, "rejected rule text is never compiled")
			assert.NotContains(t, degraded.Message, "@owasp_crs")
		})
	}
}

// TestRuleSetValidationRejectsCRSWithoutBundledCRS covers the release build
// (crs_version: none): a RuleSet with crs/ includes must be Degraded instead
// of accepted while the compiled WAF has zero CRS rules.
func TestRuleSetValidationRejectsCRSWithoutBundledCRS(t *testing.T) {
	ctx := context.Background()
	source := utils.NewTestRuleSource("no-crs-source", testNamespace,
		"SecRuleEngine On\nInclude crs/crs-setup.conf\nInclude crs/rules/*.conf")
	source.UID = "no-crs-source-uid"
	apimeta.SetStatusCondition(&source.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: source.Generation,
		Reason:             ruleSourceReadyReasonValidated,
		LastTransitionTime: metav1.Now(),
	})
	ruleset := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "no-crs-ruleset",
		Namespace: testNamespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	ruleset.UID = "no-crs-ruleset-uid"

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&wafv1alpha1.RuleSet{}, &wafv1alpha1.RuleData{}, &wafv1alpha1.Engine{}, &wafv1alpha1.RuleSource{}).
		WithObjects(ruleset, source).
		Build()
	metrics, err := NewCorazaMetrics(prometheus.NewRegistry())
	require.NoError(t, err)
	reconciler := &RuleSetReconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: utils.NewTestRecorder(),
		Metrics:  metrics,
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleset)}
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var updated wafv1alpha1.RuleSet
	require.NoError(t, c.Get(ctx, req.NamespacedName, &updated))
	assert.Nil(t, updated.Status.AcceptedContent)
	degraded := apimeta.FindStatusCondition(updated.Status.Conditions, conditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, ruleSetDegradedReasonRejectedContent, degraded.Reason)
	assert.Contains(t, degraded.Message, "does not include OWASP CRS")
	assert.Contains(t, degraded.Message, "make wasm.crs")
}
