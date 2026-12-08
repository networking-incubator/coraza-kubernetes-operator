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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/utils"
)

func TestParseWAFLogCollectorAddress(t *testing.T) {
	tests := []struct {
		name     string
		address  string
		wantHost string
		wantPort string
		wantErr  bool
	}{
		{
			name:     "custom cluster domain",
			address:  "collector.telemetry.svc.corp.example:4317",
			wantHost: "collector.telemetry.svc.corp.example",
			wantPort: "4317",
		},
		{name: "not configured"},
		{name: "URL", address: "https://collector.telemetry.svc.cluster.local:4317", wantErr: true},
		{name: "IP address", address: "10.0.0.5:4317", wantErr: true},
		{name: "short Service name", address: "collector.telemetry.svc:4317", wantErr: true},
		{name: "invalid Service label", address: "123collector.telemetry.svc.cluster.local:4317", wantErr: true},
		{name: "non-numeric port", address: "collector.telemetry.svc.cluster.local:43x7", wantErr: true},
		{name: "zero port", address: "collector.telemetry.svc.cluster.local:0", wantErr: true},
		{name: "port above range", address: "collector.telemetry.svc.cluster.local:65536", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseWAFLogCollectorAddress(tt.address)
			if tt.wantErr {
				require.Error(t, got.err)
				return
			}
			require.NoError(t, got.err)
			assert.Equal(t, tt.wantHost, got.host)
			assert.Equal(t, tt.wantPort, got.port)
		})
	}
}

func TestBuildWAFAccessLogEnvoyFilter(t *testing.T) {
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "access-log-engine",
		Namespace:   "waf",
		GatewayName: "protected-gateway",
	})
	collector := parseWAFLogCollectorAddress("collector.telemetry.svc.cluster.local:4317")

	got, err := buildWAFAccessLogEnvoyFilter(engine, collector, "stable", "wasm")
	require.NoError(t, err)
	again, err := buildWAFAccessLogEnvoyFilter(engine, collector, "stable", "wasm")
	require.NoError(t, err)
	assert.Equal(t, got.Object, again.Object, "the EnvoyFilter must render deterministically")

	assert.Equal(t, "coraza-als-access-log-engine", got.GetName())
	assert.NotEqual(t, envoyFilterName(engine.Name), got.GetName())
	assert.Equal(t, engine.Namespace, got.GetNamespace())
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/managed-by": "coraza-kubernetes-operator",
		engineNameLabel:                engine.Name,
		istioRevisionLabel:             "stable",
	}, got.GetLabels())
	assert.Equal(t, "collector.telemetry.svc.cluster.local", got.GetAnnotations()[referencedServicesAnnotation])

	spec, found, err := getNestedMap(got.Object, "spec")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, []any{map[string]any{
		"group": "gateway.networking.k8s.io",
		"kind":  "Gateway",
		"name":  engine.Spec.Target.Name,
	}}, spec["targetRefs"])
	patches, found, err := unstructured.NestedSlice(got.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, patches, 1)

	patch := patches[0].(map[string]any)
	assert.Equal(t, "NETWORK_FILTER", patch["applyTo"])
	match := patch["match"].(map[string]any)
	assert.Equal(t, "GATEWAY", match["context"])
	listener := match["listener"].(map[string]any)
	filterChain := listener["filterChain"].(map[string]any)
	assert.Equal(t, hcmNetworkFilterName, filterChain["filter"].(map[string]any)["name"])

	patchSpec := patch["patch"].(map[string]any)
	assert.Equal(t, "MERGE", patchSpec["operation"])
	value := patchSpec["value"].(map[string]any)
	hcm := value["typed_config"].(map[string]any)
	loggers := hcm["access_log"].([]any)
	require.Len(t, loggers, 1)
	accessLogger := loggers[0].(map[string]any)
	assert.Equal(t, wafAccessLogLoggerName, accessLogger["name"])
	loggerConfig := accessLogger["typed_config"].(map[string]any)
	assert.Equal(t, "type.googleapis.com/envoy.extensions.access_loggers.open_telemetry.v3.OpenTelemetryAccessLogConfig", loggerConfig["@type"])
	assert.True(t, loggerConfig["disable_builtin_labels"].(bool))
	assert.NotContains(t, loggerConfig, "body")

	commonConfig := loggerConfig["common_config"].(map[string]any)
	assert.Equal(t, "V3", commonConfig["transport_api_version"])
	grpc := commonConfig["grpc_service"].(map[string]any)["envoy_grpc"].(map[string]any)
	assert.Equal(t, "outbound|4317||collector.telemetry.svc.cluster.local", grpc["cluster_name"])
	assert.Equal(t, "collector.telemetry.svc.cluster.local", grpc["authority"])

	attributes := loggerConfig["attributes"].(map[string]any)["values"].([]any)
	wantKeys := []string{"engine", "namespace", "driver_type", "waf_event", "rule_id", "action", "phase", "waf_status", "severity", "category"}
	wantValues := []string{
		engine.Name,
		engine.Namespace,
		"wasm",
		"%FILTER_STATE(wasm.io.coraza.waf.event:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.rule_id:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.action:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.phase:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.status:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.severity:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.category:PLAIN)%",
	}
	require.Len(t, attributes, len(wantKeys))
	for i, attr := range attributes {
		entry := attr.(map[string]any)
		assert.Equal(t, wantKeys[i], entry["key"])
		assert.Equal(t, wantValues[i], entry["value"].(map[string]any)["string_value"])
	}
}

func TestBuildWAFAccessLogEnvoyFilterBoundsResourceNamesAndPreservesEngineLabel(t *testing.T) {
	longName := strings.Repeat("a", 253)
	otherLongName := strings.Repeat("a", 252) + "b"
	collector := parseWAFLogCollectorAddress("collector.telemetry.svc.cluster.local:4317")

	first, err := buildWAFAccessLogEnvoyFilter(utils.NewTestEngine(utils.EngineOptions{Name: longName}), collector, "", "wasm")
	require.NoError(t, err)
	second, err := buildWAFAccessLogEnvoyFilter(utils.NewTestEngine(utils.EngineOptions{Name: otherLongName}), collector, "", "wasm")
	require.NoError(t, err)

	assert.Len(t, first.GetName(), maxEnvoyFilterNameLength)
	assert.Empty(t, validation.IsDNS1123Subdomain(first.GetName()))
	assert.NotEqual(t, first.GetName(), second.GetName())
	assert.Len(t, first.GetLabels()[engineNameLabel], maxLabelValueLength)
	assert.Empty(t, validation.IsValidLabelValue(first.GetLabels()[engineNameLabel]))

	patches, found, err := unstructured.NestedSlice(first.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	logger := patches[0].(map[string]any)["patch"].(map[string]any)["value"].(map[string]any)["typed_config"].(map[string]any)["access_log"].([]any)[0].(map[string]any)
	attributes := logger["typed_config"].(map[string]any)["attributes"].(map[string]any)["values"].([]any)
	assert.Equal(t, longName, attributes[0].(map[string]any)["value"].(map[string]any)["string_value"],
		"the Engine log attribute must not use the bounded Kubernetes label")
}
