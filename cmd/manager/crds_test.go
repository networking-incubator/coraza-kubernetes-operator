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

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv3 "gopkg.in/yaml.v3"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	sigsyaml "sigs.k8s.io/yaml"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/controller"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/xds"
)

type fakeGroupVersionDiscovery struct {
	mu        sync.RWMutex
	resources map[string][]string
	errs      map[string]error
	blockOn   chan struct{}
}

func newFakeDiscovery(resources map[string][]string) *fakeGroupVersionDiscovery {
	return &fakeGroupVersionDiscovery{
		resources: resources,
		errs:      make(map[string]error),
	}
}

func (f *fakeGroupVersionDiscovery) setResources(groupVersion string, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resources[groupVersion] = names
	delete(f.errs, groupVersion)
}

func (f *fakeGroupVersionDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error) {
	if f.blockOn != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.blockOn:
		}
	}

	f.mu.RLock()
	defer f.mu.RUnlock()
	if err, ok := f.errs[groupVersion]; ok {
		return nil, err
	}
	names, ok := f.resources[groupVersion]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: groupVersion}, "")
	}
	items := make([]metav1.APIResource, 0, len(names))
	for _, name := range names {
		items = append(items, metav1.APIResource{Name: name})
	}
	return &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: items}, nil
}

func allRequiredDiscoveryResources() map[string][]string {
	out := make(map[string][]string, len(requiredCRDs))
	for _, group := range requiredCRDs {
		out[group.groupVersion] = slices.Clone(group.resources)
	}
	out["waf.k8s.coraza.io/v1alpha1"] = append(out["waf.k8s.coraza.io/v1alpha1"], "engines/status")
	return out
}

// TestRequiredCRDsMatchWatchedCRDResources guards requiredCRDs against drift
// whenever a controller adds or removes a CRD watch (captured by controller-gen
// in config/rbac/role.yaml) or a CRD in config/crd/bases/ changes.
func TestRequiredCRDsMatchWatchedCRDResources(t *testing.T) {
	builtInGroups := map[string]struct{}{
		"":                          {},
		admissionv1.GroupName:       {},
		"apps":                      {},
		"authentication.k8s.io":     {},
		"authorization.k8s.io":      {},
		"coordination.k8s.io":       {},
		"events.k8s.io":             {},
		"networking.k8s.io":         {},
		"rbac.authorization.k8s.io": {},
	}

	rawRBAC, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	require.NoError(t, err)

	watchedByGroup := make(map[string][]string)
	dec := yamlv3.NewDecoder(bytes.NewReader(rawRBAC))
	for {
		var node map[string]any
		if decErr := dec.Decode(&node); errors.Is(decErr, io.EOF) {
			break
		} else {
			require.NoError(t, decErr)
		}
		if len(node) == 0 {
			continue
		}
		docBytes, marshalErr := yamlv3.Marshal(node)
		require.NoError(t, marshalErr)
		var role rbacv1.ClusterRole
		require.NoError(t, sigsyaml.Unmarshal(docBytes, &role))
		for _, rule := range role.Rules {
			if !slices.Contains(rule.Verbs, "watch") {
				continue
			}
			for _, group := range rule.APIGroups {
				if _, builtIn := builtInGroups[group]; builtIn {
					continue
				}
				for _, res := range rule.Resources {
					if !strings.Contains(res, "/") && !slices.Contains(watchedByGroup[group], res) {
						watchedByGroup[group] = append(watchedByGroup[group], res)
					}
				}
			}
		}
	}
	for group := range watchedByGroup {
		sort.Strings(watchedByGroup[group])
	}

	gotByGroup := make(map[string][]string, len(requiredCRDs))
	for _, entry := range requiredCRDs {
		gv, parseErr := schema.ParseGroupVersion(entry.groupVersion)
		require.NoError(t, parseErr)
		gotByGroup[gv.Group] = append(gotByGroup[gv.Group], entry.resources...)
		sort.Strings(gotByGroup[gv.Group])
	}
	assert.Equal(t, watchedByGroup, gotByGroup, "requiredCRDs must match all non-built-in watched resources in config/rbac/role.yaml")

	crdFiles, err := filepath.Glob(filepath.Join("..", "..", "config", "crd", "bases", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, crdFiles)

	ckoPlurals := make([]string, 0, len(crdFiles))
	for _, file := range crdFiles {
		rawCRD, readErr := os.ReadFile(file) //nolint:gosec // repository test fixture path
		require.NoError(t, readErr)
		var crd apiextensionsv1.CustomResourceDefinition
		require.NoError(t, sigsyaml.Unmarshal(rawCRD, &crd))
		assert.Equal(t, wafv1alpha1.GroupVersion.Group, crd.Spec.Group)
		served := false
		for _, v := range crd.Spec.Versions {
			if v.Name == wafv1alpha1.GroupVersion.Version && v.Served {
				served = true
			}
		}
		assert.True(t, served, "CRD %s must serve %s", crd.Name, wafv1alpha1.GroupVersion)
		ckoPlurals = append(ckoPlurals, crd.Spec.Names.Plural)
	}
	sort.Strings(ckoPlurals)
	assert.Equal(t, ckoPlurals, gotByGroup[wafv1alpha1.GroupVersion.Group])
}

func TestStartupFlagsValidation(t *testing.T) {
	newBaseConfig := func() config {
		return config{
			operatorName: "coraza-operator",
			xdsPort:      18080,
			xdsLimits:    xds.DefaultLimits(),
		}
	}

	cfg := newBaseConfig()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addStartupFlags(fs, &cfg)
	require.NoError(t, fs.Parse(nil))
	assert.Equal(t, 10*time.Second, cfg.crdCheckInterval)
	assert.Equal(t, "10s", fs.Lookup("crd-check-interval").DefValue)
	assert.NoError(t, cfg.validateStartup("default"))

	cfg = newBaseConfig()
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	addStartupFlags(fs, &cfg)
	require.NoError(t, fs.Parse([]string{"--crd-check-interval=25s"}))
	assert.Equal(t, 25*time.Second, cfg.crdCheckInterval)
	assert.NoError(t, cfg.validateStartup("default"))

	for _, bad := range []string{"0s", "500ms", "-5s"} {
		cfg = newBaseConfig()
		fs = flag.NewFlagSet("test", flag.ContinueOnError)
		addStartupFlags(fs, &cfg)
		require.NoError(t, fs.Parse([]string{"--crd-check-interval=" + bad}))
		assert.ErrorContains(t, cfg.validateStartup("default"), "must be at least 1s")
	}

	// Missing advertise address and invalid xdsLimits must fail before waiting for CRDs.
	noAddr := newBaseConfig()
	noAddr.operatorName = ""
	noAddr.crdCheckInterval = 10 * time.Second
	assert.ErrorContains(t, noAddr.validateStartup("default"), "xDS advertise address is not configured")

	badLimits := newBaseConfig()
	badLimits.crdCheckInterval = 10 * time.Second
	badLimits.xdsLimits.MaxMessageBytes = 1024
	assert.Error(t, badLimits.validateStartup("default"))
}

func TestWaitForRequiredCRDsFastPathSkipsProbeListener(t *testing.T) {
	disc := newFakeDiscovery(allRequiredDiscoveryResources())
	var logs []string
	logger := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{Verbosity: 1})

	// Pass an invalid bind address to prove the fast path never opens a listener.
	err := waitForRequiredCRDs(context.Background(), disc, "invalid-addr", 0, logger)
	require.NoError(t, err)
	assert.Empty(t, logs)
}

func TestWaitForRequiredCRDsDisabledProbeAndMidCallCancel(t *testing.T) {
	// Probe disabled ("0") while waiting must not spin or fail.
	disc := newFakeDiscovery(map[string][]string{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- waitForRequiredCRDs(ctx, disc, "0", 15*time.Millisecond, logr.Discard())
	}()
	time.Sleep(40 * time.Millisecond)
	for gv, names := range allRequiredDiscoveryResources() {
		disc.setResources(gv, names...)
	}
	require.NoError(t, <-done)
	cancel()

	// Context cancellation while blocked inside discovery call must exit cleanly.
	blockingDisc := newFakeDiscovery(nil)
	blockingDisc.blockOn = make(chan struct{})
	callCtx, cancelCall := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		callDone <- waitForRequiredCRDs(callCtx, blockingDisc, "0", time.Hour, logr.Discard())
	}()
	time.Sleep(20 * time.Millisecond)
	cancelCall()
	require.NoError(t, <-callDone)
}

func TestWaitForRequiredCRDsProbesLogsAndRecovers(t *testing.T) {
	resources := allRequiredDiscoveryResources()
	delete(resources, "networking.istio.io/v1alpha3")
	// Subresources alone must not satisfy main resource checks.
	resources["waf.k8s.coraza.io/v1alpha1"] = []string{"engines/status", "ruledata", "rulesets", "rulesources"}

	disc := newFakeDiscovery(resources)
	disc.errs["gateway.networking.k8s.io/v1"] = errors.New("temporary apiserver error")

	var (
		logMu    sync.Mutex
		infoLogs []string
	)
	// Verbosity 0 captures only Info logs, verifying unchanged ticks are suppressed to V(1).
	logger := funcr.New(func(_, args string) {
		logMu.Lock()
		infoLogs = append(infoLogs, args)
		logMu.Unlock()
	}, funcr.Options{Verbosity: 0})

	probeAddr := reserveLocalAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- waitForRequiredCRDs(ctx, disc, probeAddr, 15*time.Millisecond, logger)
	}()

	httpClient := &http.Client{Timeout: time.Second}
	healthURL := "http://" + probeAddr + "/healthz"
	readyURL := "http://" + probeAddr + "/readyz"

	require.Eventually(t, func() bool {
		code, _ := getProbe(httpClient, healthURL)
		return code == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		code, body := getProbe(httpClient, readyURL)
		return code == http.StatusInternalServerError &&
			strings.Contains(body, "waiting for required CRDs: engines.waf.k8s.coraza.io/v1alpha1, envoyfilters.networking.istio.io/v1alpha3") &&
			strings.Contains(body, "API discovery failed for: gateway.networking.k8s.io/v1")
	}, 2*time.Second, 10*time.Millisecond)

	// Let several 15ms ticks elapse unchanged; Info must not repeat.
	time.Sleep(60 * time.Millisecond)
	logMu.Lock()
	assert.Len(t, infoLogs, 1, "unchanged missing-CRD polls must not spam Info logs")
	assert.Contains(t, infoLogs[0], "discoveryFailed")
	logMu.Unlock()

	disc.setResources("waf.k8s.coraza.io/v1alpha1", "engines", "ruledata", "rulesets", "rulesources")
	disc.setResources("networking.istio.io/v1alpha3", "envoyfilters")
	disc.setResources("gateway.networking.k8s.io/v1", "gateways")

	require.NoError(t, <-done)

	logMu.Lock()
	joinedLogs := strings.Join(infoLogs, "\n")
	logMu.Unlock()
	assert.Contains(t, joinedLogs, "Waiting for required CRDs")
	assert.Contains(t, joinedLogs, "All required CRDs are available")
}

func TestWaitForRequiredCRDsStopsCleanlyOnContextCancel(t *testing.T) {
	disc := newFakeDiscovery(map[string][]string{})
	probeAddr := reserveLocalAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- waitForRequiredCRDs(ctx, disc, probeAddr, time.Hour, logr.Discard())
	}()

	httpClient := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		code, _ := getProbe(httpClient, "http://"+probeAddr+"/healthz")
		return code == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestWaitForRequiredCRDsThenStartManagerOnSameProbeAddr(t *testing.T) {
	// Start a dedicated private control plane with ZERO CRDs so waitForRequiredCRDs,
	// probe port handoff, buildCacheOptions, and SetupControllers are exercised end to end.
	env := &envtest.Environment{
		UseExistingCluster:          new(false),
		Scheme:                      scheme,
		DownloadBinaryAssets:        true,
		DownloadBinaryAssetsVersion: os.Getenv("K8S_VERSION"),
	}
	envCfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if stopErr := env.Stop(); stopErr != nil {
			t.Errorf("stop envtest: %v", stopErr)
		}
	})

	prevRegistry := metrics.Registry
	metrics.Registry = prometheus.NewRegistry()
	t.Cleanup(func() {
		metrics.Registry = prevRegistry
	})

	disc, err := discovery.NewDiscoveryClientForConfig(envCfg)
	require.NoError(t, err)

	probeAddr := reserveLocalAddr(t)
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- waitForRequiredCRDs(waitCtx, disc, probeAddr, 50*time.Millisecond, logr.Discard())
	}()

	httpClient := &http.Client{Timeout: time.Second}
	healthURL := "http://" + probeAddr + "/healthz"
	readyURL := "http://" + probeAddr + "/readyz"

	require.Eventually(t, func() bool {
		code, _ := getProbe(httpClient, healthURL)
		return code == http.StatusOK
	}, 5*time.Second, 25*time.Millisecond)

	require.Eventually(t, func() bool {
		code, body := getProbe(httpClient, readyURL)
		return code == http.StatusInternalServerError &&
			strings.Contains(body, "engines.waf.k8s.coraza.io/v1alpha1") &&
			strings.Contains(body, "envoyfilters.networking.istio.io/v1alpha3") &&
			strings.Contains(body, "gateways.gateway.networking.k8s.io/v1")
	}, 5*time.Second, 25*time.Millisecond)

	// Install Coraza, Gateway API, and Istio CRDs; waitForRequiredCRDs must
	// release probeAddr cleanly so ctrl.NewManager binds the exact same address.
	const k8sAPIApproved = "https://github.com/kubernetes-sigs/gateway-api/pull/0"
	gwCRD := minimalCRD("gateways", "gateway", "Gateway", "gateway.networking.k8s.io", "v1", apiextensionsv1.NamespaceScoped)
	gwCRD.Annotations = map[string]string{"api-approved.kubernetes.io": k8sAPIApproved}
	externalCRDs := []*apiextensionsv1.CustomResourceDefinition{
		gwCRD,
		minimalCRD("envoyfilters", "envoyfilter", "EnvoyFilter", "networking.istio.io", "v1alpha3", apiextensionsv1.NamespaceScoped),
	}
	crdOpts := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases")},
		CRDs:               externalCRDs,
		ErrorIfPathMissing: true,
		MaxTime:            10 * time.Second,
	}
	installed, err := envtest.InstallCRDs(envCfg, crdOpts)
	require.NoError(t, err)
	require.NoError(t, envtest.WaitForCRDs(envCfg, installed, crdOpts))

	require.NoError(t, <-waitDone)

	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:                  scheme,
		Controller:              ctrlconfig.Controller{CacheSyncTimeout: 5 * time.Second, SkipNameValidation: new(true)},
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          true,
		LeaderElectionID:        "crd-gate-test.waf.k8s.coraza.io",
		LeaderElectionNamespace: "default",
		Cache:                   buildCacheOptions("default"),
		Logger:                  logr.Discard(),
	})
	require.NoError(t, err)
	require.NoError(t, controller.SetupControllers(mgr, controller.Deps{
		OperatorNamespace:      "default",
		OperatorServiceAccount: "coraza-operator",
		EngineWriterGroups:     []string{"waf-admins"},
		EngineWriterUsers:      []string{"system:serviceaccount:openshift-gitops:argocd-application-controller"},
		ECDSConfig: controller.ECDSConfig{
			AdvertiseAddress: "coraza.default.svc.cluster.local:18080",
			CAPEM:            []byte("test-ca"),
		},
		AssetBaseURL: "https://coraza.default.svc.cluster.local:18080",
		MaxRules:     controller.DefaultMaxRules,
	}))
	require.NoError(t, mgr.AddHealthzCheck("healthz", healthz.Ping))
	require.NoError(t, mgr.AddReadyzCheck("readyz", healthz.Ping))

	mgrCtx, cancelMgr := context.WithCancel(context.Background())
	mgrDone := make(chan struct{})
	var mgrStartErr error
	go func() {
		mgrStartErr = mgr.Start(mgrCtx)
		close(mgrDone)
	}()
	t.Cleanup(func() {
		cancelMgr()
		<-mgrDone
		assert.NoError(t, mgrStartErr)
	})

	require.Eventually(t, func() bool {
		code, _ := getProbe(httpClient, readyURL)
		return code == http.StatusOK
	}, 10*time.Second, 25*time.Millisecond)

	// Reconcile RuleSource -> RuleSet -> Gateway -> Engine end to end.
	directClient, err := client.New(envCfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	policyKey := client.ObjectKey{Name: controller.CorazaEngineAdmissionPolicyName}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.NoError(collect, directClient.Get(t.Context(), policyKey, &admissionv1.ValidatingAdmissionPolicy{}))
		assert.NoError(collect, directClient.Get(t.Context(), policyKey, &admissionv1.ValidatingAdmissionPolicyBinding{}))
	}, 10*time.Second, 50*time.Millisecond, "admission policy and binding must exist before the first Engine is created")

	gw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "Gateway",
		"metadata":   map[string]any{"name": "test-gw", "namespace": "default"},
	}}
	require.NoError(t, directClient.Create(context.Background(), gw))
	rs := &wafv1alpha1.RuleSource{
		ObjectMeta: metav1.ObjectMeta{Name: "post-wait-source", Namespace: "default"},
		Spec:       wafv1alpha1.RuleSourceSpec{Rules: "SecRuleEngine On"},
	}
	require.NoError(t, directClient.Create(context.Background(), rs))
	rset := &wafv1alpha1.RuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "post-wait-set", Namespace: "default"},
		Spec:       wafv1alpha1.RuleSetSpec{Sources: []wafv1alpha1.SourceReference{{Name: rs.Name}}},
	}
	require.NoError(t, directClient.Create(context.Background(), rset))
	eng := &wafv1alpha1.Engine{
		ObjectMeta: metav1.ObjectMeta{Name: "post-wait-engine", Namespace: "default"},
		Spec: wafv1alpha1.EngineSpec{
			RuleSet: wafv1alpha1.RuleSetReference{Name: rset.Name},
			Target: wafv1alpha1.EngineTarget{
				Type:     wafv1alpha1.EngineTargetTypeGateway,
				Provider: wafv1alpha1.EngineTargetProviderIstio,
				Name:     "test-gw",
			},
			Driver: wafv1alpha1.DriverConfig{
				Type: wafv1alpha1.DriverTypeWasm,
				Wasm: &wafv1alpha1.WasmDriverConfig{
					URL:    "https://coraza.default.svc.cluster.local:18080/wasm/0000000000000000000000000000000000000000000000000000000000000000.wasm",
					SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
				},
			},
		},
	}
	require.NoError(t, directClient.Create(context.Background(), eng))

	require.Eventually(t, func() bool {
		var current wafv1alpha1.Engine
		if err := directClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: eng.Name}, &current); err != nil || current.Status == nil {
			return false
		}
		cond := apimeta.FindStatusCondition(current.Status.Conditions, "Ready")
		return cond != nil && cond.Status == metav1.ConditionTrue
	}, 20*time.Second, 50*time.Millisecond, "EngineReconciler did not provision Engine after CRD wait")

	t.Run("Engine admission", func(t *testing.T) {
		testEngineAdmission(t, envCfg, directClient, eng)
	})
	t.Run("admission asset drift", func(t *testing.T) {
		var policy admissionv1.ValidatingAdmissionPolicy
		require.NoError(t, directClient.Get(t.Context(), policyKey, &policy))
		policy.Spec.FailurePolicy = new(admissionv1.Ignore)
		require.NoError(t, directClient.Update(t.Context(), &policy))
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var current admissionv1.ValidatingAdmissionPolicy
			if assert.NoError(collect, directClient.Get(t.Context(), policyKey, &current)) {
				assert.Equal(collect, new(admissionv1.Fail), current.Spec.FailurePolicy)
			}
		}, 10*time.Second, 50*time.Millisecond)

		var binding admissionv1.ValidatingAdmissionPolicyBinding
		require.NoError(t, directClient.Get(t.Context(), policyKey, &binding))
		binding.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Audit}
		require.NoError(t, directClient.Update(t.Context(), &binding))
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var current admissionv1.ValidatingAdmissionPolicyBinding
			if assert.NoError(collect, directClient.Get(t.Context(), policyKey, &current)) {
				assert.Equal(collect, []admissionv1.ValidationAction{admissionv1.Deny}, current.Spec.ValidationActions)
			}
		}, 10*time.Second, 50*time.Millisecond)

		require.NoError(t, directClient.Delete(t.Context(), &binding))
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var current admissionv1.ValidatingAdmissionPolicyBinding
			if assert.NoError(collect, directClient.Get(t.Context(), policyKey, &current)) {
				assert.NotEqual(collect, binding.UID, current.UID)
				assert.Equal(collect, policyKey.Name, current.Spec.PolicyName)
			}
		}, 10*time.Second, 50*time.Millisecond)
	})
}

func testEngineAdmission(t *testing.T, cfg *rest.Config, directClient client.Client, engine *wafv1alpha1.Engine) {
	t.Helper()
	const writerGroup = "engine-admission-test-writers"
	const denial = "Engine writes are restricted to the Coraza operator service account and cluster admins"
	ctx := t.Context()
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: engine.Namespace, Name: writerGroup},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{wafv1alpha1.GroupVersion.Group},
			Resources: []string{"engines", "engines/status"},
			Verbs:     []string{"create", "update", "delete"},
		}},
	}
	require.NoError(t, directClient.Create(ctx, role))
	require.NoError(t, directClient.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: engine.Namespace, Name: writerGroup},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: writerGroup}},
	}))

	for _, identity := range []struct {
		name       string
		username   string
		group      string
		allowed    bool
		deleteOnly bool
	}{
		{name: "tenant", username: "tenant"},
		{name: "other namespace service account", username: "system:serviceaccount:other:coraza-operator"},
		{name: "operator", username: "system:serviceaccount:default:coraza-operator", allowed: true},
		{name: "cluster admins", username: "cluster-admin", group: "system:cluster-admins", allowed: true},
		{name: "masters", username: "cluster-master", group: "system:masters", allowed: true},
		{name: "namespace-controller DELETE", username: "system:serviceaccount:kube-system:namespace-controller", deleteOnly: true},
		{name: "garbage-collector DELETE", username: "system:serviceaccount:kube-system:generic-garbage-collector", deleteOnly: true},
		{name: "waf-admins (extra group)", username: "waf-user", group: "waf-admins", allowed: true},
		{name: "argocd (extra user)", username: "system:serviceaccount:openshift-gitops:argocd-application-controller", allowed: true},
	} {
		t.Run(identity.name, func(t *testing.T) {
			userConfig := rest.CopyConfig(cfg)
			userConfig.Impersonate = rest.ImpersonationConfig{UserName: identity.username, Groups: []string{writerGroup}}
			if identity.group != "" {
				userConfig.Impersonate.Groups = append(userConfig.Impersonate.Groups, identity.group)
			}
			userClient, err := client.New(userConfig, client.Options{Scheme: scheme})
			require.NoError(t, err)
			newEngine := &wafv1alpha1.Engine{
				ObjectMeta: metav1.ObjectMeta{Namespace: engine.Namespace, Name: "engine-admission-dry-run"},
				Spec:       *engine.Spec.DeepCopy(),
			}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				err := userClient.Create(t.Context(), newEngine.DeepCopy(), client.DryRunAll)
				if identity.allowed {
					assert.NoError(collect, err)
				} else if identity.deleteOnly {
					assert.ErrorContains(collect, err, denial)
				} else {
					assert.ErrorContains(collect, err, denial)
				}
			}, 10*time.Second, 50*time.Millisecond)

			var current wafv1alpha1.Engine
			require.NoError(t, directClient.Get(t.Context(), client.ObjectKeyFromObject(engine), &current))
			updated := current.DeepCopy()
			updated.Annotations = map[string]string{"engine-admission-test": "updated"}
			createErrs := []error{
				userClient.Update(t.Context(), updated, client.DryRunAll),
				userClient.Status().Update(t.Context(), current.DeepCopy(), client.DryRunAll),
			}
			deleteErr := userClient.Delete(t.Context(), &current, client.DryRunAll)
			if identity.deleteOnly {
				for _, e := range createErrs {
					assert.ErrorContains(t, e, denial)
				}
				assert.NoError(t, deleteErr)
			} else {
				for _, e := range append(createErrs, deleteErr) {
					if identity.allowed {
						assert.NoError(t, e)
					} else {
						assert.ErrorContains(t, e, denial)
					}
				}
			}
		})
	}
}

func reserveLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func getProbe(httpClient *http.Client, url string) (int, string) {
	resp, err := httpClient.Get(url) //nolint:gosec // test localhost probe endpoint
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func minimalCRD(plural, singular, kind, group, version string, scope apiextensionsv1.ResourceScope) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: plural + "." + group,
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Scope: scope,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   plural,
				Singular: singular,
				Kind:     kind,
				ListKind: kind + "List",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    version,
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: new(true),
					},
				},
			}},
		},
	}
}
