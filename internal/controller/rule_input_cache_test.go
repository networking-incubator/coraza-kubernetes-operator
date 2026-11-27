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
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/ecds/render"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/assemble"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

func loadRuleSetInputs(ctx context.Context, reader client.Reader, ruleset *wafv1alpha1.RuleSet) (assemble.Inputs, error) {
	view, err := loadRuleSetInputView(ctx, reader, ruleset, true)
	if err != nil {
		return assemble.Inputs{}, err
	}
	return view.inputs, nil
}

func TestRuleInputWatchPredicatesObserveStatusAndValidationAnnotation(t *testing.T) {
	oldSource := &wafv1alpha1.RuleSource{ObjectMeta: metav1.ObjectMeta{
		Namespace:  testNamespace,
		Name:       "watch-source",
		Generation: 4,
		Annotations: map[string]string{
			wafv1alpha1.AnnotationSkipValidation: "false",
		},
	}}
	newSource := oldSource.DeepCopy()
	newSource.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: oldSource.Generation,
		Reason:             ruleSourceReadyReasonValidationSkipped,
	}}
	require.True(t, ruleSourceWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: oldSource,
		ObjectNew: newSource,
	}), "a status-only RuleSource change must enqueue its RuleSets")

	annotatedSource := oldSource.DeepCopy()
	annotatedSource.Annotations = nil
	require.True(t, ruleSourceWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: oldSource,
		ObjectNew: annotatedSource,
	}), "the validation annotation changes RuleSource readiness without generation")

	unrelatedSource := oldSource.DeepCopy()
	unrelatedSource.Annotations["example.com/note"] = "changed"
	require.False(t, ruleSourceWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: oldSource,
		ObjectNew: unrelatedSource,
	}), "unrelated metadata does not trigger RuleSet validation")

	oldData := &wafv1alpha1.RuleData{ObjectMeta: metav1.ObjectMeta{
		Namespace:  testNamespace,
		Name:       "watch-data",
		Generation: 2,
	}}
	newData := oldData.DeepCopy()
	newData.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: oldData.Generation,
		Reason:             "Loaded",
	}}
	require.False(t, ruleDataWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: oldData,
		ObjectNew: newData,
	}), "the RuleSet's own Ready=Loaded patch was already handled by that reconcile")

	externalData := oldData.DeepCopy()
	externalData.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: oldData.Generation,
		Reason:             "ExternalChange",
	}}
	require.True(t, ruleDataWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: oldData,
		ObjectNew: externalData,
	}), "external RuleData status changes must still refresh referencing RuleSets")
}

func TestRuleSetPendingRuleSourceVerifiesRuleDataWithoutReadingRuleSources(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("pending-source", namespace, testAcceptRuleText)
	data := utils.NewTestRuleData("pending-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, source)
		_ = k8sClient.Delete(ctx, data)
	})
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "pending-source-inputs",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	cached := &ruleSetInputTestClient{
		Client:              k8sClient,
		stripRuleSourceSpec: true,
		stripRuleDataSpec:   true,
	}
	apiCounts := &apiReaderOperationCounts{}
	registry := prometheus.NewRegistry()
	metrics, err := NewCorazaMetrics(registry)
	require.NoError(t, err)
	reconciler := &RuleSetReconciler{
		Client:    cached,
		APIReader: &countedAPIReader{Reader: k8sClient, counts: apiCounts},
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
		Metrics:   metrics,
	}

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter)
	sourceGets, dataGets := apiCounts.inputGets()
	require.Zero(t, sourceGets, "pending validation must be gated before live RuleSource reads")
	require.EqualValues(t, 1, dataGets, "RuleData must be read and identity-checked before reporting it Loaded")
	require.Equal(t, 1, cached.sourceGets, "the preflight needs only informer RuleSource metadata")
	require.Equal(t, 1, cached.dataGets, "only RuleData status metadata is needed while a RuleSource is pending")

	var currentData wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &currentData))
	require.Equal(t, data.Spec.Files, currentData.Spec.Files, "the metadata-only status patch must preserve API-stored files")
	require.True(t, isConditionCurrent(currentData.Status.Conditions, conditionReady, "Loaded", currentData.Generation))
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.ruledataInfo.WithLabelValues(namespace, data.Name)))
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.ruledataCondition.WithLabelValues(namespace, data.Name, conditionReady)))
}

func TestRuleSetPendingSourceRetrySurvivesSuppressedRuleDataLoadedWatch(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("suppressed-loaded-source", namespace, testAcceptRuleText)
	data := utils.NewTestRuleData("suppressed-loaded-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, source)
		_ = k8sClient.Delete(ctx, data)
	})
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "suppressed-loaded-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	var unloaded wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &unloaded))
	reconciler := &RuleSetReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)}
	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter)

	var loaded wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &loaded))
	require.True(t, isConditionCurrent(loaded.Status.Conditions, conditionReady, "Loaded", loaded.Generation))
	require.False(t, ruleDataWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: &unloaded,
		ObjectNew: &loaded,
	}), "the RuleData Ready=Loaded transition must remain suppressed")

	// The pending-source delay, not the suppressed RuleData event, is what
	// brings this RuleSet back after source validation completes.
	_, err = (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)
	result, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, request.NamespacedName, &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent)
}

func TestPendingRuleSourceDoesNotInvalidateUnrelatedInputFlight(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("pending-flight-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "pending-flight-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	metadataView, err := loadRuleSetInputView(ctx, k8sClient, &currentRuleSet, false)
	require.NoError(t, err)
	fullView, err := loadRuleSetInputView(ctx, k8sClient, &currentRuleSet, true)
	require.NoError(t, err)

	cache := newRuleSetInputCache()
	const oldEngineHash = "sha256:previous-engine-acceptance"
	staleView := cloneRuleSetInputView(metadataView)
	staleView.inputs.Sources[0].Generation--
	staleView.sources[0].Generation--
	_, hit, err := cache.getOrLoad(ctx, &currentRuleSet, staleView, "sha256:stale-input-state",
		func(context.Context) (ruleSetInputView, bool, error) {
			return fullView, true, nil
		})
	require.NoError(t, err)
	require.False(t, hit)

	started := make(chan struct{})
	release := make(chan struct{})
	ownerResult := make(chan error, 1)
	go func() {
		_, _, err := cache.getOrLoad(ctx, &currentRuleSet, metadataView, oldEngineHash,
			func(context.Context) (ruleSetInputView, bool, error) {
				close(started)
				<-release
				return fullView, true, nil
			})
		ownerResult <- err
	}()
	<-started

	notified := &waitNotifyingContext{Context: ctx, entered: make(chan struct{})}
	waiterResult := make(chan struct {
		hit bool
		err error
	}, 1)
	go func() {
		_, hit, err := cache.getOrLoad(notified, &currentRuleSet, metadataView, oldEngineHash,
			func(context.Context) (ruleSetInputView, bool, error) {
				return ruleSetInputView{}, false, errors.New("pending source unexpectedly started another load")
			})
		waiterResult <- struct {
			hit bool
			err error
		}{hit: hit, err: err}
	}()
	<-notified.entered

	reconciler := &RuleSetReconciler{
		Client:     k8sClient,
		APIReader:  k8sClient,
		Scheme:     scheme,
		Recorder:   utils.NewTestRecorder(),
		inputCache: cache,
	}
	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter)
	entries, _, _ := cache.stats()
	require.Zero(t, entries, "the first pending state invalidates entries tied to older input identities")
	result, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter)
	close(release)
	require.NoError(t, <-ownerResult)

	select {
	case result := <-waiterResult:
		require.NoError(t, result.err, "pending validation must not abort a different accepted-hash flight")
		require.True(t, result.hit)
	case <-time.After(5 * time.Second):
		t.Fatal("the concurrent input-flight waiter did not finish")
	}
}

func TestRuleSetPendingRuleSourceHandlesRuleDataCacheMiss(t *testing.T) {
	for _, test := range []struct {
		name     string
		dataLive bool
	}{
		{name: "live RuleData exists", dataLive: true},
		{name: "live RuleData missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			namespace := setupTestNamespace(t, ctx)
			source := utils.NewTestRuleSource("pending-cache-miss-source", namespace, testAcceptRuleText)
			require.NoError(t, k8sClient.Create(ctx, source))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })

			const dataName = "pending-cache-miss-data"
			if test.dataLive {
				data := utils.NewTestRuleData(dataName, namespace, map[string]string{"rules.data": "blocked.example\n"})
				require.NoError(t, k8sClient.Create(ctx, data))
				t.Cleanup(func() { _ = k8sClient.Delete(ctx, data) })
			}
			ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "pending-cache-miss-ruleset",
				Namespace: namespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
				Data:      []wafv1alpha1.DataReference{{Name: dataName}},
			})
			require.NoError(t, k8sClient.Create(ctx, ruleSet))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

			apiCounts := &apiReaderOperationCounts{}
			registry := prometheus.NewRegistry()
			metrics, err := NewCorazaMetrics(registry)
			require.NoError(t, err)
			reconciler := &RuleSetReconciler{
				Client: &ruleSetInputTestClient{
					Client: k8sClient,
					failRuleDataGet: apierrors.NewNotFound(
						schema.GroupResource{Group: wafv1alpha1.GroupVersion.Group, Resource: "ruledata"},
						dataName,
					),
				},
				APIReader: &countedAPIReader{Reader: k8sClient, counts: apiCounts},
				Scheme:    scheme,
				Recorder:  utils.NewTestRecorder(),
				Metrics:   metrics,
			}
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
			require.NoError(t, err)
			sourceGets, dataGets := apiCounts.inputGets()
			require.Zero(t, sourceGets, "pending source validation must still gate live RuleSource reads")
			require.EqualValues(t, 1, dataGets, "the live RuleData presence check must preserve the cache-miss outcome")

			var currentRuleSet wafv1alpha1.RuleSet
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
			require.Nil(t, currentRuleSet.Status.AcceptedContent)
			if !test.dataLive {
				require.Zero(t, result.RequeueAfter, "a confirmed missing reference is reported, not polled")
				require.True(t, isConditionCurrent(currentRuleSet.Status.Conditions, conditionDegraded, "RuleDataNotFound", currentRuleSet.Generation))
				ready := apimeta.FindStatusCondition(currentRuleSet.Status.Conditions, conditionReady)
				require.NotNil(t, ready)
				require.NotEqual(t, "AwaitingRuleSourceValidation", ready.Reason)
				require.Zero(t, testutil.ToFloat64(metrics.ruledataInfo.WithLabelValues(namespace, dataName)))
				return
			}

			require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter)
			ready := apimeta.FindStatusCondition(currentRuleSet.Status.Conditions, conditionReady)
			require.NotNil(t, ready)
			require.Equal(t, "AwaitingRuleSourceValidation", ready.Reason)
			var currentData wafv1alpha1.RuleData
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dataName}, &currentData))
			require.Empty(t, currentData.Status.Conditions, "a cache miss with a live object must not mark it Loaded")
		})
	}
}

func TestPendingRuleDataIsNotMarkedLoadedWhenLiveContentCannotBeVerified(t *testing.T) {
	for _, test := range []struct {
		name    string
		dataErr error
		wantErr bool
		reason  string
	}{
		{
			name:    "direct reader unavailable",
			dataErr: errors.New("direct reader unavailable"),
			wantErr: true,
			reason:  "RuleDataAccessError",
		},
		{
			name: "live RuleData missing",
			dataErr: apierrors.NewNotFound(
				schema.GroupResource{Group: wafv1alpha1.GroupVersion.Group, Resource: "ruledata"},
				"pending-direct-check-data",
			),
			reason: "RuleDataNotFound",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			namespace := setupTestNamespace(t, ctx)
			source := utils.NewTestRuleSource("pending-direct-check-source", namespace, testAcceptRuleText)
			data := utils.NewTestRuleData("pending-direct-check-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
			require.NoError(t, k8sClient.Create(ctx, source))
			require.NoError(t, k8sClient.Create(ctx, data))
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, source)
				_ = k8sClient.Delete(ctx, data)
			})
			ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "pending-direct-check-ruleset",
				Namespace: namespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
				Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
			})
			require.NoError(t, k8sClient.Create(ctx, ruleSet))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

			registry := prometheus.NewRegistry()
			metrics, err := NewCorazaMetrics(registry)
			require.NoError(t, err)
			reconciler := &RuleSetReconciler{
				Client: &ruleSetInputTestClient{
					Client:            k8sClient,
					stripRuleDataSpec: true,
				},
				APIReader: &failingRuleInputReader{Reader: k8sClient, dataErr: test.dataErr},
				Scheme:    scheme,
				Recorder:  utils.NewTestRecorder(),
				Metrics:   metrics,
			}

			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
			if test.wantErr {
				require.ErrorContains(t, err, "direct reader unavailable")
			} else {
				require.NoError(t, err)
			}

			var currentData wafv1alpha1.RuleData
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &currentData))
			require.Empty(t, currentData.Status.Conditions, "an unverified pruned object must not be reported Loaded")
			require.Equal(t, data.Spec.Files, currentData.Spec.Files, "status handling must preserve API-stored files")
			require.Zero(t, testutil.ToFloat64(metrics.ruledataInfo.WithLabelValues(namespace, data.Name)),
				"unverified RuleData must not be recorded as loaded")

			var currentRuleSet wafv1alpha1.RuleSet
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
			require.True(t, isConditionCurrent(currentRuleSet.Status.Conditions, conditionDegraded, test.reason, currentRuleSet.Generation))
		})
	}
}

func TestRuleDataReadyPatchPreservesStatusConflict(t *testing.T) {
	for _, test := range []struct {
		name           string
		validateSource bool
	}{
		{name: "pending RuleSource"},
		{name: "validated RuleSource", validateSource: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			namespace := setupTestNamespace(t, ctx)
			source := utils.NewTestRuleSource("ruledata-conflict-source", namespace, testAcceptRuleText)
			data := utils.NewTestRuleData("ruledata-conflict-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
			require.NoError(t, k8sClient.Create(ctx, source))
			require.NoError(t, k8sClient.Create(ctx, data))
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, source)
				_ = k8sClient.Delete(ctx, data)
			})
			if test.validateSource {
				_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
					Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
				require.NoError(t, err)
			}
			ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "ruledata-conflict-ruleset",
				Namespace: namespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
				Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
			})
			require.NoError(t, k8sClient.Create(ctx, ruleSet))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

			reader := &mutateRuleDataStatusAfterGetReader{
				Client:  k8sClient,
				dataKey: client.ObjectKeyFromObject(data),
			}
			reconciler := &RuleSetReconciler{
				Client:    &ruleSetInputTestClient{Client: k8sClient, stripRuleDataSpec: true},
				APIReader: reader,
				Scheme:    scheme,
				Recorder:  utils.NewTestRecorder(),
			}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
			require.Error(t, err)
			require.True(t, apierrors.IsConflict(err), "a stale Ready patch must use the live resourceVersion")
			require.True(t, reader.mutated)

			var currentData wafv1alpha1.RuleData
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &currentData))
			ready := apimeta.FindStatusCondition(currentData.Status.Conditions, conditionReady)
			require.NotNil(t, ready)
			require.Equal(t, "ExternalChange", ready.Reason, "the concurrent status update must not be overwritten")
			require.Equal(t, data.Spec.Files, currentData.Spec.Files, "a failed status patch must preserve API-stored files")
		})
	}
}

func TestRuleSourceReconcilerReadsFullRulesFromAPIReader(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	rules := `SecRule REMOTE_ADDR "@rbl sbl.spamhaus.org" "id:1,phase:1,deny"`
	source := utils.NewTestRuleSource("pruned-source", namespace, rules)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })

	cached := &ruleSetInputTestClient{Client: k8sClient, stripRuleSourceSpec: true}
	reconciler := &RuleSourceReconciler{
		Client:    cached,
		APIReader: k8sClient,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)
	require.Equal(t, 2, cached.sourceGets, "the cache view is checked again before a status patch")

	var current wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &current))
	require.Equal(t, rules, current.Spec.Rules, "status patching must not erase the API-stored rules")
	degraded := apimeta.FindStatusCondition(current.Status.Conditions, conditionDegraded)
	require.NotNil(t, degraded)
	require.Contains(t, degraded.Message, "@rbl", "pruning must not bypass the unsupported-operator guard")
}

func TestMissingAPIReaderCannotValidatePrunedRuleInputContent(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("missing-api-reader-source", namespace, testAcceptRuleText)
	data := utils.NewTestRuleData("missing-api-reader-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, source)
		_ = k8sClient.Delete(ctx, data)
	})

	pruned := &ruleSetInputTestClient{
		Client:              k8sClient,
		stripRuleSourceSpec: true,
		stripRuleDataSpec:   true,
	}
	reconciler := &RuleSourceReconciler{Client: pruned, Recorder: utils.NewTestRecorder()}
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.ErrorIs(t, err, errRuleInputContentUnavailable)

	var currentSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &currentSource))
	require.Empty(t, currentSource.Status.Conditions, "a pruned empty rule view must not be marked validated")

	_, err = loadConsistentRuleData(ctx, pruned, pruned, namespace, data.Name)
	require.ErrorIs(t, err, errRuleInputContentUnavailable, "pruned RuleData must not be accepted as an empty file set")
}

func TestRuleSetReconcilerLoadsFullInputsAndPatchesRuleDataFromAPIReader(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("pruned-rulesource", namespace, testAcceptRuleText+"\n"+testAcceptDataRuleText)
	data := utils.NewTestRuleData("pruned-ruledata", namespace, map[string]string{"some.data": "evildata\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, source)
		_ = k8sClient.Delete(ctx, data)
	})
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "pruned-inputs",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	cached := &ruleSetInputTestClient{
		Client:              k8sClient,
		stripRuleSourceSpec: true,
		stripRuleDataSpec:   true,
	}
	reconciler := &RuleSetReconciler{
		Client:    cached,
		APIReader: k8sClient,
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	require.GreaterOrEqual(t, cached.sourceGets, 2)
	require.GreaterOrEqual(t, cached.dataGets, 2)

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent)
	inputs, err := loadRuleSetInputs(ctx, k8sClient, &currentRuleSet)
	require.NoError(t, err)
	content, err := assemble.Assemble(inputs)
	require.NoError(t, err)
	hash, err := render.RuleSetContentHash(content)
	require.NoError(t, err)
	require.Equal(t, hash, currentRuleSet.Status.AcceptedContent.ContentHash)

	var currentData wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &currentData))
	require.Equal(t, "evildata\n", currentData.Spec.Files["some.data"])
	require.True(t, isConditionCurrent(currentData.Status.Conditions, conditionReady, "Loaded", currentData.Generation))
}

func TestRuleSetReconcilerReusesAcceptedInputsWithoutPayloadGets(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("cached-ruleset-source", namespace, testAcceptRuleText+"\n"+testAcceptDataRuleText)
	data := utils.NewTestRuleData("cached-ruleset-data", namespace, map[string]string{"some.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, source)
		_ = k8sClient.Delete(ctx, data)
	})
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "cached-ruleset-inputs",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	counts := &apiReaderOperationCounts{}
	registry := prometheus.NewRegistry()
	metrics, err := NewCorazaMetrics(registry)
	require.NoError(t, err)
	reconciler := &RuleSetReconciler{
		Client: &ruleSetInputTestClient{
			Client:              k8sClient,
			stripRuleSourceSpec: true,
			stripRuleDataSpec:   true,
		},
		APIReader:  &countedAPIReader{Reader: k8sClient, counts: counts},
		Scheme:     scheme,
		Recorder:   utils.NewTestRecorder(),
		Metrics:    metrics,
		inputCache: newRuleSetInputCache(),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)}
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	sourceGets, dataGets := counts.inputGets()
	require.EqualValues(t, 1, sourceGets, "the initial accepted content needs one verified live read")
	require.EqualValues(t, 1, dataGets)

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	sourceGets, dataGets = counts.inputGets()
	require.EqualValues(t, 1, sourceGets, "an accepted no-op must reuse its verified RuleSource payload")
	require.EqualValues(t, 1, dataGets, "an accepted no-op must reuse its verified RuleData payload")
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.ruledataInfo.WithLabelValues(namespace, data.Name)))
	entries, retainedBytes, _ := reconciler.inputCache.stats()
	require.Equal(t, 1, entries)
	require.Greater(t, retainedBytes, int64(0))

	var annotatedSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &annotatedSource))
	sourceGeneration := annotatedSource.Generation
	annotatedSource.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
	require.NoError(t, k8sClient.Update(ctx, &annotatedSource))
	require.Equal(t, sourceGeneration, annotatedSource.Generation, "the validation annotation does not bump generation")

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter, "stale validation status must gate a same-generation annotation change")
	sourceGets, dataGets = counts.inputGets()
	require.EqualValues(t, 1, sourceGets, "a pending source annotation must not fetch payloads")
	require.EqualValues(t, 1, dataGets)

	_, err = (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)
	var validatedSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &validatedSource))
	require.True(t, isConditionCurrent(validatedSource.Status.Conditions, conditionReady, ruleSourceReadyReasonValidationSkipped, sourceGeneration))

	result, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	sourceGets, dataGets = counts.inputGets()
	require.EqualValues(t, 2, sourceGets, "same-generation validation status changes must re-read and revalidate content")
	require.EqualValues(t, 2, dataGets)
}

func TestRuleSetReconcilerRechecksGatewayParityOnCachedAcceptedInputs(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource(
		"cached-parity-source",
		namespace,
		`SecRule ARGS " @contains evil" "id:77,phase:1,deny"`,
	)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "cached-parity-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	inputs, err := loadRuleSetInputs(ctx, k8sClient, &currentRuleSet)
	require.NoError(t, err)
	content, err := assemble.Assemble(inputs)
	require.NoError(t, err)
	hash, err := render.RuleSetContentHash(content)
	require.NoError(t, err)
	currentRuleSet.Status.AcceptedContent = &wafv1alpha1.RuleSetAcceptedContent{
		ObservedGeneration: currentRuleSet.Generation,
		ContentHash:        hash,
	}
	applyStatusReady(&currentRuleSet.Status.Conditions, currentRuleSet.Generation, ruleSetReadyReasonRulesAccepted, "Rules accepted")
	require.NoError(t, k8sClient.Status().Update(ctx, &currentRuleSet))

	var acceptedRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &acceptedRuleSet))
	metadataView, err := loadRuleSetInputView(ctx, k8sClient, &acceptedRuleSet, false)
	require.NoError(t, err)
	fullView, err := loadRuleSetInputView(ctx, k8sClient, &acceptedRuleSet, true)
	require.NoError(t, err)
	cache := newRuleSetInputCache()
	_, cacheHit, err := cache.getOrLoad(ctx, &acceptedRuleSet, metadataView, hash,
		func(context.Context) (ruleSetInputView, bool, error) {
			return fullView, true, nil
		})
	require.NoError(t, err)
	require.False(t, cacheHit)

	counts := &apiReaderOperationCounts{}
	reconciler := &RuleSetReconciler{
		Client: &ruleSetInputTestClient{
			Client:              k8sClient,
			stripRuleSourceSpec: true,
		},
		APIReader:  &countedAPIReader{Reader: k8sClient, counts: counts},
		Scheme:     scheme,
		Recorder:   utils.NewTestRecorder(),
		inputCache: cache,
	}
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	sourceGets, dataGets := counts.inputGets()
	require.Zero(t, sourceGets, "the cached accepted payload should be used for the upgrade check")
	require.Zero(t, dataGets)

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.Equal(t, hash, currentRuleSet.Status.AcceptedContent.ContentHash, "gateway-parity rejection keeps the prior accepted record")
	require.True(t, isConditionCurrent(currentRuleSet.Status.Conditions, conditionDegraded, ruleSetDegradedReasonInvalidRuleSet, currentRuleSet.Generation))
}

func TestRuleSetReconcilerRequeuesWhenRuleSourceMetadataDiffers(t *testing.T) {
	for _, changed := range []string{"annotation", "status"} {
		t.Run(changed, func(t *testing.T) {
			ctx := context.Background()
			namespace := setupTestNamespace(t, ctx)
			source := utils.NewTestRuleSource("skewed-source-"+changed, namespace, testAcceptRuleText)
			source.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
			require.NoError(t, k8sClient.Create(ctx, source))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
			_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
				Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
			require.NoError(t, err)

			var stale wafv1alpha1.RuleSource
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &stale))
			cacheSnapshot := stale.DeepCopy()
			switch changed {
			case "annotation":
				stale.Annotations = nil
				require.NoError(t, k8sClient.Update(ctx, &stale))
			case "status":
				ready := apimeta.FindStatusCondition(stale.Status.Conditions, conditionReady)
				require.NotNil(t, ready)
				ready.Reason = "StatusOnlyUpdate"
				require.NoError(t, k8sClient.Status().Update(ctx, &stale))
			}

			ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      "skewed-input-" + changed,
				Namespace: namespace,
				Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
			})
			require.NoError(t, k8sClient.Create(ctx, ruleSet))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

			cacheClient := &staleRuleSourceCacheClient{
				Client:      k8sClient,
				sourceKey:   client.ObjectKeyFromObject(source),
				staleSource: cacheSnapshot,
			}
			reconciler := &RuleSetReconciler{
				Client:    cacheClient,
				APIReader: k8sClient,
				Scheme:    scheme,
				Recorder:  utils.NewTestRecorder(),
			}
			reconciler.inputRetries.jitter = func(time.Duration) time.Duration {
				return -100 * time.Millisecond
			}
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
			require.NoError(t, err)
			require.Equal(t, 900*time.Millisecond, result.RequeueAfter,
				"the actual skew retry must use jitter rather than the 3s validation wait")
			require.NotEqual(t, ruleSourceValidationRequeue, result.RequeueAfter)
			require.Equal(t, 1, cacheClient.sourceGets)
			reconciler.inputRetries.mu.Lock()
			_, retrying := reconciler.inputRetries.states[client.ObjectKeyFromObject(ruleSet)]
			reconciler.inputRetries.mu.Unlock()
			require.True(t, retrying, "an input-skew retry must retain its backoff state")

			var currentRuleSet wafv1alpha1.RuleSet
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
			require.Nil(t, currentRuleSet.Status.AcceptedContent, "inconsistent views must never be accepted")

			result, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
			require.NoError(t, err)
			require.Equal(t, ruleSourceValidationRequeue, result.RequeueAfter,
				"once the cache catches up, a still-pending source must remain behind the validation gate")
			reconciler.inputRetries.mu.Lock()
			_, retrying = reconciler.inputRetries.states[client.ObjectKeyFromObject(ruleSet)]
			reconciler.inputRetries.mu.Unlock()
			require.False(t, retrying, "the exact RuleSource validation wait must clear skew backoff")
		})
	}
}

func TestRuleSetReconcilerRequeuesWhenAcceptedStatusLagsCache(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("status-lag-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-lag-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	reconciler := &RuleSetReconciler{
		Client:     k8sClient,
		APIReader:  k8sClient,
		Scheme:     scheme,
		Recorder:   utils.NewTestRecorder(),
		inputCache: newRuleSetInputCache(),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)}
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	var oldRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, request.NamespacedName, &oldRuleSet))
	require.NotNil(t, oldRuleSet.Status.AcceptedContent)
	oldHash := oldRuleSet.Status.AcceptedContent.ContentHash

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), source))
	source.Spec.Rules += "\nSecRule ARGS \"@contains status-lag\" \"id:2,phase:1,deny\""
	require.NoError(t, k8sClient.Update(ctx, source))
	_, err = (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, request.NamespacedName, &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent)
	currentHash := currentRuleSet.Status.AcceptedContent.ContentHash
	require.NotEqual(t, oldHash, currentHash)
	staleClient := &staleRuleSetCacheClient{
		Client:       k8sClient,
		ruleSetKey:   request.NamespacedName,
		staleRuleSet: oldRuleSet,
	}
	reconciler.Client = staleClient

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"RuleSet status-only updates are filtered by the primary watch")

	// No other write or event occurs; the retry sees the current accepted
	// record and returns without replacing it.
	staleClient.staleRuleSet = *currentRuleSet.DeepCopy()
	result, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	var recovered wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, request.NamespacedName, &recovered))
	require.Equal(t, currentHash, recovered.Status.AcceptedContent.ContentHash)
}

func TestRuleSetDoesNotAcceptCachedRuleDataAfterLiveDeletion(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("deleted-live-data-source", namespace, testAcceptRuleText)
	data := utils.NewTestRuleData("deleted-live-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, source))
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	var staleData wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &staleData))
	require.NoError(t, k8sClient.Delete(ctx, data))
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "deleted-live-data-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	cacheClient := &staleRuleDataCacheClient{
		Client:    k8sClient,
		dataKey:   client.ObjectKeyFromObject(data),
		staleData: staleData.DeepCopy(),
	}
	reconciler := &RuleSetReconciler{
		Client:    cacheClient,
		APIReader: k8sClient,
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err, "a live NotFound is a stable wait state")
	require.Equal(t, 1, cacheClient.dataGets)

	var missingData wafv1alpha1.RuleData
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &missingData)))
	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.Nil(t, currentRuleSet.Status.AcceptedContent)
	require.True(t, isConditionCurrent(currentRuleSet.Status.Conditions, conditionDegraded, "RuleDataNotFound", currentRuleSet.Generation))
}

func TestRuleSetReconcilerDoesNotRequeueForRuleDataReadyStatusSkew(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("skewed-data-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	data := utils.NewTestRuleData("skewed-data", namespace, map[string]string{"data.txt": "value\n"})
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, data) })
	data.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: data.Generation,
		Reason:             "Loaded",
		LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, data))
	var staleData wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &staleData))
	cacheSnapshot := staleData.DeepCopy()
	ready := apimeta.FindStatusCondition(staleData.Status.Conditions, conditionReady)
	require.NotNil(t, ready)
	ready.Reason = "StatusOnlyUpdate"
	require.NoError(t, k8sClient.Status().Update(ctx, &staleData))

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "skewed-data-input",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	cacheClient := &staleRuleDataCacheClient{
		Client:    k8sClient,
		dataKey:   client.ObjectKeyFromObject(data),
		staleData: cacheSnapshot,
	}
	reconciler := &RuleSetReconciler{
		Client:    cacheClient,
		APIReader: k8sClient,
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter, "RuleData Ready is written by the RuleSet controller and does not gate accepted content")
	require.GreaterOrEqual(t, cacheClient.dataGets, 2)

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent, "a non-gating RuleData Ready change must not block content acceptance")
	var currentData wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(data), &currentData))
	require.True(t, isConditionCurrent(currentData.Status.Conditions, conditionReady, "Loaded", currentData.Generation))
}

func TestRuleSetReadyPatchDoesNotSelfRequeueAgainstAsyncInformer(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("async-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	data := utils.NewTestRuleData("async-data", namespace, map[string]string{"rules.data": "blocked.example\n"})
	require.NoError(t, k8sClient.Create(ctx, data))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, data) })
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "async-data-ready",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
		Data:      []wafv1alpha1.DataReference{{Name: data.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	cacheReader := k8sClient.(*indexedTestClient).reader
	waitForCachedObject(t, cacheReader, client.ObjectKeyFromObject(source), &wafv1alpha1.RuleSource{},
		func(obj client.Object) bool {
			current := obj.(*wafv1alpha1.RuleSource)
			return ruleSourceValidatedForGeneration(current.Status.Conditions, current.Generation, false)
		})
	waitForCachedObject(t, cacheReader, client.ObjectKeyFromObject(data), &wafv1alpha1.RuleData{})
	waitForCachedObject(t, cacheReader, client.ObjectKeyFromObject(ruleSet), &wafv1alpha1.RuleSet{})

	var staleData wafv1alpha1.RuleData
	require.NoError(t, cacheReader.Get(ctx, client.ObjectKeyFromObject(data), &staleData))
	apiCounts := &apiReaderOperationCounts{}
	reconciler := &RuleSetReconciler{
		Client: &cachedGetTestClient{
			Client:       k8sClient,
			reader:       cacheReader,
			staleDataKey: client.ObjectKeyFromObject(data),
			staleData:    staleData.DeepCopy(),
		},
		APIReader: &countedAPIReader{Reader: k8sClient, counts: apiCounts},
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)}
	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter, "patching RuleData Ready must not look like an input edit")
	sourceGets, dataGets := apiCounts.inputGets()
	require.EqualValues(t, 1, sourceGets)
	require.EqualValues(t, 1, dataGets)

	waitForCachedObject(t, cacheReader, client.ObjectKeyFromObject(data), &wafv1alpha1.RuleData{},
		func(obj client.Object) bool {
			current := obj.(*wafv1alpha1.RuleData)
			return isConditionCurrent(current.Status.Conditions, conditionReady, "Loaded", current.Generation)
		})
	var loadedData wafv1alpha1.RuleData
	require.NoError(t, cacheReader.Get(ctx, client.ObjectKeyFromObject(data), &loadedData))
	require.False(t, ruleDataWatchPredicate().Update(event.UpdateEvent{
		ObjectOld: &staleData,
		ObjectNew: &loadedData,
	}), "the RuleSet's own Ready=Loaded status write must not trigger duplicate full input reads")
	sourceGets, dataGets = apiCounts.inputGets()
	require.EqualValues(t, 1, sourceGets, "suppressing the self-event avoids a second RuleSource payload GET")
	require.EqualValues(t, 1, dataGets, "suppressing the self-event avoids a second RuleData payload GET")

	// Wait for RuleSet acceptance in the informer, while the client wrapper
	// deliberately keeps serving the pre-patch RuleData Ready condition.
	waitForCachedObject(t, cacheReader, client.ObjectKeyFromObject(ruleSet), &wafv1alpha1.RuleSet{},
		func(obj client.Object) bool {
			return obj.(*wafv1alpha1.RuleSet).Status.AcceptedContent != nil
		})
	result, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter, "a stale informer Ready condition is non-gating on the accepted path")
	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent)
}

func TestRuleSetReconcilerDoesNotBypassInvalidSourceStatusWithPrunedRules(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("invalid-pruned-source", namespace,
		`SecRule REMOTE_ADDR "@rbl sbl.spamhaus.org" "id:1,phase:1,deny"`)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "invalid-pruned-ruleset",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })

	reconciler := &RuleSetReconciler{
		Client: &ruleSetInputTestClient{
			Client:              k8sClient,
			stripRuleSourceSpec: true,
		},
		APIReader: k8sClient,
		Scheme:    scheme,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ruleSet)})
	require.NoError(t, err)
	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &currentRuleSet))
	require.Nil(t, currentRuleSet.Status.AcceptedContent)
	require.True(t, isConditionCurrent(currentRuleSet.Status.Conditions, conditionDegraded, "ReferencedRuleSourceInvalid", currentRuleSet.Generation))
}

func TestPublicationReconcilerRetainsSnapshotOnCachedLiveInputMismatch(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	publication := newPublicationReconciler(t)
	publication.inputCache = newRuleSetInputCache()
	_, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	before, found := publication.Store.Get(request.NamespacedName.String())
	require.True(t, found)

	var staleSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &staleSource))
	var updated wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &updated))
	originalRules := updated.Spec.Rules
	updated.Spec.Rules += "\nSecRule ARGS \"@contains temporary\" \"id:3,phase:2,deny\""
	require.NoError(t, k8sClient.Update(fixture.ctx, &updated))
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(&updated), &updated))
	updated.Spec.Rules = originalRules
	require.NoError(t, k8sClient.Update(fixture.ctx, &updated))
	require.Greater(t, updated.Generation, staleSource.Generation)

	publication.clearState(request.NamespacedName)
	apiCounts := &apiReaderOperationCounts{}
	publication.APIReader = &countedAPIReader{Reader: k8sClient, counts: apiCounts}
	skewed := &skewedRuleSourceClient{
		Client:      k8sClient,
		sourceKey:   client.ObjectKeyFromObject(&staleSource),
		staleSource: staleSource.DeepCopy(),
	}
	publication.Client = skewed
	result, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter)
	require.Equal(t, 2, skewed.sourceGets, "a cache hit still performs the final informer-state race check")
	apiSourceGets, apiDataGets := apiCounts.inputGets()
	require.Zero(t, apiSourceGets, "a cache hit does not reread payloads before the final informer-state check")
	require.Zero(t, apiDataGets)

	after, found := publication.Store.Get(request.NamespacedName.String())
	require.True(t, found)
	require.Equal(t, before.Version, after.Version, "an inconsistent live read must not replace the accepted snapshot")
	state := publication.states[request.NamespacedName]
	require.NotNil(t, state)
	require.False(t, state.mismatchSince.IsZero())
	require.False(t, state.inputSkewSince.IsZero())
}

func TestPublicationReconcilerDirectInputReadErrorsRemainTransient(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	publication := newPublicationReconciler(t)
	publication.inputCache = newRuleSetInputCache()
	publication.APIReader = &failingRuleInputReader{
		Reader:  k8sClient,
		dataErr: errors.New("injected direct RuleData failure"),
	}

	_, err := publication.Reconcile(fixture.ctx, request)
	require.ErrorContains(t, err, "injected direct RuleData failure")
	_, found := publication.Store.Get(request.NamespacedName.String())
	require.False(t, found, "a failed full-content read must not create a snapshot")
	require.Empty(t, publication.states, "a failed cold read must not create coalescing state")
}

func TestPublicationReconcilerSharesVerifiedInputsAcrossEngines(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	publication := newPublicationReconciler(t)
	apiCounts := &apiReaderOperationCounts{}
	publication.APIReader = &countedAPIReader{Reader: k8sClient, counts: apiCounts}
	publication.inputCache = newRuleSetInputCache()

	firstRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	_, err := publication.Reconcile(fixture.ctx, firstRequest)
	require.NoError(t, err)
	sourceGets, dataGets := apiCounts.inputGets()
	require.EqualValues(t, 1, sourceGets)
	require.EqualValues(t, 1, dataGets)
	ruleSetGets, engineGets := apiCounts.acceptanceGets()
	require.EqualValues(t, 1, ruleSetGets, "cold publication needs only its final authoritative RuleSet check")
	require.EqualValues(t, 1, engineGets, "cold publication keeps its final authoritative Engine check")

	inputs, err := loadRuleSetInputs(fixture.ctx, k8sClient, fixture.ruleSet)
	require.NoError(t, err)
	content, err := assemble.Assemble(inputs)
	require.NoError(t, err)
	secondEngine := createPublicationEngine(
		t,
		fixture.ctx,
		fixture.engine.Namespace,
		"noop-engine-shared",
		fixture.ruleSet.Name,
		fixture.gateway.Name,
	)
	accepted := acceptedConfigurationFor(t, secondEngine, fixture.ruleSet, content, nil)
	writeAcceptedConfiguration(t, fixture.ctx, secondEngine, accepted)

	secondRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secondEngine)}
	_, err = publication.Reconcile(fixture.ctx, secondRequest)
	require.NoError(t, err)
	sourceGets, dataGets = apiCounts.inputGets()
	require.EqualValues(t, 1, sourceGets, "the second Engine must reuse its replica's verified RuleSet inputs")
	require.EqualValues(t, 1, dataGets)
	ruleSetGets, engineGets = apiCounts.acceptanceGets()
	require.EqualValues(t, 2, ruleSetGets, "each Engine keeps one final authoritative RuleSet check")
	require.EqualValues(t, 2, engineGets, "each Engine keeps one final authoritative Engine check")
	snapshot, found := publication.Store.Get(secondRequest.NamespacedName.String())
	require.True(t, found)
	require.Equal(t, secondEngine.UID, snapshot.EngineUID)
	require.Equal(t, accepted.Version, snapshot.Version)
}

func TestSharedRuleSetInputCacheDoesNotStoreAcrossInformerLag(t *testing.T) {
	ctx := context.Background()
	namespace := setupTestNamespace(t, ctx)
	source := utils.NewTestRuleSource("lagging-source", namespace, testAcceptRuleText)
	require.NoError(t, k8sClient.Create(ctx, source))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, source) })
	_, err := (&RuleSourceReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: utils.NewTestRecorder()}).
		Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	require.NoError(t, err)
	var staleSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &staleSource))

	var updated wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &updated))
	updated.Spec.Rules += "\nSecRule ARGS \"@contains concurrent-update\" \"id:99,phase:2,deny\""
	require.NoError(t, k8sClient.Update(ctx, &updated))

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "cache-lag",
		Namespace: namespace,
		Sources:   []wafv1alpha1.SourceReference{{Name: source.Name}},
	})
	require.NoError(t, k8sClient.Create(ctx, ruleSet))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ruleSet) })
	var storedRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(ruleSet), &storedRuleSet))

	staleCache := &staleRuleSourceCacheClient{
		Client:      k8sClient,
		sourceKey:   client.ObjectKeyFromObject(source),
		staleSource: staleSource.DeepCopy(),
	}
	cachedView, err := loadRuleSetInputView(ctx, staleCache, &storedRuleSet, false)
	require.NoError(t, err)
	cache := newRuleSetInputCache()
	_, cacheHit, err := loadConsistentRuleSetInputView(
		ctx,
		k8sClient,
		&storedRuleSet,
		cachedView,
		cacheTestAcceptedHash,
		cache,
	)
	require.ErrorIs(t, err, errRuleSetInputsChanged)
	require.False(t, cacheHit)
	entries, retainedBytes, _ := cache.stats()
	require.Zero(t, entries, "mismatched cached/live identities must never seed reusable payload")
	require.Zero(t, retainedBytes)
}

func TestOldEnginePublicationDoesNotEvictCurrentRuleSetInputs(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	cache := newRuleSetInputCache()
	prunedClient := &ruleSetInputTestClient{
		Client:              k8sClient,
		stripRuleSourceSpec: true,
		stripRuleDataSpec:   true,
	}
	registry := prometheus.NewRegistry()
	ruleSetMetrics, err := NewCorazaMetrics(registry)
	require.NoError(t, err)
	ruleSetReconciler := &RuleSetReconciler{
		Client:     prunedClient,
		APIReader:  k8sClient,
		Scheme:     scheme,
		Recorder:   utils.NewTestRecorder(),
		Metrics:    ruleSetMetrics,
		inputCache: cache,
	}
	ruleSetRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.ruleSet)}

	var source wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &source))
	source.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
	require.NoError(t, k8sClient.Update(fixture.ctx, &source))
	sourceReconciler := &RuleSourceReconciler{
		Client:    prunedClient,
		APIReader: k8sClient,
		Recorder:  utils.NewTestRecorder(),
	}
	_, err = sourceReconciler.Reconcile(
		fixture.ctx,
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&source)},
	)
	require.NoError(t, err)
	_, err = ruleSetReconciler.Reconcile(fixture.ctx, ruleSetRequest)
	require.NoError(t, err)

	publication := newPublicationReconciler(t)
	publication.Client = prunedClient
	publication.inputCache = cache
	apiCounts := &apiReaderOperationCounts{}
	publication.APIReader = &countedAPIReader{Reader: k8sClient, counts: apiCounts}
	engineRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	_, err = publication.Reconcile(fixture.ctx, engineRequest)
	require.NoError(t, err)
	before, found := publication.Store.Get(engineRequest.NamespacedName.String())
	require.True(t, found)
	var oldEngine wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, engineRequest.NamespacedName, &oldEngine))
	require.NotNil(t, oldEngine.Status)
	require.NotNil(t, oldEngine.Status.AcceptedConfiguration)
	oldEngineHash := oldEngine.Status.AcceptedConfiguration.RuleSetContentHash

	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(&source), &source))
	source.Spec.Rules += "\nSecRule ARGS \"@contains current-generation\" \"id:3,phase:2,deny,status:403\""
	require.NoError(t, k8sClient.Update(fixture.ctx, &source))
	_, err = sourceReconciler.Reconcile(
		fixture.ctx,
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&source)},
	)
	require.NoError(t, err)
	_, err = ruleSetReconciler.Reconcile(fixture.ctx, ruleSetRequest)
	require.NoError(t, err)

	var currentRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.ruleSet), &currentRuleSet))
	require.NotNil(t, currentRuleSet.Status.AcceptedContent)
	currentHash := currentRuleSet.Status.AcceptedContent.ContentHash
	require.NotEqual(t, oldEngineHash, currentHash)
	var currentEngine wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, engineRequest.NamespacedName, &currentEngine))
	require.Equal(t, oldEngineHash, currentEngine.Status.AcceptedConfiguration.RuleSetContentHash,
		"the Engine still holds its prior accepted record")

	apiCounts.reset()
	result, err := publication.Reconcile(fixture.ctx, engineRequest)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	sourceGets, dataGets := apiCounts.inputGets()
	require.EqualValues(t, 1, sourceGets, "the lagging Engine record requires one verified live input read")
	require.EqualValues(t, 1, dataGets)
	after, found := publication.Store.Get(engineRequest.NamespacedName.String())
	require.True(t, found)
	require.Equal(t, before.Version, after.Version, "the prior snapshot remains while the Engine is behind")

	metadataView, err := loadRuleSetInputView(fixture.ctx, prunedClient, &currentRuleSet, false)
	require.NoError(t, err)
	apiCounts.reset()
	_, hit, err := loadConsistentRuleSetInputView(
		fixture.ctx,
		&countedAPIReader{Reader: k8sClient, counts: apiCounts},
		&currentRuleSet,
		metadataView,
		currentHash,
		cache,
	)
	require.NoError(t, err)
	require.True(t, hit, "the stale Engine's publication must not evict the current RuleSet's accepted inputs")
	sourceGets, dataGets = apiCounts.inputGets()
	require.Zero(t, sourceGets)
	require.Zero(t, dataGets)
}

func TestPublicationReconcilerRequeuesOnRuleSetAcceptanceSkew(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	publication := newPublicationReconciler(t)
	publication.inputCache = newRuleSetInputCache()
	_, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	before, found := publication.Store.Get(request.NamespacedName.String())
	require.True(t, found)

	var staleRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.ruleSet), &staleRuleSet))
	var liveRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.ruleSet), &liveRuleSet))
	require.NotNil(t, liveRuleSet.Status.AcceptedContent)
	liveRuleSet.Status.AcceptedContent.ObservedGeneration = liveRuleSet.Generation + 1
	require.NoError(t, k8sClient.Status().Update(fixture.ctx, &liveRuleSet))

	publication.clearState(request.NamespacedName)
	apiCounts := &apiReaderOperationCounts{}
	publication.APIReader = &countedAPIReader{Reader: k8sClient, counts: apiCounts}
	publication.Client = &staleRuleSetCacheClient{
		Client:       k8sClient,
		ruleSetKey:   client.ObjectKeyFromObject(fixture.ruleSet),
		staleRuleSet: staleRuleSet,
	}
	result, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter)
	apiSourceGets, apiDataGets := apiCounts.inputGets()
	require.Zero(t, apiSourceGets, "RuleSet acceptance skew is detected before full input reads")
	require.Zero(t, apiDataGets)

	after, found := publication.Store.Get(request.NamespacedName.String())
	require.True(t, found)
	require.Equal(t, before.Version, after.Version, "a stale RuleSet status must keep the accepted snapshot")
}

func TestPublicationInputSkewRetryRestartsAfterLongHashMismatch(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	publication := newPublicationReconciler(t)
	publication.inputCache = newRuleSetInputCache()
	_, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	before, found := publication.Store.Get(request.NamespacedName.String())
	require.True(t, found)

	originalRules := fixture.source.Spec.Rules
	var source wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &source))
	source.Spec.Rules += "\nSecRule ARGS \"@contains temporary-hash-mismatch\" \"id:91,phase:2,deny\""
	require.NoError(t, k8sClient.Update(fixture.ctx, &source))

	result, err := publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter, "an accepted-content hash mismatch waits for input changes")
	state := publication.states[request.NamespacedName]
	require.NotNil(t, state)
	require.NotZero(t, state.mismatchSince)
	requireSnapshotUnchanged(t, publication, request, before)

	oldMismatchSince := time.Now().Add(-10 * time.Minute)
	publication.mu.Lock()
	state.mismatchSince = oldMismatchSince
	publication.mu.Unlock()

	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &source))
	source.Spec.Rules = originalRules
	require.NoError(t, k8sClient.Update(fixture.ctx, &source))
	var staleSource wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &staleSource))
	staleSource = *staleSource.DeepCopy()
	source.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: source.Generation,
		Reason:             "ExternalStatus",
		LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, k8sClient.Status().Update(fixture.ctx, &source))

	publication.Client = &staleRuleSourceCacheClient{
		Client:      k8sClient,
		sourceKey:   client.ObjectKeyFromObject(fixture.source),
		staleSource: &staleSource,
	}
	result, err = publication.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"the first new informer skew must not inherit the old hash mismatch's backoff")
	requireSnapshotUnchanged(t, publication, request, before)
	publication.mu.Lock()
	mismatchSince := state.mismatchSince
	inputSkewSince := state.inputSkewSince
	publication.mu.Unlock()
	require.Equal(t, oldMismatchSince, mismatchSince, "the publication lag metric keeps its original age")
	require.False(t, inputSkewSince.IsZero(), "the skew retry has its own start time")
	require.Less(t, time.Since(inputSkewSince), time.Minute)
}

func TestEngineReconcilerRejectsOlderLiveInputView(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	fixture.reconciler.inputCache = newRuleSetInputCache()
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	var before wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &before))
	filterBefore := requireEnvoyFilterExists(t, fixture.ctx, fixture.engine.Name, fixture.engine.Namespace)

	var stale wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &stale))
	var current wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.source), &current))
	current.Spec.Rules += "\nSecRule ARGS \"@contains newer-cache\" \"id:7,phase:2,deny\""
	require.NoError(t, k8sClient.Update(fixture.ctx, &current))

	fixture.reconciler.APIReader = &staleRuleSourceAPIReader{
		Reader:      k8sClient,
		sourceKey:   client.ObjectKeyFromObject(&stale),
		staleSource: stale,
	}
	result, err := fixture.reconciler.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"an input read that predates RuleSet re-acceptance must retry without relying on the RuleSet watch")

	var after wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &after))
	require.Equal(t, before.Status.AcceptedConfiguration, after.Status.AcceptedConfiguration)
	filterAfter := requireEnvoyFilterExists(t, fixture.ctx, fixture.engine.Name, fixture.engine.Namespace)
	require.Equal(t,
		filterBefore.GetAnnotations()["waf.k8s.coraza.io/configuration-version"],
		filterAfter.GetAnnotations()["waf.k8s.coraza.io/configuration-version"],
	)
}

func TestEngineReconcilerRechecksRuleSetAcceptanceAfterLiveContentRead(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	fixture.reconciler.inputCache = newRuleSetInputCache()
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	var before wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &before))

	var staleRuleSet wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.ruleSet), &staleRuleSet))
	ruleSetKey := client.ObjectKeyFromObject(fixture.ruleSet)
	fixture.reconciler.Client = &staleRuleSetCacheClient{
		Client:       k8sClient,
		ruleSetKey:   ruleSetKey,
		staleRuleSet: staleRuleSet,
	}
	reader := &degradeRuleSetAfterSourceReadAPIReader{
		Client:     k8sClient,
		sourceKey:  client.ObjectKeyFromObject(fixture.source),
		ruleSetKey: ruleSetKey,
	}
	fixture.reconciler.APIReader = reader
	fixture.reconciler.renderCache.delete(request.NamespacedName)

	result, err := fixture.reconciler.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"a final status race must not accept the stale RuleSet view")
	require.True(t, reader.mutated, "the RuleSet status must change after the initial live input read")
	var after wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &after))
	require.Equal(t, before.Status.AcceptedConfiguration, after.Status.AcceptedConfiguration,
		"changed live RuleSet acceptance must not be accepted by a stale cache view")
}

func TestEngineReconcilerRechecksCachedIdentityAfterLiveContentRead(t *testing.T) {
	fixture := newEngineNoopFixture(t, false)
	fixture.reconciler.inputCache = newRuleSetInputCache()
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fixture.engine)}
	var before wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &before))

	reader := &mutateRuleSourceAfterGetReader{
		Client:    k8sClient,
		sourceKey: client.ObjectKeyFromObject(fixture.source),
		newRules: fixture.source.Spec.Rules +
			"\nSecRule ARGS \"@contains changed-during-read\" \"id:8,phase:2,deny\"",
	}
	fixture.reconciler.renderCache.delete(request.NamespacedName)
	fixture.reconciler.APIReader = reader
	result, err := fixture.reconciler.Reconcile(fixture.ctx, request)
	require.NoError(t, err)
	requireInputConsistencyRetryWithin(t, result.RequeueAfter,
		"the Engine does not watch RuleSource changes discovered during its live read")
	require.True(t, reader.mutated)

	var after wafv1alpha1.Engine
	require.NoError(t, k8sClient.Get(fixture.ctx, request.NamespacedName, &after))
	require.Equal(t, before.Status.AcceptedConfiguration, after.Status.AcceptedConfiguration,
		"a source update during live content reads must not replace the accepted configuration")
}

type staleRuleSourceCacheClient struct {
	client.Client
	sourceKey   types.NamespacedName
	staleSource *wafv1alpha1.RuleSource
	sourceGets  int
}

type cachedGetTestClient struct {
	client.Client
	reader       client.Reader
	staleDataKey types.NamespacedName
	staleData    *wafv1alpha1.RuleData
}

func (c *cachedGetTestClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.staleData != nil && key == c.staleDataKey {
		*obj.(*wafv1alpha1.RuleData) = *c.staleData.DeepCopy()
		return nil
	}
	return c.reader.Get(ctx, key, obj, opts...)
}

type staleRuleDataCacheClient struct {
	client.Client
	dataKey   types.NamespacedName
	staleData *wafv1alpha1.RuleData
	dataGets  int
}

type staleRuleSetCacheClient struct {
	client.Client
	ruleSetKey   types.NamespacedName
	staleRuleSet wafv1alpha1.RuleSet
}

func (c *staleRuleSetCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == c.ruleSetKey {
		*obj.(*wafv1alpha1.RuleSet) = *c.staleRuleSet.DeepCopy()
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *staleRuleDataCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == c.dataKey {
		c.dataGets++
		if c.dataGets == 1 {
			*obj.(*wafv1alpha1.RuleData) = *c.staleData.DeepCopy()
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type staleRuleSourceAPIReader struct {
	client.Reader
	sourceKey   types.NamespacedName
	staleSource wafv1alpha1.RuleSource
}

func (r *staleRuleSourceAPIReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == r.sourceKey {
		*obj.(*wafv1alpha1.RuleSource) = *r.staleSource.DeepCopy()
		return nil
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

type mutateRuleSourceAfterGetReader struct {
	client.Client
	sourceKey types.NamespacedName
	newRules  string
	mutated   bool
}

type degradeRuleSetAfterSourceReadAPIReader struct {
	client.Client
	sourceKey  types.NamespacedName
	ruleSetKey types.NamespacedName
	mutated    bool
}

func (r *degradeRuleSetAfterSourceReadAPIReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key != r.sourceKey || r.mutated {
		return nil
	}
	var ruleSet wafv1alpha1.RuleSet
	if err := r.Client.Get(ctx, r.ruleSetKey, &ruleSet); err != nil {
		return err
	}
	apimeta.SetStatusCondition(&ruleSet.Status.Conditions, metav1.Condition{
		Type:               conditionDegraded,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: ruleSet.Generation,
		Reason:             ruleSetDegradedReasonInvalidRuleSet,
		Message:            "changed during live input read",
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Client.Status().Update(ctx, &ruleSet); err != nil {
		return err
	}
	r.mutated = true
	return nil
}

func (r *mutateRuleSourceAfterGetReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key != r.sourceKey || r.mutated {
		return nil
	}
	var source wafv1alpha1.RuleSource
	if err := r.Client.Get(ctx, key, &source); err != nil {
		return err
	}
	source.Spec.Rules = r.newRules
	if err := r.Client.Update(ctx, &source); err != nil {
		return err
	}
	r.mutated = true
	return nil
}

type failingRuleInputReader struct {
	client.Reader
	sourceErr error
	dataErr   error
}

func (r *failingRuleInputReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *wafv1alpha1.RuleSource:
		if r.sourceErr != nil {
			return r.sourceErr
		}
	case *wafv1alpha1.RuleData:
		if r.dataErr != nil {
			return r.dataErr
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

type mutateRuleDataStatusAfterGetReader struct {
	client.Client
	dataKey types.NamespacedName
	mutated bool
}

func (r *mutateRuleDataStatusAfterGetReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key != r.dataKey || r.mutated {
		return nil
	}
	var current wafv1alpha1.RuleData
	if err := r.Client.Get(ctx, key, &current); err != nil {
		return err
	}
	current.Status.Conditions = []metav1.Condition{{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: current.Generation,
		Reason:             "ExternalChange",
		LastTransitionTime: metav1.Now(),
	}}
	if err := r.Client.Status().Update(ctx, &current); err != nil {
		return err
	}
	r.mutated = true
	return nil
}

func (c *staleRuleSourceCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == c.sourceKey {
		c.sourceGets++
		if c.sourceGets == 1 {
			*obj.(*wafv1alpha1.RuleSource) = *c.staleSource.DeepCopy()
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
