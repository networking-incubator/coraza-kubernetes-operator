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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

func TestRuleSourceReconciler_Validated(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-valid", testNamespace,
		`SecRule REQUEST_URI "@contains /x" "id:1,phase:1,pass,nolog"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder()}
	_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	ready := apimeta.FindStatusCondition(rs.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason)
}

func TestRuleSourceReconcilerRequeuesWhenOldStatusRacesSpecUpdate(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("stale-status-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })

	var old wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &old))
	source.Spec.Rules = testAcceptRuleText + "\nSecRule ARGS \"@contains updated\" \"id:2,phase:1,deny\""
	require.NoError(t, k8sClient.Update(ctx, source))
	var current wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &current))
	require.Greater(t, current.Generation, old.Generation)

	// Model an informer that has observed the new spec before a stale status
	// patch from the old generation arrives at the API server.
	cached := current.DeepCopy()
	current.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: old.Generation,
		Reason:             ruleSourceReadyReasonValidated,
		LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, &current))

	cacheClient := &staleRuleSourceCacheClient{
		Client:      k8sClient,
		sourceKey:   client.ObjectKeyFromObject(source),
		staleSource: cached,
	}
	recorder := utils.NewFakeRecorder()
	reconciler := &RuleSourceReconciler{
		Client:    cacheClient,
		APIReader: k8sClient,
		Recorder:  recorder,
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)}

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"a status-only cache/API skew must retry even though the primary status watch filters that write")
	require.Empty(t, recorder.Events, "normal informer lag must not emit validation alerts")

	// No update or unrelated event occurs between calls; the delayed retry sees
	// the now-consistent state and validates the edited generation.
	result, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &current))
	require.True(t, isConditionCurrent(
		current.Status.Conditions,
		conditionReady,
		ruleSourceReadyReasonValidated,
		current.Generation,
	))
}

func TestRuleSourceReconcilerDoesNotOverwriteStatusAfterConcurrentSpecEdit(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("concurrent-status-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })

	raceClient := &ruleSourceStatusRaceClient{
		Client:    k8sClient,
		sourceKey: client.ObjectKeyFromObject(source),
		newRules:  testAcceptRuleText + "\nSecRule ARGS \"@contains newer\" \"id:3,phase:1,deny\"",
	}
	reconciler := &RuleSourceReconciler{
		Client:    raceClient,
		APIReader: k8sClient,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err), "the old-generation status patch must use optimistic locking")
	require.True(t, raceClient.mutated)

	var current wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &current))
	require.Greater(t, current.Generation, source.Generation)
	ready := apimeta.FindStatusCondition(current.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	require.Equal(t, current.Generation, ready.ObservedGeneration)
	require.Equal(t, "ConcurrentValidation", ready.Reason,
		"the stale status write must not replace the newer generation's status")
}

func TestRuleSourceReconciler_InvalidRules(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-bad", testNamespace, `SecDefaultActionXPTO "INVALID"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	deg := apimeta.FindStatusCondition(rs.Status.Conditions, conditionDegraded)
	require.NotNil(t, deg)
	assert.Equal(t, metav1.ConditionTrue, deg.Status)
	assert.Equal(t, ruleSourceDegradedReasonInvalidRules, deg.Reason)
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "invalid"))
}

// TestRuleSourceReconciler_GatewayUnsupportedRules covers rules the gateway
// module cannot load as written: the RuleSource reports InvalidRules.
func TestRuleSourceReconciler_GatewayUnsupportedRules(t *testing.T) {
	tests := []struct {
		name    string
		rules   string
		wantMsg string
	}{
		{
			name:    "operator the gateway module does not support",
			rules:   `SecRule REMOTE_ADDR "@rbl sbl.spamhaus.org" "id:1,phase:1,deny"`,
			wantMsg: "@rbl is not supported by the envoy-coraza plugin",
		},
		{
			name:    "non-ASCII directive name",
			rules:   "SecRuleEngİne Off",
			wantMsg: `directive "SecRuleEngİne" is not supported`,
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			rs := utils.NewTestRuleSource(fmt.Sprintf("rs-ctrl-gateway-%d", i), testNamespace, tt.rules)
			require.NoError(t, k8sClient.Create(ctx, rs))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

			rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder()}
			_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)})
			require.NoError(t, err)

			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(rs), rs))
			deg := apimeta.FindStatusCondition(rs.Status.Conditions, conditionDegraded)
			require.NotNil(t, deg)
			assert.Equal(t, ruleSourceDegradedReasonInvalidRules, deg.Reason)
			assert.Contains(t, deg.Message, tt.wantMsg)
		})
	}
}

func TestRuleSourceReconciler_AuditLogTargets(t *testing.T) {
	ctx := context.Background()

	valid := utils.NewTestRuleSource("rs-ctrl-audit-stream", testNamespace,
		"SecRuleEngine On\nSecAuditEngine On\nSecAuditLogType Serial\nSecAuditLogFormat JSON")
	require.NoError(t, k8sClient.Create(ctx, valid))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, valid) })

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder()}
	_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: valid.Name, Namespace: valid.Namespace}})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: valid.Name, Namespace: valid.Namespace}, valid))
	ready := apimeta.FindStatusCondition(valid.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason)

	invalid := utils.NewTestRuleSource("rs-ctrl-audit-file", testNamespace,
		"SecRuleEngine On\nSecAuditEngine On\nSecAuditLog /var/log/audit.log")
	require.NoError(t, k8sClient.Create(ctx, invalid))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, invalid) })

	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: invalid.Name, Namespace: invalid.Namespace}})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: invalid.Name, Namespace: invalid.Namespace}, invalid))
	deg := apimeta.FindStatusCondition(invalid.Status.Conditions, conditionDegraded)
	require.NotNil(t, deg)
	assert.Equal(t, ruleSourceDegradedReasonInvalidRules, deg.Reason)
	assert.Contains(t, deg.Message, "SecAuditLog is not supported by envoy-coraza")
}

func TestRuleSourceReconciler_PatchOnlyFragment(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-patch-only", testNamespace,
		`SecRuleUpdateTargetById 932240 "!REQUEST_COOKIES:/^_ga(?:_\w+)?$/"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	ready := apimeta.FindStatusCondition(rs.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason)

	deg := apimeta.FindStatusCondition(rs.Status.Conditions, conditionDegraded)
	assert.Nil(t, deg)
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "skipped"))
	assert.Equal(t, float64(0), gatherValidationCounter(t, reg, "valid"))
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_rulesource_validation_duration_seconds"),
		"skipped outcomes must not emit validation duration histograms")
}

func TestRuleSourceReconciler_MalformedPatchOnlyFragment(t *testing.T) {
	// Patch-only classification is syntactic; Coraza cannot validate patches in isolation.
	// Malformed patch text still reaches Ready here; RuleSet aggregate validation is authoritative.
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-patch-bad", testNamespace,
		`SecRuleUpdateTargetById 999999 "this is not valid patch syntax"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	ready := apimeta.FindStatusCondition(rs.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ruleSourceReadyReasonValidated, ready.Reason)
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "skipped"))
	assert.Equal(t, float64(0), gatherValidationCounter(t, reg, "valid"))
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_rulesource_validation_duration_seconds"),
		"skipped outcomes must not emit validation duration histograms")
}

// TestRuleSourceReconciler_PatchOnlyFragmentWithBadInclude covers the guard for
// patch-only fragments: Coraza is skipped, but an Include the plugin cannot
// resolve must still be rejected at source level.
func TestRuleSourceReconciler_PatchOnlyFragmentWithBadInclude(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-patch-bad-include", testNamespace,
		"SecRuleRemoveById 1\nInclude @notanalias")
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	deg := apimeta.FindStatusCondition(rs.Status.Conditions, conditionDegraded)
	require.NotNil(t, deg)
	assert.Equal(t, metav1.ConditionTrue, deg.Status)
	assert.Equal(t, ruleSourceDegradedReasonInvalidRules, deg.Reason)
	assert.Contains(t, deg.Message, "crs/crs-setup.conf")
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "invalid"))
	assert.Equal(t, float64(0), gatherValidationCounter(t, reg, "skipped"))
}

// TestRuleSourceReconciler_CRSWithoutBundledCRS covers the release build
// (crs_version: none): a crs/ include resolves nothing in a module without
// embed-crs, so the source must be Degraded instead of Ready with a zero-rule
// WAF downstream.
func TestRuleSourceReconciler_CRSWithoutBundledCRS(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-no-crs", testNamespace,
		"SecRuleEngine On\nInclude crs/crs-setup.conf\nInclude crs/rules/*.conf")
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	deg := apimeta.FindStatusCondition(rs.Status.Conditions, conditionDegraded)
	require.NotNil(t, deg)
	assert.Equal(t, metav1.ConditionTrue, deg.Status)
	assert.Equal(t, ruleSourceDegradedReasonInvalidRules, deg.Reason)
	assert.Contains(t, deg.Message, "does not include OWASP CRS")
	assert.Contains(t, deg.Message, "make wasm.crs")
}

func TestRuleSourceReconciler_MetricsNotIncrementedOnResync(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-resync", testNamespace,
		`SecRule REQUEST_URI "@contains /x" "id:1,phase:1,pass,nolog"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder(), Metrics: m}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}}

	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "valid"))

	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "valid"),
		"second reconcile with unchanged Ready condition must not increment validation counter")
}

// TestRuleSourceReconciler_MetricsRecordOnSuccess verifies that after a
// successful reconcile the RecordRuleSource path fires and coraza_rulesource_info
// is set to 1 for the resource.
func TestRuleSourceReconciler_MetricsRecordOnSuccess(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-metrics-ok", testNamespace,
		`SecRule REQUEST_URI "@contains /test" "id:10,phase:1,pass,nolog"`)
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	rec := &RuleSourceReconciler{
		Client:   k8sClient,
		Recorder: utils.NewTestRecorder(),
		Metrics:  m,
	}
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	// The defer in Reconcile fires RecordRuleSource: info gauge must be 1.
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_rulesource_info"),
		"coraza_rulesource_info must be emitted after successful reconcile")
	assert.Equal(t, float64(1), gatherValidationCounter(t, reg, "valid"))
}

// TestRuleSourceReconciler_MetricsForgetOnNotFound verifies that reconciling a
// deleted RuleSource calls ForgetRuleSource and the info series is cleared.
func TestRuleSourceReconciler_MetricsForgetOnNotFound(t *testing.T) {
	ctx := context.Background()

	reg := prometheus.NewRegistry()
	m, err := NewCorazaMetrics(reg)
	require.NoError(t, err)

	// Pre-populate the series to simulate a previously-recorded RuleSource.
	m.RecordRuleSource(minimalRuleSource(testNamespace, "rs-metrics-gone"))
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_rulesource_info"),
		"pre-condition: info series must exist before reconcile")

	rec := &RuleSourceReconciler{
		Client:   k8sClient,
		Recorder: utils.NewTestRecorder(),
		Metrics:  m,
	}
	// Reconcile a resource that does not exist in the cluster.
	_, err = rec.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "rs-metrics-gone", Namespace: testNamespace},
	})
	require.NoError(t, err)

	// ForgetRuleSource must have deleted the series.
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_rulesource_info"),
		"coraza_rulesource_info must be gone after not-found reconcile")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_rulesource_condition"),
		"coraza_rulesource_condition must be gone after not-found reconcile")
}

func TestRuleSourceReconciler_ValidationSkipped(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-skip", testNamespace, "SecCollectionTimeout 1")
	rs.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder()}
	_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	ready := apimeta.FindStatusCondition(rs.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ruleSourceReadyReasonValidationSkipped, ready.Reason)
}

// TestRuleSourceReconciler_SkipAnnotationRemoved covers removing the skip
// annotation without a spec change: the rules are validated.
func TestRuleSourceReconciler_SkipAnnotationRemoved(t *testing.T) {
	ctx := context.Background()
	rs := utils.NewTestRuleSource("rs-ctrl-unskip", testNamespace, `SecDefaultActionXPTO "INVALID"`)
	rs.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, rs) })

	rec := &RuleSourceReconciler{Client: k8sClient, Recorder: utils.NewTestRecorder()}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, rs))
	require.True(t, isConditionCurrent(rs.Status.Conditions, conditionReady, ruleSourceReadyReasonValidationSkipped, rs.Generation))

	generation := rs.Generation
	rs.Annotations = nil
	require.NoError(t, k8sClient.Update(ctx, rs))
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, rs))
	require.Equal(t, generation, rs.Generation, "removing the annotation does not change the spec")
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, req.NamespacedName, rs))
	assert.True(t, isConditionCurrent(rs.Status.Conditions, conditionDegraded, ruleSourceDegradedReasonInvalidRules, rs.Generation))
}

type ruleSourceStatusRaceClient struct {
	client.Client
	sourceKey types.NamespacedName
	newRules  string
	mutated   bool
}

func (c *ruleSourceStatusRaceClient) Status() client.StatusWriter {
	return &ruleSourceStatusRaceWriter{
		StatusWriter: c.Client.Status(),
		client:       c,
	}
}

type ruleSourceStatusRaceWriter struct {
	client.StatusWriter
	client *ruleSourceStatusRaceClient
}

func (w *ruleSourceStatusRaceWriter) Patch(
	ctx context.Context,
	obj client.Object,
	patch client.Patch,
	opts ...client.SubResourcePatchOption,
) error {
	if !w.client.mutated {
		var source wafv1alpha1.RuleSource
		if err := w.client.Client.Get(ctx, w.client.sourceKey, &source); err != nil {
			return err
		}
		source.Spec.Rules = w.client.newRules
		if err := w.client.Client.Update(ctx, &source); err != nil {
			return err
		}

		if err := w.client.Client.Get(ctx, w.client.sourceKey, &source); err != nil {
			return err
		}
		source.Status.Conditions = []metav1.Condition{{
			Type:               conditionReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: source.Generation,
			Reason:             "ConcurrentValidation",
			LastTransitionTime: metav1.Now(),
		}}
		if err := w.client.Client.Status().Update(ctx, &source); err != nil {
			return err
		}
		w.client.mutated = true
	}
	return w.StatusWriter.Patch(ctx, obj, patch, opts...)
}
