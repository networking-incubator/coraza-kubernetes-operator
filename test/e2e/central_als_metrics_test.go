//go:build e2e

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

package e2e

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

const (
	centralALSCollectorNamespace = "coraza-central-waf-telemetry"
	centralALSCollectorService   = "central-waf-als-collector.coraza-central-waf-telemetry.svc.cluster.local"
)

func centralALSTestdata(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "testdata", "central-als")
}

func otelCollectorCRDPresent(t *testing.T) bool {
	t.Helper()
	out, err := fw.Kubectl("", "api-resources", "--api-group=opentelemetry.io").CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "opentelemetrycollectors")
}

func assertMetricLineContainsAll(t *testing.T, httpc *http.Client, url string, substrs ...string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		resp, err := httpc.Get(url)
		if !assert.NoError(collect, err) {
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if !assert.NoError(collect, readErr, "read metrics response body") {
			return
		}
		if !assert.NoError(collect, closeErr, "close metrics response body") {
			return
		}
		if !assert.Equal(collect, http.StatusOK, resp.StatusCode) {
			return
		}
		for _, line := range strings.Split(string(body), "\n") {
			allMatch := true
			for _, substr := range substrs {
				if !strings.Contains(line, substr) {
					allMatch = false
					break
				}
			}
			if allMatch {
				return
			}
		}
		assert.Fail(collect, fmt.Sprintf("no single metric line contains all of %v", substrs))
	}, framework.WasmEnforcementTimeout, framework.DefaultInterval)
}

func engineCondition(t *testing.T, namespace, name, conditionType string) map[string]any {
	t.Helper()
	engine, err := fw.DynamicClient.Resource(framework.EngineGVR).Namespace(namespace).Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	conditions, found, err := unstructured.NestedSlice(engine.Object, "status", "conditions")
	require.NoError(t, err)
	require.True(t, found)
	for _, condition := range conditions {
		entry := condition.(map[string]any)
		if entry["type"] == conditionType {
			return entry
		}
	}
	require.FailNow(t, "Engine condition is missing", "condition %s is absent", conditionType)
	return nil
}

func accessLogEnvoyFilter(t *testing.T, namespace, engineName string) *unstructured.Unstructured {
	t.Helper()
	filter, err := fw.DynamicClient.Resource(framework.EnvoyFilterGVR).Namespace(namespace).
		Get(t.Context(), "coraza-als-"+engineName, metav1.GetOptions{})
	require.NoError(t, err)
	return filter
}

func TestCentralALSMetricsPipeline(t *testing.T) {
	if fw.ClusterName == "external" {
		t.Skip("skipping: this test scales a shared collector; requires a dedicated KIND cluster (KIND_CLUSTER_NAME)")
	}
	if !otelCollectorCRDPresent(t) {
		t.Skip("skipping: OpenTelemetryCollector CRD absent (use make cluster.kind.otel)")
	}

	s := fw.NewScenario(t)
	testdata := centralALSTestdata(t)
	ns := s.GenerateNamespace("central-als")
	gwName := "gw"
	engineName := "engine"

	s.Step("apply central ALS collector fixture (no hostPath)")
	s.ApplyManifest("", filepath.Join(testdata, "00-namespace.yaml"))
	s.ApplyManifest("", filepath.Join(testdata, "10-otel-collector.yaml"))
	require.Eventually(t, func() bool {
		out, err := fw.Kubectl(centralALSCollectorNamespace, "get", "pods",
			"-l", "app.kubernetes.io/name=central-waf-als-collector",
			"-o", "jsonpath={.items[0].status.conditions[?(@.type==\"Ready\")].status}").CombinedOutput()
		return err == nil && strings.TrimSpace(string(out)) == "True"
	}, framework.DefaultTimeout, framework.DefaultInterval, "central collector Ready")

	s.Step("create Gateway and WAF Engine")
	s.CreateGateway(ns, gwName)
	s.ExpectGatewayProgrammed(ns, gwName)
	s.CreateRuleSource(ns, "base", `SecRuleEngine On`)
	s.CreateRuleSource(ns, "block", `SecRule ARGS_GET:q "@contains evilmonkey" "id:3001,phase:1,deny,status:403,severity:'CRITICAL',tag:'attack-other',msg:'spike block'"`)
	s.CreateRuleSet(ns, "ruleset", []string{"base", "block"}, nil)
	s.CreateEngine(ns, engineName, framework.EngineOpts{
		RuleSetName:         "ruleset",
		GatewayName:         gwName,
		EnableObservability: true,
	})
	s.ExpectEngineReady(ns, engineName)
	s.ExpectCondition(ns, engineName, framework.EngineGVR, "ObservabilityReady", "True")
	condition := engineCondition(t, ns, engineName, "ObservabilityReady")
	assert.Equal(t, "AccessLogReady", condition["reason"])

	s.Step("verify Engine-owned access-log EnvoyFilter")
	filter := accessLogEnvoyFilter(t, ns, engineName)
	assert.Equal(t, engineName, filter.GetLabels()["waf.k8s.coraza.io/engine-name"])
	patches, found, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, patches, 1)
	patch := patches[0].(map[string]any)
	assert.Equal(t, "NETWORK_FILTER", patch["applyTo"])
	assert.Equal(t, "MERGE", patch["patch"].(map[string]any)["operation"])
	value := patch["patch"].(map[string]any)["value"].(map[string]any)
	hcm := value["typed_config"].(map[string]any)
	logger := hcm["access_log"].([]any)[0].(map[string]any)["typed_config"].(map[string]any)
	grpc := logger["common_config"].(map[string]any)["grpc_service"].(map[string]any)["envoy_grpc"].(map[string]any)
	assert.Equal(t, "outbound|4317||"+centralALSCollectorService, grpc["cluster_name"])
	assert.Equal(t, centralALSCollectorService, grpc["authority"])
	s.WaitForGatewayPodStable(ns, gwName)

	s.Step("architectural asserts: no OTC sidecar / inject / hostPath volume on Gateway path")
	otcGVR := schema.GroupVersionResource{Group: "opentelemetry.io", Version: "v1beta1", Resource: "opentelemetrycollectors"}
	list, err := fw.DynamicClient.Resource(otcGVR).Namespace(ns).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	for _, item := range list.Items {
		assert.False(t, strings.HasPrefix(item.GetName(), "coraza-otc-"),
			"operator must not create per-Engine OTC %s/%s", ns, item.GetName())
	}
	gwObj, err := fw.DynamicClient.Resource(framework.GatewayGVR).Namespace(ns).Get(t.Context(), gwName, metav1.GetOptions{})
	require.NoError(t, err)
	ann, _ := unstructuredNestedString(gwObj.Object, "spec", "infrastructure", "annotations", "sidecar.opentelemetry.io/inject")
	assert.Empty(t, ann, "Gateway must not have OTC inject annotation")

	gwPods, err := fw.KubeClient.CoreV1().Pods(ns).List(t.Context(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("gateway.networking.k8s.io/gateway-name=%s", gwName),
	})
	require.NoError(t, err)
	require.NotEmpty(t, gwPods.Items, "expected at least one Gateway pod")
	for _, pod := range gwPods.Items {
		for _, vol := range pod.Spec.Volumes {
			assert.Nil(t, vol.HostPath, "Gateway pod %s/%s must not have hostPath volume %q", ns, pod.Name, vol.Name)
		}
	}

	s.Step("deploy backend and route")
	s.CreateEchoBackend(ns, "echo")
	s.CreateHTTPRoute(ns, "route", gwName, "echo")

	proxy := s.ProxyToGateway(ns, gwName)
	s.Step("allow + block traffic")
	proxy.ExpectAllowed("/spike/")
	for range 8 {
		_ = proxy.Get("/spike/")
	}
	proxy.ExpectStatus("/spike/?q=evilmonkey", http.StatusForbidden)
	for range 3 {
		_ = proxy.Get("/spike/?q=evilmonkey")
	}

	s.Step("scrape central collector metrics")
	collectorProxy := s.ProxyToPod(centralALSCollectorNamespace, "app.kubernetes.io/name=central-waf-als-collector", 9090)
	metricsURL := fmt.Sprintf("http://localhost:%s/metrics", collectorProxy.LocalPort())
	httpc := &http.Client{Timeout: framework.DefaultTimeout}
	// The collector infers pass for Gateway access logs without a WAF outcome;
	// this is not an exact count of WAF evaluations.
	identity := []string{`engine="` + engineName + `"`, `namespace="` + ns + `"`, `driver_type="wasm"`}
	assertMetricLineContainsAll(t, httpc, metricsURL,
		append([]string{`coraza_waf_requests_total{`, `outcome="pass"`}, identity...)...)
	assertMetricLineContainsAll(t, httpc, metricsURL,
		append([]string{`coraza_waf_requests_total{`, `outcome="block"`}, identity...)...)
	assertMetricLineContainsAll(t, httpc, metricsURL,
		append([]string{`coraza_waf_blocked_requests_total{`}, identity...)...)

	s.Step("collector outage does not break WAF traffic")
	scaleOut, err := fw.Kubectl(centralALSCollectorNamespace, "scale", "deploy/central-waf-als-collector", "--replicas=0").CombinedOutput()
	require.NoError(t, err, string(scaleOut))
	s.OnCleanup(func() {
		out, err := fw.Kubectl(centralALSCollectorNamespace, "scale", "deploy/central-waf-als-collector", "--replicas=1").CombinedOutput()
		if err != nil {
			// One cheap retry (scale is idempotent) before failing loudly.
			out, err = fw.Kubectl(centralALSCollectorNamespace, "scale", "deploy/central-waf-als-collector", "--replicas=1").CombinedOutput()
		}
		if err != nil {
			t.Errorf("cleanup: failed to restore central-waf-als-collector replicas: %v: %s", err, string(out))
		}
	})
	require.Eventually(t, func() bool {
		out, _ := fw.Kubectl(centralALSCollectorNamespace, "get", "deploy", "central-waf-als-collector",
			"-o", "jsonpath={.status.availableReplicas}").CombinedOutput()
		return strings.TrimSpace(string(out)) == "" || strings.TrimSpace(string(out)) == "0"
	}, framework.DefaultTimeout, framework.DefaultInterval)
	proxy.ExpectAllowed("/spike/")
	proxy.ExpectStatus("/spike/?q=evilmonkey", http.StatusForbidden)
}

func TestCentralALSMetricsUnconfiguredDoesNotBlockWAF(t *testing.T) {
	s := fw.NewScenario(t)
	ns := s.GenerateNamespace("als-unconfigured")

	s.Step("create Gateway and observability-enabled WAF with default collector settings")
	s.CreateGateway(ns, "gw")
	s.ExpectGatewayProgrammed(ns, "gw")
	s.CreateRuleSource(ns, "base", `SecRuleEngine On`)
	s.CreateRuleSource(ns, "block", `SecRule ARGS_GET:q "@contains evilmonkey" "id:3002,phase:1,deny,status:403,severity:'CRITICAL',tag:'attack-other',msg:'unconfigured block'"`)
	s.CreateRuleSet(ns, "ruleset", []string{"base", "block"}, nil)
	s.CreateEngine(ns, "engine", framework.EngineOpts{
		RuleSetName:         "ruleset",
		GatewayName:         "gw",
		EnableObservability: true,
	})
	s.ExpectEngineReady(ns, "engine")
	s.ExpectCondition(ns, "engine", framework.EngineGVR, "ObservabilityReady", "False")
	condition := engineCondition(t, ns, "engine", "ObservabilityReady")
	assert.Equal(t, "CollectorNotConfigured", condition["reason"])

	_, err := fw.DynamicClient.Resource(framework.EnvoyFilterGVR).Namespace(ns).
		Get(t.Context(), "coraza-als-engine", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "no WAF access-log EnvoyFilter should be applied without a collector address, got: %v", err)

	s.CreateEchoBackend(ns, "echo")
	s.CreateHTTPRoute(ns, "route", "gw", "echo")
	proxy := s.ProxyToGateway(ns, "gw")
	s.Step("WAF remains active while optional access logging is unconfigured")
	proxy.ExpectAllowed("/unconfigured/")
	proxy.ExpectStatus("/unconfigured/?q=evilmonkey", http.StatusForbidden)
}

func unstructuredNestedString(obj map[string]any, fields ...string) (string, bool) {
	cur := any(obj)
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = m[f]
		if !ok {
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}
