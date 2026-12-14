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
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create;list;watch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=coraza-engine-writes,verbs=get;update;delete

// CorazaEngineAdmissionPolicyName names both the cluster-wide policy and its binding.
const CorazaEngineAdmissionPolicyName = "coraza-engine-writes"

type engineAdmissionPolicyReconciler struct {
	client.Client
	operatorUsername string
}

func setupEngineAdmissionPolicy(mgr ctrl.Manager, namespace, serviceAccount string) error {
	if namespace == "" || serviceAccount == "" {
		return errors.New("operator namespace and service account are required for the Engine admission policy")
	}

	// These cluster-wide resources must exist independently of any one Engine.
	return ctrl.NewControllerManagedBy(mgr).
		Named("engine-admission-policy").
		Watches(&admissionv1.ValidatingAdmissionPolicy{}, &handler.EnqueueRequestForObject{}).
		Watches(&admissionv1.ValidatingAdmissionPolicyBinding{}, &handler.EnqueueRequestForObject{}).
		WithEventFilter(predicate.And(
			predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetName() == CorazaEngineAdmissionPolicyName
			}),
			predicate.GenerationChangedPredicate{},
		)).
		WatchesRawSource(source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[ctrl.Request]) error {
			// Bootstrap even when neither admission resource exists yet.
			queue.Add(ctrl.Request{NamespacedName: client.ObjectKey{Name: CorazaEngineAdmissionPolicyName}})
			return nil
		})).
		Complete(&engineAdmissionPolicyReconciler{
			Client:           mgr.GetClient(),
			operatorUsername: "system:serviceaccount:" + namespace + ":" + serviceAccount,
		})
}

// Reconcile restores the Engine admission policy and its binding.
func (r *engineAdmissionPolicyReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: CorazaEngineAdmissionPolicyName},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		policy.Spec = engineAdmissionPolicySpec(r.operatorUsername)
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile Engine ValidatingAdmissionPolicy: %w", err)
	}

	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: CorazaEngineAdmissionPolicyName},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.Spec = admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        CorazaEngineAdmissionPolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		}
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile Engine ValidatingAdmissionPolicyBinding: %w", err)
	}
	return ctrl.Result{}, nil
}

func engineAdmissionPolicySpec(operatorUsername string) admissionv1.ValidatingAdmissionPolicySpec {
	return admissionv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: new(admissionv1.Fail),
		MatchConstraints: &admissionv1.MatchResources{
			MatchPolicy:       new(admissionv1.Equivalent),
			NamespaceSelector: &metav1.LabelSelector{},
			ObjectSelector:    &metav1.LabelSelector{},
			ResourceRules: []admissionv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update, admissionv1.Delete},
					Rule: admissionv1.Rule{
						APIGroups:   []string{wafv1alpha1.GroupVersion.Group},
						APIVersions: []string{"*"},
						// Publication consumes the accepted configuration from Engine status.
						Resources: []string{"engines", "engines/status"},
						Scope:     new(admissionv1.NamespacedScope),
					},
				},
			}},
		},
		Validations: []admissionv1.Validation{{
			Expression: fmt.Sprintf(`request.userInfo.username == %q`, operatorUsername) +
				` || request.userInfo.groups.exists(g, g == 'system:cluster-admins')` +
				` || request.userInfo.groups.exists(g, g == 'system:masters')`,
			Message: "Engine writes are restricted to the Coraza operator service account and cluster admins",
		}},
	}
}
