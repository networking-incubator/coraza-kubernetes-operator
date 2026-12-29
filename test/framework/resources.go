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
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

// Resource builders, GVRs, and CRUD helpers for integration tests.
// CRD builders (Engine, RuleSet) use typed API objects from api/v1alpha1
// and from Gateway API.

// gatewayMu serializes Gateway creation to reduce Istio CA certificate
// signing contention when many parallel tests create Gateways simultaneously.
// This prevents conflicts on istio-ca-root-cert ConfigMap updates.
var gatewayMu sync.Mutex

// -----------------------------------------------------------------------------
// GVRs
// -----------------------------------------------------------------------------

var (
	// EngineGVR is the GroupVersionResource for Engine resources.
	EngineGVR = schema.GroupVersionResource{
		Group: "waf.k8s.coraza.io", Version: "v1alpha1", Resource: "engines",
	}

	// RuleSetGVR is the GroupVersionResource for RuleSet resources.
	RuleSetGVR = schema.GroupVersionResource{
		Group: "waf.k8s.coraza.io", Version: "v1alpha1", Resource: "rulesets",
	}

	// RuleSourceGVR is the GroupVersionResource for RuleSource resources.
	RuleSourceGVR = schema.GroupVersionResource{
		Group: "waf.k8s.coraza.io", Version: "v1alpha1", Resource: "rulesources",
	}

	// RuleDataGVR is the GroupVersionResource for RuleData resources.
	RuleDataGVR = schema.GroupVersionResource{
		Group: "waf.k8s.coraza.io", Version: "v1alpha1", Resource: "ruledata",
	}

	// GatewayGVR is the GroupVersionResource for Gateway resources.
	GatewayGVR = schema.GroupVersionResource{
		Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways",
	}

	// GatewayClassGVR is the GroupVersionResource for GatewayClass resources.
	GatewayClassGVR = schema.GroupVersionResource{
		Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gatewayclasses",
	}

	// HTTPRouteGVR is the GroupVersionResource for HTTPRoute resources.
	HTTPRouteGVR = schema.GroupVersionResource{
		Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes",
	}

	// EnvoyFilterGVR is the GroupVersionResource for Istio EnvoyFilter resources.
	EnvoyFilterGVR = schema.GroupVersionResource{
		Group: "networking.istio.io", Version: "v1alpha3", Resource: "envoyfilters",
	}
)

// -----------------------------------------------------------------------------
// Option Types
// -----------------------------------------------------------------------------

// EngineOpts configures an Engine resource for creation.
type EngineOpts struct {
	// RuleSetName is the name of the RuleSet to reference (required).
	RuleSetName string

	// GatewayName is the name of the Gateway resource to target.
	GatewayName string

	// FailurePolicy determines behavior when the WAF is not ready.
	// Defaults to wafv1alpha1.FailurePolicyFail.
	FailurePolicy wafv1alpha1.FailurePolicy

	// EnableObservability sets spec.observability.mode to Enabled.
	EnableObservability bool
}

// -----------------------------------------------------------------------------
// Defaults
// -----------------------------------------------------------------------------

const fallbackEchoImage = "registry.k8s.io/gateway-api/conformance/echo-basic:v0.1.0"

func defaultEchoImage() string {
	if img := os.Getenv("ECHO_IMAGE"); img != "" {
		return img
	}
	return fallbackEchoImage
}

const fallbackConformanceImage = "ghcr.io/coreruleset/albedo:0.3.0"

func defaultConformanceEchoImage() string {
	if image := os.Getenv("CONFORMANCE_ECHO_IMAGE"); image != "" {
		return image
	}
	return fallbackConformanceImage
}

const fallbackHTTPBinImage = "ghcr.io/mccutchen/go-httpbin:2.26.0@sha256:873b4fdb27fe7cc66fa12cb9362574e1b0bf31df7ca8a71b2502988327a0b8a4"

func defaultHTTPBinImage() string {
	if image := os.Getenv("HTTPBIN_IMAGE"); image != "" {
		return image
	}
	return fallbackHTTPBinImage
}

// SimpleBlockRule generates a SecLang rule that denies requests containing
// the target string with the given rule ID.
func SimpleBlockRule(id int, target string) string {
	return fmt.Sprintf(
		`SecRule ARGS|REQUEST_URI|REQUEST_HEADERS "@contains %s" "id:%d,phase:2,deny,status:403,msg:'%s blocked'"`,
		target, id, target,
	)
}

// toUnstructured converts a typed runtime.Object to an unstructured
// representation for use with the dynamic client. Panics on conversion
// failure since this indicates a programming error in the builder.
func toUnstructured(obj runtime.Object) *unstructured.Unstructured {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("failed to convert %T to unstructured: %v", obj, err))
	}
	return &unstructured.Unstructured{Object: raw}
}

// -----------------------------------------------------------------------------
// Resource Builders
// -----------------------------------------------------------------------------

// BuildGateway builds a Gateway object with Istio annotations.
// If f.IstioGatewayRevision is non-empty, sets metadata.labels["istio.io/rev"] to
// that value (from ISTIO_GATEWAY_REVISION when using framework.New).
func (f *Framework) BuildGateway(namespace, name, gatewayClassName string) *gatewayv1.Gateway {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				"networking.istio.io/service-type": "ClusterIP",
			},
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gatewayClassName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("http"),
					Port:     gatewayv1.PortNumber(80),
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Namespaces: &gatewayv1.RouteNamespaces{
							From: new(gatewayv1.NamespacesFromAll),
						},
					},
				},
			},
		},
	}
	if f.IstioGatewayRevision != "" {
		gw.SetLabels(map[string]string{
			"istio.io/rev": f.IstioGatewayRevision,
		})
	}

	return gw
}

// BuildRuleSet builds an unstructured RuleSet object.
// sourceNames refers to RuleSource objects and dataNames refers to RuleData
// objects, all in the same namespace as the RuleSet.
func BuildRuleSet(namespace, name string, sourceNames, dataNames []string) *unstructured.Unstructured {
	sources := make([]wafv1alpha1.SourceReference, len(sourceNames))
	for i, n := range sourceNames {
		sources[i] = wafv1alpha1.SourceReference{Name: n}
	}

	data := make([]wafv1alpha1.DataReference, len(dataNames))
	for i, n := range dataNames {
		data[i] = wafv1alpha1.DataReference{Name: n}
	}

	rs := &wafv1alpha1.RuleSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: wafv1alpha1.GroupVersion.String(),
			Kind:       "RuleSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: wafv1alpha1.RuleSetSpec{
			Sources: sources,
			Data:    data,
		},
	}
	return toUnstructured(rs)
}

// BuildEngine builds an unstructured Engine object.
func BuildEngine(namespace, name string, opts EngineOpts) *unstructured.Unstructured {
	if opts.FailurePolicy == "" {
		opts.FailurePolicy = wafv1alpha1.FailurePolicyFail
	}
	if opts.GatewayName == "" {
		opts.GatewayName = "gateway"
	}
	var observability wafv1alpha1.ObservabilityConfig
	if opts.EnableObservability {
		observability = wafv1alpha1.ObservabilityConfig{
			Mode: wafv1alpha1.ObservabilityModeEnabled,
		}
	}

	engine := &wafv1alpha1.Engine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: wafv1alpha1.GroupVersion.String(),
			Kind:       "Engine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: wafv1alpha1.EngineSpec{
			RuleSet: wafv1alpha1.RuleSetReference{
				Name: opts.RuleSetName,
			},
			Target: wafv1alpha1.EngineTarget{
				Type:     wafv1alpha1.EngineTargetTypeGateway,
				Name:     opts.GatewayName,
				Provider: wafv1alpha1.EngineTargetProviderIstio,
			},
			FailurePolicy: opts.FailurePolicy,
			Observability: observability,
			Driver: wafv1alpha1.DriverConfig{
				Type: wafv1alpha1.DriverTypeWasm,
				// Keep the URL and digest empty so the bundled-module default
				// path is exercised.
				Wasm: &wafv1alpha1.WasmDriverConfig{},
			},
		},
	}
	return toUnstructured(engine)
}

// BuildHTTPRoute builds a HTTPRoute that routes all traffic
// from the named Gateway to the named backend Service on port 80.
func BuildHTTPRoute(namespace, name, gatewayName, backendName string) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: gatewayv1.ObjectName(gatewayName),
					},
				},
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(backendName),
									Port: new(gatewayv1.PortNumber(80)),
								},
							},
						},
					},
				},
			},
		},
	}
}

// BuildHTTPRouteForGateway builds an HTTPRoute in routeNamespace that attaches
// to a Gateway in gatewayNamespace and routes to a backend Service in the
// route's own namespace.
func BuildHTTPRouteForGateway(routeNamespace, name, gatewayNamespace, gatewayName, backendName string) *gatewayv1.HTTPRoute {
	route := BuildHTTPRoute(routeNamespace, name, gatewayName, backendName)
	parentNamespace := gatewayv1.Namespace(gatewayNamespace)
	route.Spec.ParentRefs[0].Namespace = &parentNamespace
	return route
}

// -----------------------------------------------------------------------------
// Scenario - Resource Creation Methods
// -----------------------------------------------------------------------------

// createDynamicResource creates an unstructured resource via the dynamic client
// and registers a cleanup delete. Cleanup targets the identity the server
// returned from Create, so it matches even a generateName-assigned name.
func (s *Scenario) createDynamicResource(gvr schema.GroupVersionResource, kind string, obj runtime.Object) {
	s.T.Helper()
	ctx := s.T.Context()
	u := toUnstructured(obj)
	created, err := s.F.DynamicClient.Resource(gvr).Namespace(u.GetNamespace()).Create(
		ctx, u, metav1.CreateOptions{},
	)
	require.NoError(s.T, err, "create %s %s/%s", kind, u.GetNamespace(), u.GetName())
	name, namespace := created.GetName(), created.GetNamespace()
	s.T.Logf("Created %s: %s/%s", kind, namespace, name)
	s.OnCleanup(func() {
		if err := s.F.DynamicClient.Resource(gvr).Namespace(namespace).Delete(
			context.Background(), name, metav1.DeleteOptions{},
		); err != nil {
			s.T.Logf("cleanup: failed to delete %s %s/%s: %v", kind, namespace, name, err)
		}
	})
}

// CreateRuleSource creates a RuleSource with the given SecLang text and
// registers cleanup.
func (s *Scenario) CreateRuleSource(namespace, name, rules string) {
	s.T.Helper()
	s.createDynamicResource(RuleSourceGVR, "RuleSource", &wafv1alpha1.RuleSource{
		TypeMeta: metav1.TypeMeta{
			APIVersion: wafv1alpha1.GroupVersion.String(),
			Kind:       "RuleSource",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: wafv1alpha1.RuleSourceSpec{
			Rules: rules,
		},
	})
}

// CreateRuleData creates a RuleData with the given file map and registers cleanup.
func (s *Scenario) CreateRuleData(namespace, name string, files map[string]string) {
	s.T.Helper()
	s.createDynamicResource(RuleDataGVR, "RuleData", &wafv1alpha1.RuleData{
		TypeMeta: metav1.TypeMeta{
			APIVersion: wafv1alpha1.GroupVersion.String(),
			Kind:       "RuleData",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: wafv1alpha1.RuleDataSpec{
			Files: files,
		},
	})
}

// DeleteRuleSource deletes a RuleSource in the namespace.
func (s *Scenario) DeleteRuleSource(namespace, name string) {
	s.T.Helper()
	ctx := s.T.Context()
	err := s.F.DynamicClient.Resource(RuleSourceGVR).Namespace(namespace).Delete(
		ctx, name, metav1.DeleteOptions{},
	)
	require.NoError(s.T, err, "delete RuleSource %s/%s", namespace, name)
	s.T.Logf("Deleted RuleSource %s/%s", namespace, name)
}

// DeleteRuleData deletes a RuleData in the namespace.
func (s *Scenario) DeleteRuleData(namespace, name string) {
	s.T.Helper()
	ctx := s.T.Context()
	err := s.F.DynamicClient.Resource(RuleDataGVR).Namespace(namespace).Delete(
		ctx, name, metav1.DeleteOptions{},
	)
	require.NoError(s.T, err, "delete RuleData %s/%s", namespace, name)
	s.T.Logf("Deleted RuleData %s/%s", namespace, name)
}

// CreateGateway creates a Gateway resource and registers cleanup.
// The GatewayClass is determined by the GATEWAY_CLASS environment variable,
// defaulting to "istio" for Kind/standard Istio clusters.
// Set GATEWAY_CLASS=openshift-default for OpenShift environments.
func (s *Scenario) CreateGateway(namespace, name string) {
	s.T.Helper()
	gatewayClass := os.Getenv("GATEWAY_CLASS")
	if gatewayClass == "" {
		gatewayClass = "istio"
	}
	s.CreateGatewayWithClass(namespace, name, gatewayClass)
}

// CreateGatewayWithClass creates a Gateway resource using the provided GatewayClass and registers cleanup.
func (s *Scenario) CreateGatewayWithClass(namespace, name, gatewayClassName string) {
	s.T.Helper()

	// Serialize Gateway creation to avoid overwhelming Istio CA controller.
	// When many Gateways are created simultaneously, the CA controller races
	// to update istio-ca-root-cert ConfigMaps, causing conflicts and delays.
	gatewayMu.Lock()
	defer gatewayMu.Unlock()

	ctx := s.T.Context()

	// In scenario-owned namespaces, create the ServiceAccount before the
	// Gateway to avoid a race between Gateway pods and ServiceAccount
	// creation. In shared namespaces (such as Istio's root namespace on
	// OLM/OpenShift), leave it to the Gateway controller: it creates the
	// ServiceAccount with an owner reference, so it is garbage-collected with
	// the Gateway. Pre-creating it there would leave residue on clusters whose
	// admission policy rejects ServiceAccount deletion.
	if s.ownsNamespace(namespace) {
		saName := fmt.Sprintf("%s-%s", name, gatewayClassName)
		sa := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      saName,
				Namespace: namespace,
			},
		}
		_, err := s.F.KubeClient.CoreV1().ServiceAccounts(namespace).Create(ctx, sa, metav1.CreateOptions{})
		if err != nil {
			if !apierrors.IsAlreadyExists(err) {
				require.NoError(s.T, err, "create ServiceAccount %s/%s", namespace, saName)
			}
			s.T.Logf("ServiceAccount %s/%s already exists", namespace, saName)
		}
	}

	obj := s.F.BuildGateway(namespace, name, gatewayClassName)

	_, err := s.F.GatewayAPIClient.GatewayV1().Gateways(namespace).Create(
		ctx, obj, metav1.CreateOptions{},
	)
	require.NoError(s.T, err, "create Gateway %s/%s", namespace, name)

	s.T.Logf("Created Gateway: %s/%s", namespace, name)
	s.OnCleanup(func() {
		// Background: test context may already be cancelled; cleanup must still run.
		if err := s.F.GatewayAPIClient.GatewayV1().Gateways(namespace).Delete(
			context.Background(), name, metav1.DeleteOptions{},
		); err != nil {
			s.T.Logf("cleanup: failed to delete Gateway %s/%s: %v", namespace, name, err)
		}
	})
}

// ownsNamespace reports whether the scenario created namespace. Resources in
// shared namespaces must not rely on scenario-owned cleanup.
func (s *Scenario) ownsNamespace(namespace string) bool {
	for _, ns := range s.namespaces {
		if ns == namespace {
			return true
		}
	}
	return false
}

// CreateRuleSet creates a RuleSet resource and registers cleanup. Fails the
// test on error. Use TryCreateRuleSet to get the error instead.
func (s *Scenario) CreateRuleSet(namespace, name string, sourceNames, dataNames []string) {
	s.T.Helper()
	err := s.TryCreateRuleSet(namespace, name, sourceNames, dataNames)
	require.NoError(s.T, err, "create RuleSet %s/%s", namespace, name)

	s.T.Logf("Created RuleSet: %s/%s", namespace, name)
	s.OnCleanup(func() {
		if err := s.F.DynamicClient.Resource(RuleSetGVR).Namespace(namespace).Delete(
			context.Background(), name, metav1.DeleteOptions{},
		); err != nil {
			s.T.Logf("cleanup: failed to delete RuleSet %s/%s: %v", namespace, name, err)
		}
	})
}

// TryCreateRuleSet attempts to create a RuleSet and returns any error.
// Use this when testing validation rejection.
func (s *Scenario) TryCreateRuleSet(namespace, name string, sourceNames, dataNames []string) error {
	obj := BuildRuleSet(namespace, name, sourceNames, dataNames)
	_, err := s.F.DynamicClient.Resource(RuleSetGVR).Namespace(namespace).Create(
		s.T.Context(), obj, metav1.CreateOptions{},
	)
	return err
}

// CreateEngine creates an Engine resource and registers cleanup. Fails the
// test on error. Use TryCreateEngine to get the error instead.
func (s *Scenario) CreateEngine(namespace, name string, opts EngineOpts) {
	s.T.Helper()
	err := s.TryCreateEngine(namespace, name, opts)
	require.NoError(s.T, err, "create Engine %s/%s", namespace, name)

	s.T.Logf("Created Engine: %s/%s", namespace, name)
	s.OnCleanup(func() {
		// Background: test context may already be cancelled; cleanup must still run.
		if err := s.F.DynamicClient.Resource(EngineGVR).Namespace(namespace).Delete(
			context.Background(), name, metav1.DeleteOptions{},
		); err != nil {
			s.T.Logf("cleanup: failed to delete Engine %s/%s: %v", namespace, name, err)
		}
	})
}

// TryCreateEngine attempts to create an Engine and returns any error.
// Use this when testing validation rejection.
func (s *Scenario) TryCreateEngine(namespace, name string, opts EngineOpts) error {
	obj := BuildEngine(namespace, name, opts)
	_, err := s.F.DynamicClient.Resource(EngineGVR).Namespace(namespace).Create(
		s.T.Context(), obj, metav1.CreateOptions{},
	)
	return err
}

// CreateHTTPRoute creates an HTTPRoute that routes traffic from the named
// Gateway to the named backend Service and registers cleanup.
func (s *Scenario) CreateHTTPRoute(namespace, name, gatewayName, backendName string) {
	s.T.Helper()
	s.createHTTPRoute(BuildHTTPRoute(namespace, name, gatewayName, backendName))
}

// CreateHTTPRouteForGateway creates an HTTPRoute in routeNamespace that
// attaches to a Gateway in gatewayNamespace and routes to a backend Service in
// the route's own namespace. The Gateway must allow routes from routeNamespace.
func (s *Scenario) CreateHTTPRouteForGateway(routeNamespace, name, gatewayNamespace, gatewayName, backendName string) {
	s.T.Helper()
	s.createHTTPRoute(BuildHTTPRouteForGateway(routeNamespace, name, gatewayNamespace, gatewayName, backendName))
}

func (s *Scenario) createHTTPRoute(obj *gatewayv1.HTTPRoute) {
	s.T.Helper()
	ctx := s.T.Context()
	namespace := obj.Namespace
	name := obj.Name

	_, err := s.F.GatewayAPIClient.GatewayV1().HTTPRoutes(namespace).Create(
		ctx, obj, metav1.CreateOptions{},
	)
	require.NoError(s.T, err, "create HTTPRoute %s/%s", namespace, name)

	s.T.Logf("Created HTTPRoute: %s/%s (gateway=%s, backend=%s)",
		namespace, name, obj.Spec.ParentRefs[0].Name, obj.Spec.Rules[0].BackendRefs[0].Name)
	s.OnCleanup(func() {
		if err := s.F.GatewayAPIClient.GatewayV1().HTTPRoutes(namespace).Delete(
			context.Background(), name, metav1.DeleteOptions{},
		); err != nil {
			s.T.Logf("cleanup: failed to delete HTTPRoute %s/%s: %v", namespace, name, err)
		}
	})
}

// CreateConformanceEcho deploys the Albedo backend (OWASP/Coreruleset backend)
// and waits for at least one pod to be Ready. The image is used for FTW tests.
func (s *Scenario) CreateConformanceEcho(namespace, name string) {
	s.createEchoBackend(namespace, name, defaultConformanceEchoImage(), 8080)
}

// CreateHTTPBinBackend deploys go-httpbin (Deployment + Service) and waits
// for at least one pod to be Ready. Coraza's upstream e2e suite needs its
// endpoints (/anything, /response-headers, /sse). HTTPBIN_IMAGE overrides the
// image.
func (s *Scenario) CreateHTTPBinBackend(namespace, name string) {
	s.createEchoBackend(namespace, name, defaultHTTPBinImage(), 8080)
}

// CreateEchoBackend deploys the Gateway API echo server (Deployment + Service)
// and waits for at least one pod to be Ready. The echo image defaults to
// ECHO_IMAGE env var or the built-in Gateway API conformance echo image.
func (s *Scenario) CreateEchoBackend(namespace, name string) {
	s.createEchoBackend(namespace, name, defaultEchoImage(), 3000)
}

// onCleanupDelete registers deletion of a successfully created backend
// resource. Registering after each create keeps earlier resources covered when
// a later create fails.
func (s *Scenario) onCleanupDelete(kind, namespace, name string, deleteFn func(context.Context) error) {
	s.T.Helper()
	s.OnCleanup(func() {
		if err := deleteFn(context.Background()); err != nil {
			s.T.Logf("cleanup: failed to delete %s %s/%s: %v", kind, namespace, name, err)
		}
	})
}

func (s *Scenario) createEchoBackend(namespace, name, echoImage string, containerPort int32) {
	s.T.Helper()
	ctx := s.T.Context()

	replicas := int32(1)
	servicePort := int32(80)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
					Annotations: map[string]string{
						"sidecar.istio.io/inject": "false",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  name,
						Image: echoImage,
						Ports: []corev1.ContainerPort{{
							ContainerPort: containerPort,
						}},
					}},
				},
			},
		},
	}
	_, err := s.F.KubeClient.AppsV1().Deployments(namespace).Create(ctx, dep, metav1.CreateOptions{})
	require.NoError(s.T, err, "create Deployment %s/%s", namespace, name)
	s.onCleanupDelete("Deployment", namespace, name, func(ctx context.Context) error {
		return s.F.KubeClient.AppsV1().Deployments(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	})

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports: []corev1.ServicePort{{
				Port:       servicePort,
				TargetPort: intstr.FromInt32(containerPort),
			}},
		},
	}
	_, err = s.F.KubeClient.CoreV1().Services(namespace).Create(ctx, svc, metav1.CreateOptions{})
	require.NoError(s.T, err, "create Service %s/%s", namespace, name)
	s.onCleanupDelete("Service", namespace, name, func(ctx context.Context) error {
		return s.F.KubeClient.CoreV1().Services(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	})

	s.T.Logf("Created echo backend: %s/%s (image: %s)", namespace, name, echoImage)

	require.Eventually(s.T, func() bool {
		pods, listErr := s.F.KubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: fmt.Sprintf("app=%s", name),
		})
		if listErr != nil || len(pods.Items) == 0 {
			return false
		}
		for _, pod := range pods.Items {
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					return true
				}
			}
		}
		return false
	}, DefaultTimeout, DefaultInterval, "echo backend %s/%s pod not ready", namespace, name)
}

// -----------------------------------------------------------------------------
// Scenario - Resource Update Methods
// -----------------------------------------------------------------------------

// UpdateRuleSet replaces the spec.sources list of an existing RuleSet with the
// given RuleSource names. Fails the test on error.
func (s *Scenario) UpdateRuleSet(namespace, name string, sourceNames []string) {
	s.T.Helper()
	ctx := s.T.Context()

	obj, err := s.F.DynamicClient.Resource(RuleSetGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(s.T, err, "get RuleSet %s/%s", namespace, name)

	sources := make([]any, len(sourceNames))
	for i, src := range sourceNames {
		sources[i] = map[string]any{"name": src}
	}
	err = unstructured.SetNestedSlice(obj.Object, sources, "spec", "sources")
	require.NoError(s.T, err, "set spec.sources on RuleSet %s/%s", namespace, name)

	_, err = s.F.DynamicClient.Resource(RuleSetGVR).Namespace(namespace).Update(ctx, obj, metav1.UpdateOptions{})
	require.NoError(s.T, err, "update RuleSet %s/%s", namespace, name)

	s.T.Logf("Updated RuleSet %s/%s with %v", namespace, name, sourceNames)
}

// AnnotateRuleSet adds or overwrites a single annotation on an existing RuleSet.
func (s *Scenario) AnnotateRuleSet(namespace, name, key, value string) {
	s.T.Helper()
	arg := fmt.Sprintf("%s=%s", key, value)
	out, err := s.F.Kubectl(namespace, "annotate", "ruleset", name, arg, "--overwrite").CombinedOutput()
	require.NoError(s.T, err, "annotate RuleSet %s/%s (%s): %s", namespace, name, arg, string(out))
}

// UpdateRuleSource replaces spec.rules on an existing RuleSource.
func (s *Scenario) UpdateRuleSource(namespace, name, rules string) {
	s.T.Helper()
	ctx := s.T.Context()

	// The operator writes RuleSource status concurrently; a status write
	// between the get and the update is an optimistic-concurrency conflict,
	// not a failure, so retry on it.
	var updateErr error
	for attempt := 0; attempt < 5; attempt++ {
		obj, err := s.F.DynamicClient.Resource(RuleSourceGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			require.NoError(s.T, err, "get RuleSource %s/%s", namespace, name)
			return
		}

		err = unstructured.SetNestedField(obj.Object, rules, "spec", "rules")
		if err != nil {
			require.NoError(s.T, err, "set spec.rules on RuleSource %s/%s", namespace, name)
			return
		}

		_, updateErr = s.F.DynamicClient.Resource(RuleSourceGVR).Namespace(namespace).Update(ctx, obj, metav1.UpdateOptions{})
		if updateErr == nil || !apierrors.IsConflict(updateErr) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(s.T, updateErr, "update RuleSource %s/%s", namespace, name)

	s.T.Logf("Updated RuleSource %s/%s", namespace, name)
}
