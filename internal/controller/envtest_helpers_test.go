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
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

// setupTestNamespace creates an isolated namespace and returns its name.
func setupTestNamespace(t *testing.T, ctx context.Context) string {
	t.Helper()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("envtest-%s", uuid.New().String()),
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ns))
	t.Cleanup(func() {
		if err := k8sClient.Delete(ctx, ns); err != nil {
			t.Logf("Failed to delete test namespace: %v", err)
		}
	})
	return ns.Name
}

// createAll creates the objects and fails the test on the first error. The
// objects are not deleted: a test owns the namespace setupTestNamespace gave
// it, so nothing it leaves there reaches another test.
func createAll(t *testing.T, ctx context.Context, objects ...client.Object) {
	t.Helper()
	for _, object := range objects {
		require.NoError(t, k8sClient.Create(ctx, object), "create %T %s", object, object.GetName())
	}
}

// requireCondition fails the test unless the condition is present, and checks
// its status and reason. It returns the condition for further checks, such as
// of its message or observedGeneration. why, when given, says what the test
// expects at this point and is printed with a failure.
func requireCondition(t *testing.T, conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason string, why ...string) *metav1.Condition {
	t.Helper()
	expectation := strings.Join(why, " ")
	if expectation != "" {
		expectation = ": " + expectation
	}
	condition := apimeta.FindStatusCondition(conditions, conditionType)
	require.NotNil(t, condition, "condition %s is not set%s", conditionType, expectation)
	assert.Equal(t, status, condition.Status, "status of condition %s%s", conditionType, expectation)
	assert.Equal(t, reason, condition.Reason, "reason of condition %s%s", conditionType, expectation)
	return condition
}

// newTestRuleSetReconciler returns a RuleSetReconciler on the envtest client.
// Tests set Metrics, RulePolicy and limits on the result as they need.
func newTestRuleSetReconciler() *RuleSetReconciler {
	return &RuleSetReconciler{
		Client:   k8sClient,
		Scheme:   scheme,
		Recorder: utils.NewTestRecorder(),
	}
}

// newTestEngineReconciler returns an EngineReconciler on the envtest client
// that keeps its NetworkPolicies in operatorNamespace. It has no APIReader, so
// it skips access-log reconciliation; tests that need it set one.
func newTestEngineReconciler(operatorNamespace string) *EngineReconciler {
	return &EngineReconciler{
		Client:            k8sClient,
		Scheme:            scheme,
		xdsConfig:         testXDSConfig(),
		assetBaseURL:      testAssetBaseURL,
		Recorder:          utils.NewTestRecorder(),
		operatorNamespace: operatorNamespace,
	}
}
