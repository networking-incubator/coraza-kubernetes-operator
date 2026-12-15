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

// Package controller implements Kubernetes controllers for WAF resources.
package controller

import (
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/validation"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/xds"
)

// -----------------------------------------------------------------------------
// Global RBAC
// -----------------------------------------------------------------------------

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="coordination.k8s.io",resources=leases,verbs=get;list;watch;create;update;patch;delete

// Metrics endpoint authentication/authorization (filters.WithAuthenticationAndAuthorization)
// requires the controller ServiceAccount to perform delegated authn/authz checks.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// ECDS authorization resolves Gateway workload ServiceAccounts through the API reader.
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get

// -----------------------------------------------------------------------------
// Manager - Vars
// -----------------------------------------------------------------------------

// DefaultXDSListenPort is the default port for the ECDS listener.
const DefaultXDSListenPort = 18080

// Deps carries the manager-wide dependencies shared by controllers.
type Deps struct {
	IstioRevision          string
	OperatorNamespace      string
	OperatorServiceAccount string
	// Engine admission policy. Empty means use the defaults (operator SA +
	// system:cluster-admins/system:masters); disabled skips the policy.
	EngineWriterGroups           []string
	EngineWriterUsers            []string
	DisableEngineAdmissionPolicy bool
	ECDSConfig                   ECDSConfig
	AssetBaseURL                 string
	WAFLogCollectorAddress       string
	XDS                          *xds.Dependencies
	RulePolicy                   validation.RulePolicy
	// MaxRules bounds the rules of one RuleSet.
	MaxRules int
}

// -----------------------------------------------------------------------------
// Manager - Setup
// -----------------------------------------------------------------------------

// SetupControllers initializes all controllers
func SetupControllers(mgr ctrl.Manager, deps Deps) error {
	corazaMetrics, err := NewCorazaMetrics(metrics.Registry)
	if err != nil {
		return fmt.Errorf("register coraza metrics: %w", err)
	}
	if !deps.DisableEngineAdmissionPolicy {
		if err := setupEngineAdmissionPolicy(mgr, deps.OperatorNamespace, deps.OperatorServiceAccount, deps.EngineWriterGroups, deps.EngineWriterUsers); err != nil {
			return fmt.Errorf("unable to create controller for Engine admission policy: %w", err)
		}
	}

	xdsLimits := xds.DefaultLimits()
	if deps.XDS != nil {
		xdsLimits = deps.XDS.Limits
	}
	wafLogCollector := parseWAFLogCollectorAddress(deps.WAFLogCollectorAddress)
	if wafLogCollector.err != nil {
		ctrl.Log.WithName("setup").Error(wafLogCollector.err, "Invalid WAF log collector address",
			"wafLogCollectorAddress", deps.WAFLogCollectorAddress)
	}

	if err := (&RuleSetReconciler{
		Client:     mgr.GetClient(),
		Recorder:   mgr.GetEventRecorder("ruleset-controller"),
		Metrics:    corazaMetrics,
		RulePolicy: deps.RulePolicy,
		Limits:     xdsLimits,
		MaxRules:   deps.MaxRules,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller RuleSet: %w", err)
	}

	if err := (&RuleSourceReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("rulesource-controller"),
		Metrics:  corazaMetrics,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller RuleSource: %w", err)
	}

	if err := (&EngineReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		Scheme:            mgr.GetScheme(),
		Recorder:          mgr.GetEventRecorder("engine-controller"),
		Metrics:           corazaMetrics,
		istioRevision:     deps.IstioRevision,
		xdsConfig:         deps.ECDSConfig,
		assetBaseURL:      deps.AssetBaseURL,
		operatorNamespace: deps.OperatorNamespace,
		wafLogCollector:   wafLogCollector,
		Limits:            xdsLimits,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller Engine: %w", err)
	}

	if deps.XDS != nil {
		if err := (&PublicationReconciler{
			Client:    mgr.GetClient(),
			Store:     deps.XDS.Store,
			Authz:     deps.XDS.Authz,
			Readiness: deps.XDS.Readiness,
			Metrics:   deps.XDS.Metrics,
			Limits:    deps.XDS.Limits,
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("unable to create controller Publication: %w", err)
		}
		if err := mgr.Add(deps.XDS.Startup); err != nil {
			return fmt.Errorf("add xDS publication startup: %w", err)
		}
	}

	return nil
}
