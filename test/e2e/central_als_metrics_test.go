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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

const (
	centralALSCollectorNamespace = "coraza-central-waf-telemetry"
	centralALSCollectorAddress   = "central-waf-als-collector.coraza-central-waf-telemetry.svc.cluster.local:4317"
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
	require.NoError(t, err, "discover OpenTelemetryCollector CRD: %s", string(out))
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

func requireOperatorCollectorAddress(t *testing.T, want string) {
	t.Helper()
	deployments, err := fw.KubeClient.AppsV1().Deployments(metav1.NamespaceAll).List(t.Context(), metav1.ListOptions{
		LabelSelector: "control-plane=coraza-controller-manager",
	})
	require.NoError(t, err)
	require.Len(t, deployments.Items, 1, "expected one operator manager Deployment")

	deploymentKey := deployments.Items[0].Name
	deploymentNamespace := deployments.Items[0].Namespace
	var args []string
	require.Eventually(t, func() bool {
		deployment, getErr := fw.KubeClient.AppsV1().Deployments(deploymentNamespace).
			Get(t.Context(), deploymentKey, metav1.GetOptions{})
		if getErr != nil {
			return false
		}
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		if deployment.Status.ObservedGeneration < deployment.Generation ||
			deployment.Status.UpdatedReplicas != replicas ||
			deployment.Status.AvailableReplicas != replicas {
			return false
		}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name == "manager" {
				args = container.Args
				return true
			}
		}
		return false
	}, framework.DefaultTimeout, framework.DefaultInterval, "operator Deployment rollout")

	got := ""
	const prefix = "--waf-log-collector-address="
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			got = strings.TrimPrefix(arg, prefix)
		}
	}
	require.Equal(t, want, got,
		"set the fixture address with make cluster.kind.otel or make deploy before running this test")
}

func TestCentralALSMetricsPipeline(t *testing.T) {
	if fw.ClusterName == "external" {
		t.Skip("skipping: this test scales a shared collector; requires a dedicated KIND cluster (KIND_CLUSTER_NAME)")
	}
	if !otelCollectorCRDPresent(t) {
		t.Skip("skipping: OpenTelemetryCollector CRD absent (use make cluster.kind.otel)")
	}
	requireOperatorCollectorAddress(t, centralALSCollectorAddress)

	s := fw.NewScenario(t)
	testdata := centralALSTestdata(t)
	ns := s.GenerateNamespace("central-als")
	gwName := "gw"
	engineName := "engine"

	s.Step("apply central ALS collector fixture")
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
	// A 16-byte request-body limit with ProcessPartial makes a longer body pass as
	// inspection_reason=body_partially_inspected, published before the access log.
	s.CreateRuleSource(ns, "base", "SecRuleEngine On\nSecRequestBodyAccess On\n"+
		"SecRequestBodyLimit 16\nSecRequestBodyLimitAction ProcessPartial")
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

	s.Step("verify Engine-owned access-log EnvoyFilter exists")
	_, err := fw.DynamicClient.Resource(framework.EnvoyFilterGVR).Namespace(ns).
		Get(t.Context(), "coraza-als-"+engineName, metav1.GetOptions{})
	require.NoError(t, err)
	s.WaitForGatewayPodStable(ns, gwName)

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
	s.Step("partly inspected traffic")
	partialBody := strings.Repeat("x", 64)
	proxy.ExpectPostAllowed("/spike/", "text/plain", partialBody)
	for range 3 {
		_ = proxy.Post("/spike/", "text/plain", partialBody)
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
	assertMetricLineContainsAll(t, httpc, metricsURL,
		append([]string{`coraza_waf_incomplete_inspections_total{`, `inspection_reason="body_partially_inspected"`}, identity...)...)

	s.Step("collector outage does not break WAF traffic")
	scaleOut, err := fw.Kubectl(centralALSCollectorNamespace, "patch", "opentelemetrycollectors",
		"central-waf-als", "--type=merge", "-p", `{"spec":{"replicas":0}}`).CombinedOutput()
	require.NoError(t, err, string(scaleOut))
	require.Eventually(t, func() bool {
		out, _ := fw.Kubectl(centralALSCollectorNamespace, "get", "deploy", "central-waf-als-collector",
			"-o", "jsonpath={.status.availableReplicas}").CombinedOutput()
		return strings.TrimSpace(string(out)) == "" || strings.TrimSpace(string(out)) == "0"
	}, framework.DefaultTimeout, framework.DefaultInterval)
	proxy.ExpectAllowed("/spike/")
	proxy.ExpectStatus("/spike/?q=evilmonkey", http.StatusForbidden)
}
