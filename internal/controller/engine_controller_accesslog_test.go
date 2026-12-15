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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	opentelemetryv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/open_telemetry/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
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
		{name: "leading-zero port", address: "collector.telemetry.svc.cluster.local:04317", wantHost: "collector.telemetry.svc.cluster.local", wantPort: "4317"},
		{name: "uppercase host", address: "Collector.telemetry.svc.cluster.local:4317", wantErr: true},
		{name: "trailing dot", address: "collector.telemetry.svc.cluster.local.:4317", wantErr: true},
		{name: "cluster-domain label too long", address: "collector.telemetry.svc." + strings.Repeat("a", 64) + ":4317", wantErr: true},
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
	patchSpec := patch["patch"].(map[string]any)
	rawFilter, err := json.Marshal(patchSpec["value"])
	require.NoError(t, err)
	var renderedFilter listenerv3.Filter
	require.NoError(t, protojson.Unmarshal(rawFilter, &renderedFilter))
	require.NoError(t, renderedFilter.ValidateAll())
	assert.Equal(t, hcmNetworkFilterName, renderedFilter.GetName())

	hcmAny := renderedFilter.GetTypedConfig()
	require.NotNil(t, hcmAny)
	var hcm hcmv3.HttpConnectionManager
	require.NoError(t, hcmAny.UnmarshalTo(&hcm))
	// This is an HCM MERGE fragment; standalone validation requires unrelated routing fields.
	loggers := hcm.GetAccessLog()
	require.Len(t, loggers, 1)
	accessLogger := loggers[0]
	require.NoError(t, accessLogger.ValidateAll())
	assert.Equal(t, wafAccessLogLoggerName, accessLogger.GetName())
	accessLoggerAny := accessLogger.GetTypedConfig()
	require.NotNil(t, accessLoggerAny)
	var renderedConfig opentelemetryv3.OpenTelemetryAccessLogConfig
	require.NoError(t, accessLoggerAny.UnmarshalTo(&renderedConfig))
	require.NoError(t, renderedConfig.ValidateAll())
	assert.True(t, renderedConfig.GetDisableBuiltinLabels())
	assert.Nil(t, renderedConfig.GetBody())
	commonConfig := renderedConfig.GetCommonConfig()
	require.NotNil(t, commonConfig)
	assert.Equal(t, corev3.ApiVersion_V3, commonConfig.GetTransportApiVersion())
	grpcService := commonConfig.GetGrpcService()
	require.NotNil(t, grpcService)
	grpc := grpcService.GetEnvoyGrpc()
	require.NotNil(t, grpc)
	assert.Equal(t, "coraza-waf-access", commonConfig.GetLogName())
	assert.Equal(t, "outbound|4317||collector.telemetry.svc.cluster.local", grpc.GetClusterName())
	assert.Equal(t, "collector.telemetry.svc.cluster.local", grpc.GetAuthority())

	attributes := renderedConfig.GetAttributes().GetValues()
	wantKeys := []string{
		"engine", "namespace", "driver_type", "waf_event", "rule_id", "action", "phase", "waf_status", "severity", "category",
		"inspection_complete", "inspection_reason", "terminal_outcome",
	}
	wantValues := []string{
		engine.Name,
		engine.Namespace,
		"wasm",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.event:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.rule_id:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.action:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.phase:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.status:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.severity:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.category:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.inspection_complete:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.inspection_reason:PLAIN)%",
		"%FILTER_STATE(wasm.io.coraza.waf.v1.terminal_outcome:PLAIN)%",
	}
	require.Len(t, attributes, len(wantKeys))
	for i, attr := range attributes {
		assert.Equal(t, wantKeys[i], attr.GetKey())
		assert.Equal(t, wantValues[i], attr.GetValue().GetStringValue())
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

	boundaryName := strings.Repeat("a", 63) + "." +
		strings.Repeat("b", 63) + "." +
		strings.Repeat("c", 63) + "." +
		strings.Repeat("d", 40) + "." +
		strings.Repeat("e", 20)
	boundary, err := buildWAFAccessLogEnvoyFilter(
		utils.NewTestEngine(utils.EngineOptions{Name: boundaryName}), collector, "", "wasm")
	require.NoError(t, err)
	assert.Empty(t, validation.IsDNS1123Subdomain(boundary.GetName()),
		"truncation at a dot must not leave a dot immediately before the hash")
}

type accessLogStatusErrorClient struct {
	client.Client
	err error
}

func (c *accessLogStatusErrorClient) Status() client.StatusWriter {
	return accessLogStatusErrorWriter{StatusWriter: c.Client.Status(), err: c.err}
}

type accessLogStatusErrorWriter struct {
	client.StatusWriter
	err error
}

func (w accessLogStatusErrorWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return w.err
}

func TestObservabilityReadyStatusPatchFailuresLeaveEngineUnchanged(t *testing.T) {
	engine := utils.NewTestEngine(utils.EngineOptions{
		Name:        "status-error-engine",
		Namespace:   "waf",
		GatewayName: "protected-gateway",
	})
	engine.Generation = 1
	engine.Status = &wafv1alpha1.EngineStatus{Conditions: []metav1.Condition{{
		Type: conditionObservabilityReady, Status: metav1.ConditionTrue,
		ObservedGeneration: engine.Generation, Reason: "AccessLogReady",
		Message: "logger configured", LastTransitionTime: metav1.Now(),
	}}}
	before := engine.DeepCopy()
	reconciler := &EngineReconciler{Client: &accessLogStatusErrorClient{
		Client: k8sClient,
		err:    errors.New("injected status patch failure"),
	}}

	err := reconciler.setObservabilityReady(context.Background(), engine, metav1.ConditionFalse,
		"AccessLogProvisioningFailed", "logger apply failed")
	require.ErrorContains(t, err, "injected status patch failure")
	assert.Equal(t, before.Status, engine.Status, "a failed condition set must not mutate the caller")

	err = reconciler.clearObservabilityReady(context.Background(), engine)
	require.ErrorContains(t, err, "injected status patch failure")
	assert.Equal(t, before.Status, engine.Status, "a failed condition clear must not mutate the caller")
}
