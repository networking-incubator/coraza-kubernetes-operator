package controller

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEngineAdmissionPolicySpec(t *testing.T) {
	operator := "system:serviceaccount:coraza-system:coraza-controller-manager"

	t.Run("default groups are present", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, nil, nil)
		require.Len(t, spec.Validations, 1)
		expr := spec.Validations[0].Expression
		assert.Contains(t, expr, `request.userInfo.username == "system:serviceaccount:coraza-system:coraza-controller-manager"`)
		assert.Contains(t, expr, `g == "system:cluster-admins"`)
		assert.Contains(t, expr, `g == "system:masters"`)
	})

	t.Run("extra groups and users are appended", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, []string{"waf-admins", "dedicated-admins"}, []string{"system:serviceaccount:openshift-gitops:argocd-application-controller"})
		expr := spec.Validations[0].Expression
		assert.Contains(t, expr, `g == "waf-admins"`)
		assert.Contains(t, expr, `g == "dedicated-admins"`)
		assert.Contains(t, expr, `request.userInfo.username == "system:serviceaccount:openshift-gitops:argocd-application-controller"`)
	})

	t.Run("system controllers allowed for DELETE only", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, nil, nil)
		expr := spec.Validations[0].Expression
		assert.Contains(t, expr, `request.operation == 'DELETE'`)
		assert.Contains(t, expr, `system:serviceaccount:kube-system:namespace-controller`)
		assert.Contains(t, expr, `system:serviceaccount:kube-system:generic-garbage-collector`)
		// Not allowed for create: must be inside DELETE branch, not top-level.
		assert.NotContains(t, expr, `request.userInfo.username == "system:serviceaccount:kube-system:namespace-controller" ||`)
	})

	t.Run("finalizers are not in match", func(t *testing.T) {
		// CRDs only support status/scale subresources; engines/finalizers
		// does not exist. Finalizer removal goes via PATCH on engines itself.
		spec := engineAdmissionPolicySpec(operator, nil, nil)
		require.NotNil(t, spec.MatchConstraints)
		require.Len(t, spec.MatchConstraints.ResourceRules, 1)
		resources := spec.MatchConstraints.ResourceRules[0].Rule.Resources
		assert.NotContains(t, resources, "engines/finalizers")
		assert.Contains(t, resources, "engines")
		assert.Contains(t, resources, "engines/status")
	})

	t.Run("audit annotation present", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, nil, nil)
		require.Len(t, spec.AuditAnnotations, 1)
		// No prefix: the apiserver validates policyName + "/" + key as one
		// qualified name, so a prefixed key would be rejected.
		assert.Equal(t, "principal", spec.AuditAnnotations[0].Key)
		assert.NotContains(t, spec.AuditAnnotations[0].Key, "/")
		assert.Contains(t, spec.AuditAnnotations[0].ValueExpression, "request.userInfo.username")
		assert.Contains(t, spec.AuditAnnotations[0].ValueExpression, ".join")
	})

	t.Run("empty strings are ignored", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, []string{"", "waf-admins", ""}, []string{"", "alice"})
		expr := spec.Validations[0].Expression
		// Should not contain empty group expression
		assert.NotContains(t, expr, `g == ""`)
		assert.NotContains(t, expr, `username == ""`)
		assert.Contains(t, expr, `g == "waf-admins"`)
		assert.Contains(t, expr, `username == "alice"`)
	})

	t.Run("CEL is non-empty and contains operator", func(t *testing.T) {
		spec := engineAdmissionPolicySpec(operator, nil, nil)
		assert.True(t, strings.Contains(spec.Validations[0].Expression, operator))
	})
}
