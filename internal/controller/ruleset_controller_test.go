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
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/ecds/render"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/assemble"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

const (
	testNamespace = "default"
)

// unsupportedRuleID follows the live registry so a CRS re-baseline does not
// require editing these tests.
var unsupportedRuleID = strconv.Itoa(rulesets.AllUnsupportedRuleIDs()[0])

// unsupportedRuleCategory returns the registry category of unsupportedRuleID.
func unsupportedRuleCategory(t *testing.T) string {
	t.Helper()
	found := rulesets.CheckUnsupportedRules(fmt.Sprintf(`SecRule ARGS "@rx x" "id:%s,phase:2,pass"`, unsupportedRuleID))
	require.Len(t, found, 1)
	return found[0].Category
}

func ruleSourceTestReconciler() *RuleSourceReconciler {
	return &RuleSourceReconciler{
		Client:   k8sClient,
		Recorder: utils.NewTestRecorder(),
	}
}

// reconcileRuleSetWithRuleSources runs RuleSourceReconciler for each referenced
// RuleSource whenever the RuleSet requests a requeue waiting on source
// validation, until the RuleSet returns without a requeue interval.
func reconcileRuleSetWithRuleSources(ctx context.Context, t *testing.T, nn types.NamespacedName, rec *RuleSetReconciler) (ctrl.Result, error) {
	rsRec := ruleSourceTestReconciler()
	var last ctrl.Result
	for range 16 {
		var err error
		last, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
		if err != nil {
			return last, err
		}
		if last.RequeueAfter == 0 {
			return last, nil
		}
		var rs wafv1alpha1.RuleSet
		require.NoError(t, k8sClient.Get(ctx, nn, &rs))
		for _, src := range rs.Spec.Sources {
			var chk wafv1alpha1.RuleSource
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: src.Name}, &chk); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				require.NoError(t, err)
			}
			_, err := rsRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rs.Namespace, Name: src.Name}})
			require.NoError(t, err)
		}
	}
	require.FailNow(t, "RuleSet reconciliation did not settle", "namespace=%s name=%s", nn.Namespace, nn.Name)
	return last, fmt.Errorf("did not settle")
}

func TestRuleSetReconciler_ReconcileNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Reconciling non-existent RuleSet")
	reconciler := newTestRuleSetReconciler()
	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "non-existent",
			Namespace: ns,
		},
	})

	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
}

func TestRuleSetReconciler_ReconcileRuleSources(t *testing.T) {
	tests := []struct {
		name          string
		ruleSetName   string
		ruleSources   map[string]string
		expectedRules string
	}{
		{
			name:        "single RuleSource",
			ruleSetName: "single-src-ruleset",
			ruleSources: map[string]string{
				"test-rules": "SecRule REQUEST_URI \"@contains /admin\" \"id:1,deny\"",
			},
			expectedRules: "SecRule REQUEST_URI \"@contains /admin\" \"id:1,deny\"",
		},
		{
			name:        "multiple RuleSources",
			ruleSetName: "multi-src-ruleset",
			ruleSources: map[string]string{
				"rules-1": "SecCollectionTimeout 1",
				"rules-2": "SecCollectionTimeout 2",
				"rules-3": "SecCollectionTimeout 3",
			},
			expectedRules: "SecCollectionTimeout 1\nSecCollectionTimeout 2\nSecCollectionTimeout 3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ns := setupTestNamespace(t, ctx)
			t.Logf("Creating %d RuleSource(s)", len(tt.ruleSources))
			names := make([]string, 0, len(tt.ruleSources))
			for name := range tt.ruleSources {
				names = append(names, name)
			}
			sort.Strings(names)

			t.Logf("Creating RuleSources: %v", names)
			refs := make([]wafv1alpha1.SourceReference, 0, len(names))
			for _, name := range names {
				data := tt.ruleSources[name]
				rs := utils.NewTestRuleSource(name, ns, data)
				createAll(t, ctx, rs)

				refs = append(refs, wafv1alpha1.SourceReference{Name: name})
			}

			t.Log("Creating RuleSet referencing RuleSources")
			ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
				Name:      tt.ruleSetName,
				Namespace: ns,
				Sources:   refs,
			})

			t.Log("Creating RuleSet in Kubernetes")
			createAll(t, ctx, ruleSet)

			t.Logf("Reconciling RuleSet %s", tt.ruleSetName)
			recorder := utils.NewFakeRecorder()
			reconciler := newTestRuleSetReconciler()
			reconciler.Recorder = recorder
			nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
			result, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)

			t.Log("Verifying accepted content matches the assembled rules")
			require.NoError(t, err)
			assert.Equal(t, reconcile.Result{}, result)
			require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
			require.NotNil(t, ruleSet.Status.AcceptedContent)
			assert.Equal(t, ruleSet.Generation, ruleSet.Status.AcceptedContent.ObservedGeneration)
			assert.Equal(t, expectedRuleSetContentHash(t, ctx, nn), ruleSet.Status.AcceptedContent.ContentHash)

			assert.True(t, recorder.HasEvent("Normal", "RulesAccepted"),
				"expected Normal/RulesAccepted event; got: %v", recorder.Events)
		})
	}
}

func TestRuleSetReconciler_MissingRuleSource(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	t.Log("Creating RuleSet referencing non-existent RuleSource")
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "missing-src-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "non-existent"},
		},
	})
	createAll(t, ctx, ruleSet)

	t.Log("Reconciling RuleSet - should requeue due to missing RuleSource")
	recorder := utils.NewFakeRecorder()
	reconciler := newTestRuleSetReconciler()
	reconciler.Recorder = recorder
	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		},
	})

	t.Log("Verifying nothing was accepted due to missing RuleSource")
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result, "Should requeue when RuleSource is not found")
	var got wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, &got))
	assert.Nil(t, got.Status.AcceptedContent)

	assert.True(t, recorder.HasEvent("Warning", "RuleSourceNotFound"),
		"expected Warning/RuleSourceNotFound event; got: %v", recorder.Events)
}

func TestRuleSetReconciler_ValidationRejection(t *testing.T) {
	tests := []struct {
		name          string
		ruleSetName   string
		sources       []wafv1alpha1.SourceReference
		expectedError string
	}{
		{
			name:          "no sources specified",
			ruleSetName:   "no-sources-ruleset",
			sources:       []wafv1alpha1.SourceReference{},
			expectedError: "spec.sources: Required value",
		},
		{
			name:        "too many sources",
			ruleSetName: "too-many-sources-ruleset",
			sources: func() []wafv1alpha1.SourceReference {
				sources := make([]wafv1alpha1.SourceReference, 257)
				for i := range sources {
					sources[i] = wafv1alpha1.SourceReference{Name: "test"}
				}
				return sources
			}(),
			expectedError: "spec.sources: Too many",
		},
		{
			name:        "empty source name",
			ruleSetName: "empty-name-ruleset",
			sources: []wafv1alpha1.SourceReference{
				{Name: ""},
			},
			expectedError: "spec.sources[0].name: Required value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ns := setupTestNamespace(t, ctx)

			t.Logf("Attempting to create RuleSet with invalid configuration: %s", tt.name)
			ruleSet := &wafv1alpha1.RuleSet{}
			ruleSet.Name = tt.ruleSetName
			ruleSet.Namespace = ns
			ruleSet.Spec.Sources = tt.sources
			err := k8sClient.Create(ctx, ruleSet)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectedError)
		})
	}
}

func TestRuleSetReconciler_UpdatesAcceptedContent(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Log("Creating RuleSource with initial rules")
	rs := utils.NewTestRuleSource("update-rules", ns, "SecDefaultAction \"phase:1,log,auditlog,pass\"")
	createAll(t, ctx, rs)

	t.Log("Creating RuleSet referencing RuleSource")
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "update-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "update-rules"},
		},
	})
	createAll(t, ctx, ruleSet)

	t.Log("Performing initial reconciliation to accept content")
	reconciler := newTestRuleSetReconciler()
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	t.Log("Updating RuleSource with new rules")
	require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
	require.NotNil(t, ruleSet.Status.AcceptedContent)
	before := *ruleSet.Status.AcceptedContent

	var updatedRS wafv1alpha1.RuleSource
	err = k8sClient.Get(ctx, types.NamespacedName{Name: "update-rules", Namespace: ns}, &updatedRS)
	require.NoError(t, err)
	updatedRS.Spec.Rules = "SecDefaultAction \"phase:2,log,auditlog,pass\""
	err = k8sClient.Update(ctx, &updatedRS)
	require.NoError(t, err)

	t.Log("Reconciling after RuleSource update to refresh accepted content")
	_, err = reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	t.Log("Verifying accepted content was updated with new rules")
	require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
	require.NotNil(t, ruleSet.Status.AcceptedContent)
	after := *ruleSet.Status.AcceptedContent
	assert.Equal(t, before.ObservedGeneration, after.ObservedGeneration)
	assert.NotEqual(t, before.ContentHash, after.ContentHash, "content hash should change when rules are updated")
	assert.Equal(t, expectedRuleSetContentHash(t, ctx, nn), after.ContentHash)
}

func TestRuleSetReconciler_MissingRuleData(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	ruleSrc := utils.NewTestRuleSource("missing-data-rule", ns, "SecCollectionTimeout 1")
	createAll(t, ctx, ruleSrc)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "missing-data-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "missing-data-rule"},
		},
		Data: []wafv1alpha1.DataReference{
			{Name: "non-existent-data"},
		},
	})
	createAll(t, ctx, ruleSet)

	recorder := utils.NewFakeRecorder()
	reconciler := newTestRuleSetReconciler()
	reconciler.Recorder = recorder
	result, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	var got wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, &got))
	assert.Nil(t, got.Status.AcceptedContent, "nothing should be accepted when RuleData is missing")

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, ruleSet))
	ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "RuleDataNotFound")
	assert.Contains(t, ready.Message, "non-existent-data")

	assert.True(t, recorder.HasEvent("Warning", "RuleDataNotFound"),
		"expected Warning/RuleDataNotFound event; got: %v", recorder.Events)
}

func TestRuleSetReconciler_DataSourcesDuplicateFileKeysLastListedWins(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	dataFirst := utils.NewTestRuleData("dup-data-first", ns, map[string]string{
		"overlap.data": "alpha",
	})
	dataSecond := utils.NewTestRuleData("dup-data-second", ns, map[string]string{
		"overlap.data": "bravo",
	})
	ruleSrc := utils.NewTestRuleSource("dup-rule", ns,
		`SecRule ARGS "@pmFromFile overlap.data" "id:77777,phase:1,pass,nolog"`,
	)

	createAll(t, ctx, dataFirst, dataSecond, ruleSrc)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "dup-key-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "dup-rule"},
		},
		Data: []wafv1alpha1.DataReference{
			{Name: "dup-data-first"},
			{Name: "dup-data-second"},
		},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
	require.NotNil(t, ruleSet.Status.AcceptedContent)

	const dupRule = `SecRule ARGS "@pmFromFile overlap.data" "id:77777,phase:1,pass,nolog"`
	bravoHash, err := render.RuleSetContentHash(assemble.Content{
		Rules:     dupRule,
		DataFiles: map[string][]byte{"overlap.data": []byte("bravo")},
	})
	require.NoError(t, err)
	alphaHash, err := render.RuleSetContentHash(assemble.Content{
		Rules:     dupRule,
		DataFiles: map[string][]byte{"overlap.data": []byte("alpha")},
	})
	require.NoError(t, err)

	assert.Equal(t, bravoHash, ruleSet.Status.AcceptedContent.ContentHash,
		"later-listed RuleData should overwrite the same files map key")
	assert.NotEqual(t, alphaHash, ruleSet.Status.AcceptedContent.ContentHash)
}

func TestRuleSetReconciler_ValidateRules(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	reconciler := newTestRuleSetReconciler()

	ruleSources := []struct {
		name        string
		content     string
		annotations map[string]string
	}{
		{
			name:    "update-rules-src",
			content: "SecDefaultAction \"phase:1,log,auditlog,pass\"",
		},
		{
			name:    "dumb-rule-src",
			content: "SecRule REMOTE_ADDR \".*\" \"id:12345,phase:1,pass,nolog,msg:'Test rule'\"",
		},
		{
			name:    "invalid-rule-src",
			content: "SecDefaultActionXPTO \"THIS IS VERY MUCH INVALID\"",
		},
		{
			name:    "referother-src",
			content: "SecRuleUpdateTargetById 12345 \"REMOTE_ADDR\"",
			// Directive only compiles once rule 12345 exists in the aggregated
			// RuleSet; per-source Coraza validation cannot see other sources.
			annotations: map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"},
		},
		{
			name:    "withdata-src",
			content: "SecRule REQUEST_URI \"@pmFromFile rule1.data\" \"id:55555,phase:1,deny,status:403,msg:'File Match'\"",
		},
	}
	for _, rule := range ruleSources {
		rs := utils.NewTestRuleSource(rule.name, ns, rule.content)
		if rule.annotations != nil {
			rs.Annotations = make(map[string]string, len(rule.annotations))
			for k, v := range rule.annotations {
				rs.Annotations[k] = v
			}
		}
		createAll(t, ctx, rs)
	}

	ruleData := utils.NewTestRuleData("ruledata-src", ns, map[string]string{
		"rule1.data": "something\nanotherthing",
	})
	createAll(t, ctx, ruleData)

	t.Run("single rule should reconcile", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-simple",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "update-rules-src"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation to accept content")

		nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
		_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
		require.NoError(t, err)
	})

	t.Run("ruleset containing invalid rule should fail", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-invalid",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "update-rules-src"},
				{Name: "invalid-rule-src"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation to accept content")
		resource := types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, resource, reconciler)
		require.NoError(t, err)
		err = k8sClient.Get(ctx, resource, ruleSet)
		require.NoError(t, err)
		ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "ReferencedRuleSourceInvalid")
		assert.Contains(t, ready.Message, "invalid-rule-src")
		degraded := requireCondition(t, ruleSet.Status.Conditions, "Degraded", metav1.ConditionTrue, "ReferencedRuleSourceInvalid")
		assert.Contains(t, degraded.Message, "invalid-rule-src")
	})

	t.Run("ruleset referring other rules should pass", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-references",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "update-rules-src"},
				{Name: "dumb-rule-src"},
				{Name: "referother-src"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation")
		resource := types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, resource, reconciler)
		require.NoError(t, err)
		err = k8sClient.Get(ctx, resource, ruleSet)
		require.NoError(t, err)
		ready := apimeta.FindStatusCondition(ruleSet.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)
		assert.Equal(t, "RulesAccepted", ready.Reason)
	})

	t.Run("ruleset using a valid data source should pass", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-validdata",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "withdata-src"},
			},
			Data: []wafv1alpha1.DataReference{
				{Name: "ruledata-src"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation")
		resource := types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, resource, reconciler)
		require.NoError(t, err)
		err = k8sClient.Get(ctx, resource, ruleSet)
		require.NoError(t, err)
		ready := apimeta.FindStatusCondition(ruleSet.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)
		assert.Equal(t, "RulesAccepted", ready.Reason)
	})

	t.Run("ruleset referring missing RuleSource should fail", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-missingsrc",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "dumb-rule-src"},
				{Name: "notvalid"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation")
		resource := types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, resource, reconciler)
		require.NoError(t, err)
		err = k8sClient.Get(ctx, resource, ruleSet)
		require.NoError(t, err)
		ready := apimeta.FindStatusCondition(ruleSet.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, "RuleSourceNotFound", ready.Reason)
		assert.Equal(t, "Referenced RuleSource notvalid does not exist", ready.Message)
	})

	t.Run("ruleset referring @pmFromFile without a Data source should fail", func(t *testing.T) {
		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "ruleset-invaliddata",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "withdata-src"},
			},
		})
		createAll(t, ctx, ruleSet)
		t.Log("Performing initial reconciliation")
		resource := types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, resource, reconciler)
		require.NoError(t, err)
		err = k8sClient.Get(ctx, resource, ruleSet)
		require.NoError(t, err)
		ready := apimeta.FindStatusCondition(ruleSet.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, "InvalidRuleSet", ready.Reason)
		assert.Contains(t, ready.Message, "rule1.data")
	})
}

func TestRuleSetReconciler_UnsupportedRules(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	t.Run("ruleset with unsupported rule should be rejected", func(t *testing.T) {
		t.Log("Creating RuleSource with a rule from the unsupported registry")
		rs := utils.NewTestRuleSource("unsupported-rules-src", ns,
			fmt.Sprintf(`SecRule ARGS "@rx test" "id:%s,phase:2,deny,status:403"`, unsupportedRuleID))
		createAll(t, ctx, rs)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "unsupported-ruleset",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "unsupported-rules-src"},
			},
		})
		createAll(t, ctx, ruleSet)

		recorder := utils.NewFakeRecorder()
		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = recorder

		result, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}, reconciler)

		require.NoError(t, err, "should not return error (non-retriable)")
		assert.Equal(t, reconcile.Result{}, result)

		t.Log("Verifying nothing was accepted")
		var got wafv1alpha1.RuleSet
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, &got))
		assert.Nil(t, got.Status.AcceptedContent, "nothing should be accepted for a rejected ruleset")

		t.Log("Verifying status conditions")
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}, ruleSet))
		ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "UnsupportedRules")
		assert.Contains(t, ready.Message, unsupportedRuleID)
		assert.Contains(t, ready.Message, unsupportedRuleCategory(t))

		requireCondition(t, ruleSet.Status.Conditions, "Degraded", metav1.ConditionTrue, "UnsupportedRules")

		t.Log("Verifying event was recorded")
		assert.True(t, recorder.HasEvent("Warning", "UnsupportedRules"),
			"expected Warning/UnsupportedRules event; got: %v", recorder.Events)
	})

	t.Run("ruleset with only supported rules should succeed", func(t *testing.T) {
		t.Log("Creating RuleSource with only supported rules")
		rs := utils.NewTestRuleSource("supported-rules-src", ns,
			`SecRule REQUEST_URI "@contains /admin" "id:1,phase:1,deny,status:403"`)
		createAll(t, ctx, rs)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "supported-ruleset",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "supported-rules-src"},
			},
		})
		createAll(t, ctx, ruleSet)

		recorder := utils.NewFakeRecorder()
		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = recorder

		result, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}, reconciler)

		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)

		t.Log("Verifying content was accepted")
		nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		require.NotNil(t, ruleSet.Status.AcceptedContent)
		assert.Equal(t, expectedRuleSetContentHash(t, ctx, nn), ruleSet.Status.AcceptedContent.ContentHash)

		t.Log("Verifying Ready status")
		requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionTrue, "RulesAccepted")

		assert.True(t, recorder.HasEvent("Normal", "RulesAccepted"),
			"expected Normal/RulesAccepted event; got: %v", recorder.Events)
	})

	t.Run("ruleset mixing supported and unsupported rules should be rejected", func(t *testing.T) {
		rsSupported := utils.NewTestRuleSource("mix-supported-src", ns,
			`SecRule REQUEST_URI "@contains /test" "id:1,phase:1,pass,nolog"`)
		createAll(t, ctx, rsSupported)

		rsUnsupported := utils.NewTestRuleSource("mix-unsupported-src", ns,
			fmt.Sprintf(`SecRule ARGS "@rx leak" "id:%s,phase:2,deny,status:403"`, unsupportedRuleID))
		createAll(t, ctx, rsUnsupported)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "mixed-ruleset",
			Namespace: ns,
			Sources: []wafv1alpha1.SourceReference{
				{Name: "mix-supported-src"},
				{Name: "mix-unsupported-src"},
			},
		})
		createAll(t, ctx, ruleSet)

		recorder := utils.NewFakeRecorder()
		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = recorder

		result, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}, reconciler)

		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)

		var got wafv1alpha1.RuleSet
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, &got))
		assert.Nil(t, got.Status.AcceptedContent, "nothing should be accepted for a rejected ruleset")

		assert.True(t, recorder.HasEvent("Warning", "UnsupportedRules"),
			"expected Warning/UnsupportedRules event; got: %v", recorder.Events)
	})

	t.Run("previously accepted content is preserved when an update introduces unsupported rules", func(t *testing.T) {
		t.Log("Creating a valid RuleSource and accepting its content")
		const validRule = `SecCollectionTimeout 1`
		rs := utils.NewTestRuleSource("update-to-unsupported-rules-src", ns, validRule)
		createAll(t, ctx, rs)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "update-to-unsupported",
			Namespace: ns,
			Sources:   []wafv1alpha1.SourceReference{{Name: "update-to-unsupported-rules-src"}},
		})
		createAll(t, ctx, ruleSet)

		recorder := utils.NewFakeRecorder()
		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = recorder
		nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
		_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
		require.NoError(t, err)

		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		require.NotNil(t, ruleSet.Status.AcceptedContent)
		accepted := *ruleSet.Status.AcceptedContent

		t.Log("Updating RuleSource to an unsupported rule (simulating a bad update)")
		var updated wafv1alpha1.RuleSource
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, &updated))
		updated.Spec.Rules = fmt.Sprintf(`SecRule ARGS "@rx error" "id:%s,phase:2,deny,status:403"`, unsupportedRuleID)
		require.NoError(t, k8sClient.Update(ctx, &updated))

		result, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)

		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		requireCondition(t, ruleSet.Status.Conditions, conditionDegraded, metav1.ConditionTrue, "UnsupportedRules")

		t.Log("Verifying the previously accepted content is preserved (last-known-good)")
		require.NotNil(t, ruleSet.Status.AcceptedContent)
		assert.Equal(t, accepted, *ruleSet.Status.AcceptedContent)
	})

	t.Run("ruleset with skip annotation should be accepted with unsupported rules listed in status", func(t *testing.T) {
		t.Log("Creating RuleSource with a rule from the unsupported registry")
		unsupportedRule := fmt.Sprintf(`SecRule ARGS "@rx error" "id:%s,phase:2,deny,status:403"`, unsupportedRuleID)
		rs := utils.NewTestRuleSource("skip-annotation-rules-src", ns, unsupportedRule)
		createAll(t, ctx, rs)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "skip-annotation-ruleset",
			Namespace: ns,
			Sources:   []wafv1alpha1.SourceReference{{Name: "skip-annotation-rules-src"}},
		})
		ruleSet.Annotations = map[string]string{
			wafv1alpha1.AnnotationSkipUnsupportedRulesCheck: "true",
		}
		createAll(t, ctx, ruleSet)

		recorder := utils.NewFakeRecorder()
		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = recorder

		result, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{
			Name:      ruleSet.Name,
			Namespace: ruleSet.Namespace,
		}, reconciler)

		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)

		t.Log("Verifying content was accepted despite unsupported rules")
		nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		require.NotNil(t, ruleSet.Status.AcceptedContent)
		assert.Equal(t, expectedRuleSetContentHash(t, ctx, nn), ruleSet.Status.AcceptedContent.ContentHash)

		t.Log("Verifying Ready=True with unsupported rules listed in the message")
		ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionTrue, "RulesAccepted")
		assert.Contains(t, ready.Message, unsupportedRuleID, "ready message should list the detected unsupported rule ID")

		t.Log("Verifying Degraded condition is absent")
		degraded := apimeta.FindStatusCondition(ruleSet.Status.Conditions, "Degraded")
		assert.Nil(t, degraded, "Degraded condition must not be set when annotation overrides")

		t.Log("Verifying Warning/UnsupportedRules event was still emitted")
		assert.True(t, recorder.HasEvent("Warning", "UnsupportedRules"),
			"expected Warning/UnsupportedRules event even with annotation override; got: %v", recorder.Events)
	})

	t.Run("removing skip annotation degrades accepted ruleset with unsupported rules", func(t *testing.T) {
		unsupportedRule := fmt.Sprintf(`SecRule ARGS "@rx error" "id:%s,phase:2,deny,status:403"`, unsupportedRuleID)
		rs := utils.NewTestRuleSource("remove-skip-rules-src", ns, unsupportedRule)
		createAll(t, ctx, rs)

		ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
			Name:      "remove-skip-ruleset",
			Namespace: ns,
			Sources:   []wafv1alpha1.SourceReference{{Name: "remove-skip-rules-src"}},
		})
		ruleSet.Annotations = map[string]string{
			wafv1alpha1.AnnotationSkipUnsupportedRulesCheck: "true",
		}
		createAll(t, ctx, ruleSet)

		reconciler := newTestRuleSetReconciler()
		reconciler.Recorder = utils.NewFakeRecorder()
		nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}

		_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
		require.NoError(t, err)

		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		ready := apimeta.FindStatusCondition(ruleSet.Status.Conditions, conditionReady)
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)

		patch := client.MergeFrom(ruleSet.DeepCopy())
		delete(ruleSet.Annotations, wafv1alpha1.AnnotationSkipUnsupportedRulesCheck)
		require.NoError(t, k8sClient.Patch(ctx, ruleSet, patch))

		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
		require.NoError(t, err)

		require.NoError(t, k8sClient.Get(ctx, nn, ruleSet))
		degraded := requireCondition(t, ruleSet.Status.Conditions, conditionDegraded, metav1.ConditionTrue, "UnsupportedRules",
			"RuleSet must degrade when skip-unsupported annotation is removed")
		assert.Contains(t, degraded.Message, unsupportedRuleID)
	})
}

func TestRuleSetReconciler_DuplicateSourceReferences(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	ruleSrc := utils.NewTestRuleSource("dup-ref-src", ns, "SecCollectionTimeout 1")
	createAll(t, ctx, ruleSrc)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "dup-src-ref-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "dup-ref-src"},
			{Name: "dup-ref-src"},
		},
	})
	createAll(t, ctx, ruleSet)

	recorder := utils.NewFakeRecorder()
	reconciler := newTestRuleSetReconciler()
	reconciler.Recorder = recorder
	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace},
	})
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, ruleSet))
	assert.Nil(t, ruleSet.Status.AcceptedContent, "nothing should be accepted when duplicate sources are detected")
	ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "DuplicateReference")
	assert.Contains(t, ready.Message, "dup-ref-src")

	assert.True(t, recorder.HasEvent("Warning", "DuplicateReference"),
		"expected Warning/DuplicateReference event; got: %v", recorder.Events)
}

func TestRuleSetReconciler_DuplicateDataReferences(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	ruleSrc := utils.NewTestRuleSource("dup-data-ref-src", ns, "SecCollectionTimeout 1")
	createAll(t, ctx, ruleSrc)

	ruleData := utils.NewTestRuleData("dup-data-ref", ns, map[string]string{
		"test.data": "content",
	})
	createAll(t, ctx, ruleData)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "dup-data-ref-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "dup-data-ref-src"},
		},
		Data: []wafv1alpha1.DataReference{
			{Name: "dup-data-ref"},
			{Name: "dup-data-ref"},
		},
	})
	createAll(t, ctx, ruleSet)

	recorder := utils.NewFakeRecorder()
	reconciler := newTestRuleSetReconciler()
	reconciler.Recorder = recorder
	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace},
	})
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, ruleSet))
	assert.Nil(t, ruleSet.Status.AcceptedContent, "nothing should be accepted when duplicate data refs are detected")
	ready := requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "DuplicateReference")
	assert.Contains(t, ready.Message, "dup-data-ref")

	assert.True(t, recorder.HasEvent("Warning", "DuplicateReference"),
		"expected Warning/DuplicateReference event; got: %v", recorder.Events)
}

// ---------------------------------------------------------------------------
// Fragment Status Tests — RuleSource and RuleData status subresources
// ---------------------------------------------------------------------------

func TestRuleSetReconciler_RuleSourceStatusValidated(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	rs := utils.NewTestRuleSource("status-valid-src", ns,
		"SecRule REQUEST_URI \"@contains /test\" \"id:1,phase:1,pass,nolog\"")
	createAll(t, ctx, rs)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-valid-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "status-valid-src"}},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	requireCondition(t, rs.Status.Conditions, "Ready", metav1.ConditionTrue, "Validated")

	degraded := apimeta.FindStatusCondition(rs.Status.Conditions, "Degraded")
	assert.Nil(t, degraded, "Degraded should not be set for valid RuleSource")
}

func TestRuleSetReconciler_RuleSourceStatusInvalidRules(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	validSrc := utils.NewTestRuleSource("status-ok-src", ns, "SecCollectionTimeout 1")
	createAll(t, ctx, validSrc)

	invalidSrc := utils.NewTestRuleSource("status-bad-src", ns,
		"SecDefaultActionXPTO \"INVALID\"")
	createAll(t, ctx, invalidSrc)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-invalid-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "status-ok-src"},
			{Name: "status-bad-src"},
		},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "status-ok-src", Namespace: ns}, validSrc))
	requireCondition(t, validSrc.Status.Conditions, "Ready", metav1.ConditionTrue, "Validated",
		"valid RuleSource should be Ready")

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "status-bad-src", Namespace: ns}, invalidSrc))
	requireCondition(t, invalidSrc.Status.Conditions, "Degraded", metav1.ConditionTrue, "InvalidRules",
		"invalid RuleSource should be Degraded")

	badReady := apimeta.FindStatusCondition(invalidSrc.Status.Conditions, "Ready")
	require.NotNil(t, badReady)
	assert.Equal(t, metav1.ConditionFalse, badReady.Status)
}

func TestRuleSetReconciler_RuleSourceStatusValidationSkipped(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	rs := utils.NewTestRuleSource("status-skip-src", ns, "SecCollectionTimeout 1")
	rs.Annotations = map[string]string{
		wafv1alpha1.AnnotationSkipValidation: "false",
	}
	createAll(t, ctx, rs)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-skip-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "status-skip-src"}},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	requireCondition(t, rs.Status.Conditions, "Ready", metav1.ConditionTrue, "ValidationSkipped",
		"RuleSource with skipped validation should be Ready")
}

func TestRuleSetReconciler_RuleDataStatusLoaded(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	rd := utils.NewTestRuleData("status-data", ns, map[string]string{
		"test.data": "alpha\nbravo",
	})
	createAll(t, ctx, rd)

	rs := utils.NewTestRuleSource("status-data-src", ns,
		`SecRule ARGS "@pmFromFile test.data" "id:99999,phase:1,pass,nolog"`)
	createAll(t, ctx, rs)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-data-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "status-data-src"}},
		Data:      []wafv1alpha1.DataReference{{Name: "status-data"}},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rd.Name, Namespace: rd.Namespace}, rd))
	requireCondition(t, rd.Status.Conditions, "Ready", metav1.ConditionTrue, "Loaded")
}

func TestRuleSetReconciler_RuleSourceStatusRecoversAfterRulesFixed(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	validBuddy := utils.NewTestRuleSource("status-recover-buddy", ns, "SecCollectionTimeout 1")
	createAll(t, ctx, validBuddy)

	rs := utils.NewTestRuleSource("status-recover-src", ns,
		"SecDefaultActionXPTO \"INVALID\"")
	createAll(t, ctx, rs)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-recover-ruleset",
		Namespace: ns,
		Sources: []wafv1alpha1.SourceReference{
			{Name: "status-recover-buddy"},
			{Name: "status-recover-src"},
		},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	degraded := apimeta.FindStatusCondition(rs.Status.Conditions, "Degraded")
	require.NotNil(t, degraded)
	assert.Equal(t, metav1.ConditionTrue, degraded.Status)

	var updated wafv1alpha1.RuleSource
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, &updated))
	updated.Spec.Rules = `SecRule REQUEST_URI "@contains /ok" "id:1,phase:1,pass,nolog"`
	require.NoError(t, k8sClient.Update(ctx, &updated))

	_, err = reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rs.Name, Namespace: rs.Namespace}, rs))
	ready := requireCondition(t, rs.Status.Conditions, "Ready", metav1.ConditionTrue, "Validated")
	assert.Equal(t, rs.Generation, ready.ObservedGeneration)

	degradedAfter := apimeta.FindStatusCondition(rs.Status.Conditions, "Degraded")
	assert.Nil(t, degradedAfter)
}

func TestRuleSetReconciler_RuleDataStatusRefreshesAfterSpecUpdate(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)
	rd := utils.NewTestRuleData("status-data-refresh", ns, map[string]string{
		"refresh.data": "one",
	})
	createAll(t, ctx, rd)

	rs := utils.NewTestRuleSource("status-data-refresh-src", ns,
		`SecRule ARGS "@pmFromFile refresh.data" "id:88888,phase:1,pass,nolog"`)
	createAll(t, ctx, rs)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "status-data-refresh-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "status-data-refresh-src"}},
		Data:      []wafv1alpha1.DataReference{{Name: "status-data-refresh"}},
	})
	createAll(t, ctx, ruleSet)

	reconciler := newTestRuleSetReconciler()
	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rd.Name, Namespace: rd.Namespace}, rd))
	gen1 := rd.Generation
	ready1 := apimeta.FindStatusCondition(rd.Status.Conditions, "Ready")
	require.NotNil(t, ready1)
	assert.Equal(t, gen1, ready1.ObservedGeneration)

	var updatedRD wafv1alpha1.RuleData
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rd.Name, Namespace: rd.Namespace}, &updatedRD))
	updatedRD.Spec.Files["refresh.data"] = "two"
	require.NoError(t, k8sClient.Update(ctx, &updatedRD))

	_, err = reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: rd.Name, Namespace: rd.Namespace}, rd))
	gen2 := rd.Generation
	require.Greater(t, gen2, gen1, "RuleData generation should bump after spec update")
	ready2 := requireCondition(t, rd.Status.Conditions, "Ready", metav1.ConditionTrue, "Loaded")
	assert.Equal(t, gen2, ready2.ObservedGeneration)
}

// -----------------------------------------------------------------------------
// RuleSet reconciler — metrics integration tests
// -----------------------------------------------------------------------------

// TestRuleSetReconciler_MetricsRecordOnSuccess verifies that after a successful
// reconcile the RecordRuleSet path fires and coraza_ruleset_info is set to 1.
func TestRuleSetReconciler_MetricsRecordOnSuccess(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	// Create a RuleSource that the RuleSet references.
	src := utils.NewTestRuleSource("metrics-src", ns,
		`SecRule REQUEST_URI "@contains /m" "id:900,phase:1,pass,nolog"`)
	createAll(t, ctx, src)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "metrics-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "metrics-src"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	// The defer in Reconcile fires RecordRuleSet: info gauge must be 1.
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_ruleset_info"),
		"coraza_ruleset_info must be emitted after successful RuleSet reconcile")
}

// TestRuleSetReconciler_MetricsValidationInvalid verifies that aggregate
// validation failure increments coraza_ruleset_validations_total{outcome="invalid"}.
func TestRuleSetReconciler_MetricsValidationInvalid(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	src := utils.NewTestRuleSource("metrics-invalid-src", ns,
		`SecRule REQUEST_URI "@pmFromFile rule1.data" "id:55555,phase:1,deny,status:403,msg:'File Match'"`)
	createAll(t, ctx, src)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "metrics-invalid-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "metrics-invalid-src"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	_, err := reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, ruleSet))
	requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "InvalidRuleSet")
	assert.Equal(t, float64(1), gatherRuleSetValidationCounter(t, reg, "invalid"))
	assert.Equal(t, float64(0), gatherRuleSetValidationCounter(t, reg, "valid"))
}

// TestRuleSetReconciler_MetricsCorazaAggregateInvalid verifies Coraza parse
// failure in validateAggregatedRules records outcome=invalid, not valid.
func TestRuleSetReconciler_MetricsCorazaAggregateInvalid(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	src := utils.NewTestRuleSource("metrics-coraza-invalid-src", ns,
		`SecDefaultActionXPTO "INVALID"`)
	src.Annotations = map[string]string{wafv1alpha1.AnnotationSkipValidation: "false"}
	createAll(t, ctx, src)

	rsRec := ruleSourceTestReconciler()
	_, err := rsRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: src.Name, Namespace: src.Namespace}})
	require.NoError(t, err)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "metrics-coraza-invalid-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "metrics-coraza-invalid-src"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	_, err = reconcileRuleSetWithRuleSources(ctx, t, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, reconciler)
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}, ruleSet))
	requireCondition(t, ruleSet.Status.Conditions, "Ready", metav1.ConditionFalse, "InvalidRuleSet")
	assert.Equal(t, float64(1), gatherRuleSetValidationCounter(t, reg, "invalid"))
	assert.Equal(t, float64(0), gatherRuleSetValidationCounter(t, reg, "valid"))
}

func TestRuleSetReconciler_MetricsNotIncrementedOnResync(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	src := utils.NewTestRuleSource("metrics-resync-src", ns,
		`SecRule REQUEST_URI "@contains /r" "id:901,phase:1,pass,nolog"`)
	createAll(t, ctx, src)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "metrics-resync-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "metrics-resync-src"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)
	assert.Equal(t, float64(1), gatherRuleSetValidationCounter(t, reg, "valid"))

	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
	require.NoError(t, err)
	assert.Equal(t, float64(1), gatherRuleSetValidationCounter(t, reg, "valid"),
		"second reconcile with unchanged accepted content must not increment validation counter")
}

// TestRuleSetReconciler_MetricsForgetOnNotFound verifies that a not-found
// reconcile calls ForgetRuleSet and removes all series from the registry.
func TestRuleSetReconciler_MetricsForgetOnNotFound(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	m, reg := newTestMetrics(t)

	// Pre-populate the series to simulate a previously-recorded RuleSet.
	m.RecordRuleSet(minimalRuleSet(ns, "rs-metrics-gone", 1, 0))
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_ruleset_info"),
		"pre-condition: info series must exist before reconcile")

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	// Reconcile a resource that does not exist in the cluster.
	_, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "rs-metrics-gone", Namespace: ns},
	})
	require.NoError(t, err)

	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruleset_info"),
		"coraza_ruleset_info must be gone after not-found reconcile")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruleset_condition"),
		"coraza_ruleset_condition must be gone after not-found reconcile")
}

// TestRuleSetReconciler_MetricsSourceDataCountsUpdateOnSpecChange verifies that
// coraza_ruleset_sources and coraza_ruleset_data_files update when the RuleSet
// spec.sources or spec.data counts change between reconciles. This exercises the
// RecordRuleSet path in the reconciler defer for spec mutations.
func TestRuleSetReconciler_MetricsSourceDataCountsUpdateOnSpecChange(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	src := utils.NewTestRuleSource("spec-change-src", ns,
		`SecRule REQUEST_URI "@contains /x" "id:11,phase:1,pass,nolog"`)
	createAll(t, ctx, src)

	rd := utils.NewTestRuleData("spec-change-rd", ns, map[string]string{"x.data": "a"})
	createAll(t, ctx, rd)

	// Initial RuleSet: 1 source, 1 data file.
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "spec-change-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "spec-change-src"}},
		Data:      []wafv1alpha1.DataReference{{Name: "spec-change-rd"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}

	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	gatherCounts := func() (sources, dataFiles float64) {
		gathered, gErr := reg.Gather()
		require.NoError(t, gErr)
		for _, mf := range gathered {
			switch mf.GetName() {
			case "coraza_ruleset_sources":
				for _, metric := range mf.GetMetric() {
					sources = metric.GetGauge().GetValue()
				}
			case "coraza_ruleset_data_files":
				for _, metric := range mf.GetMetric() {
					dataFiles = metric.GetGauge().GetValue()
				}
			}
		}
		return
	}

	sources, dataFiles := gatherCounts()
	assert.Equal(t, float64(1), sources, "initial sources count must be 1")
	assert.Equal(t, float64(1), dataFiles, "initial data_files count must be 1")

	// Remove spec.data from the RuleSet — this requires a spec update.
	var updated wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, nn, &updated))
	updated.Spec.Data = nil
	require.NoError(t, k8sClient.Update(ctx, &updated))

	_, err = reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	sources, dataFiles = gatherCounts()
	assert.Equal(t, float64(1), sources, "sources count must remain 1 after data removal")
	assert.Equal(t, float64(0), dataFiles, "data_files count must drop to 0 after spec.data cleared")
}

// TestRuleSetReconciler_MetricsForgetRuleDataOnSpecRemoval verifies the
// reconciler-level "stale RuleData series cleanup" path (Finding 1): when a
// RuleData is removed from spec.data, the reconciler's defer block calls
// ForgetRuleData so the coraza_ruledata_info series disappears.
func TestRuleSetReconciler_MetricsForgetRuleDataOnSpecRemoval(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	// Use a rule that references the data file only while the RuleData is in
	// spec.data. When we remove it from spec.data we also change the rule so
	// the RuleSet can still reconcile successfully.
	srcWithData := utils.NewTestRuleSource("forget-rd-src-data", ns,
		`SecRule ARGS "@pmFromFile forget-rd.data" "id:33,phase:1,pass,nolog"`)
	createAll(t, ctx, srcWithData)

	srcNoData := utils.NewTestRuleSource("forget-rd-src-nodata", ns,
		`SecCollectionTimeout 1`)
	createAll(t, ctx, srcNoData)

	rd := utils.NewTestRuleData("forget-rd", ns, map[string]string{"forget-rd.data": "alpha"})
	createAll(t, ctx, rd)

	// Initial: RuleSet references the RuleData and the rule that uses it.
	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "forget-rd-ruleset",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "forget-rd-src-data"}},
		Data:      []wafv1alpha1.DataReference{{Name: "forget-rd"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}

	// First reconcile: RuleData is referenced, so RecordRuleData must fire via
	// the RuleData load path in ruleset_controller_rule_aggregation.go.
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"pre-condition: coraza_ruledata_info must be set while RuleData is in spec.data")

	// Swap the source to one that does not use the data file, then remove
	// spec.data so the RuleSet can reconcile cleanly without the RuleData.
	var updated wafv1alpha1.RuleSet
	require.NoError(t, k8sClient.Get(ctx, nn, &updated))
	updated.Spec.Sources = []wafv1alpha1.SourceReference{{Name: "forget-rd-src-nodata"}}
	updated.Spec.Data = nil
	require.NoError(t, k8sClient.Update(ctx, &updated))

	// Second reconcile: the defer block must call ForgetRuleData for "forget-rd"
	// because it is present in the namespace but absent from spec.data.
	_, err = reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"coraza_ruledata_info must be cleared when RuleData is removed from spec.data")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruledata_condition"),
		"coraza_ruledata_condition must be cleared when RuleData is removed from spec.data")
}

// TestRuleSetReconciler_MetricsMultiRuleSetRuleDataIsolation verifies that
// reconciling one RuleSet does NOT wipe RuleData metrics belonging to another
// RuleSet in the same namespace. The ForgetRuleData logic must build a union
// of spec.data across ALL RuleSets before deciding what to forget.
func TestRuleSetReconciler_MetricsMultiRuleSetRuleDataIsolation(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	// Two distinct RuleSources with simple, valid rules.
	srcA := utils.NewTestRuleSource("multi-src-a", ns,
		`SecRule REQUEST_URI "@contains /a" "id:50,phase:1,pass,nolog"`)
	srcB := utils.NewTestRuleSource("multi-src-b", ns,
		`SecRule REQUEST_URI "@contains /b" "id:51,phase:1,pass,nolog"`)
	createAll(t, ctx, srcA, srcB)

	// Two distinct RuleData objects, each referenced by a different RuleSet.
	rdA := utils.NewTestRuleData("multi-rd-a", ns, map[string]string{"a.data": "alpha"})
	rdB := utils.NewTestRuleData("multi-rd-b", ns, map[string]string{"b.data": "beta"})
	createAll(t, ctx, rdA, rdB)

	rsA := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "multi-rs-a",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "multi-src-a"}},
		Data:      []wafv1alpha1.DataReference{{Name: "multi-rd-a"}},
	})
	rsB := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "multi-rs-b",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "multi-src-b"}},
		Data:      []wafv1alpha1.DataReference{{Name: "multi-rd-b"}},
	})
	createAll(t, ctx, rsA, rsB)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m

	nnA := types.NamespacedName{Name: rsA.Name, Namespace: rsA.Namespace}
	nnB := types.NamespacedName{Name: rsB.Name, Namespace: rsB.Namespace}

	// Reconcile both RuleSets — both RuleData should have metrics.
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nnA, reconciler)
	require.NoError(t, err)
	_, err = reconcileRuleSetWithRuleSources(ctx, t, nnB, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 2, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"both RuleData must have info series after initial reconcile")

	// Re-reconcile RuleSet A — must NOT wipe RuleData B's series.
	_, err = reconcileRuleSetWithRuleSources(ctx, t, nnA, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 2, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"reconciling RuleSet A must not forget RuleData B's series")

	// Re-reconcile RuleSet B — must NOT wipe RuleData A's series.
	_, err = reconcileRuleSetWithRuleSources(ctx, t, nnB, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 2, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"reconciling RuleSet B must not forget RuleData A's series")
}

// TestRuleSetReconciler_MetricsRuleSetDeletionCleansUpRuleData verifies that
// when a RuleSet is deleted (not-found path), the orphaned RuleData metrics are
// cleaned up via reconcileRuleDataMetrics — not left stale.
func TestRuleSetReconciler_MetricsRuleSetDeletionCleansUpRuleData(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	src := utils.NewTestRuleSource("del-cleanup-src", ns,
		`SecRule REQUEST_URI "@contains /d" "id:60,phase:1,pass,nolog"`)
	createAll(t, ctx, src)

	rd := utils.NewTestRuleData("del-cleanup-rd", ns, map[string]string{"d.data": "value"})
	createAll(t, ctx, rd)

	ruleSet := utils.NewTestRuleSet(utils.RuleSetOptions{
		Name:      "del-cleanup-rs",
		Namespace: ns,
		Sources:   []wafv1alpha1.SourceReference{{Name: "del-cleanup-src"}},
		Data:      []wafv1alpha1.DataReference{{Name: "del-cleanup-rd"}},
	})
	createAll(t, ctx, ruleSet)

	m, reg := newTestMetrics(t)

	reconciler := newTestRuleSetReconciler()
	reconciler.Metrics = m
	nn := types.NamespacedName{Name: ruleSet.Name, Namespace: ruleSet.Namespace}

	// First reconcile: both RuleSet and RuleData series should be recorded.
	_, err := reconcileRuleSetWithRuleSources(ctx, t, nn, reconciler)
	require.NoError(t, err)

	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_ruleset_info"),
		"pre-condition: ruleset info must exist")
	assert.Equal(t, 1, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"pre-condition: ruledata info must exist")

	// Delete the RuleSet from the cluster.
	require.NoError(t, k8sClient.Delete(ctx, ruleSet))

	// Reconcile the deleted RuleSet — not-found path should clean up both
	// the RuleSet series and the orphaned RuleData series.
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
	require.NoError(t, err)

	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruleset_info"),
		"coraza_ruleset_info must be cleared after RuleSet deletion")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruledata_info"),
		"coraza_ruledata_info must be cleared when the only referencing RuleSet is deleted")
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruledata_condition"),
		"coraza_ruledata_condition must be cleared when the only referencing RuleSet is deleted")
}

// TestRuleSetReconciler_MetricsRuleDataDeleteRefreshesNamespaceTotal verifies that
// deleting an unreferenced RuleData refreshes coraza_ruledatas even when no
// RuleSet exists to reconcile.
func TestRuleSetReconciler_MetricsRuleDataDeleteRefreshesNamespaceTotal(t *testing.T) {
	ctx := context.Background()
	ns := setupTestNamespace(t, ctx)

	rd := utils.NewTestRuleData("orphan-rd", ns, map[string]string{"orphan.data": "x"})
	createAll(t, ctx, rd)
	require.Eventually(t, func() bool {
		var list wafv1alpha1.RuleDataList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(list.Items) == 1
	}, 5*time.Second, 50*time.Millisecond, "RuleData should appear in the test cache after create")

	m, reg := newTestMetrics(t)

	reconciler := &RuleSetReconciler{
		Client:  k8sClient,
		Metrics: m,
	}

	reconciler.enqueueForRuleDataChange(ctx, rd)
	assert.Equal(t, float64(1), gatherNamespaceGauge(t, reg, "coraza_ruledatas", ns))

	require.NoError(t, k8sClient.Delete(ctx, rd))
	require.Eventually(t, func() bool {
		var list wafv1alpha1.RuleDataList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(list.Items) == 0
	}, 5*time.Second, 50*time.Millisecond, "RuleData should disappear from the test cache after delete")
	reconciler.enqueueForRuleDataChange(ctx, rd)
	assert.Equal(t, 0, testutil.CollectAndCount(reg, "coraza_ruledatas"),
		"coraza_ruledatas series must be removed when the last RuleData in a namespace is deleted")
}
