//go:build integration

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

package integration

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

// TestCorazaControllerMetrics verifies that the operator's coraza_* metrics
// are exposed on the operator's authenticated HTTPS metrics endpoint.
func TestCorazaControllerMetrics(t *testing.T) {
	t.Parallel()
	s := fw.NewScenario(t)
	operatorNamespace := framework.OperatorNamespace()

	// -------------------------------------------------------------------------
	// Port-forward to the operator pod metrics port
	// -------------------------------------------------------------------------

	s.Step("port-forward to operator metrics")
	proxy := s.ProxyToPod(operatorNamespace, operatorSelector, metricsPort)
	metricsURL := fmt.Sprintf("https://localhost:%s/metrics", proxy.LocalPort())

	// Wait for the TLS endpoint to accept connections through the port-forward.
	tlsClient := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec // test against self-signed cert
			},
		},
	}
	require.Eventually(t, func() bool {
		resp, err := tlsClient.Get(metricsURL)
		if err != nil {
			return false
		}
		defer func() {
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}()
		return true
	}, framework.DefaultTimeout, framework.DefaultInterval,
		"metrics endpoint not reachable via port-forward at %s", metricsURL,
	)

	// -------------------------------------------------------------------------
	// Obtain a service account token for authentication
	// -------------------------------------------------------------------------

	s.Step("obtain service account token")
	cmd := fw.Kubectl(operatorNamespace, "create", "token",
		"coraza-kubernetes-operator", "--duration=30m")
	tokenBytes, err := cmd.Output()
	require.NoError(t, err, "create service account token")
	token := strings.TrimSpace(string(tokenBytes))
	require.NotEmpty(t, token, "token should not be empty")

	// -------------------------------------------------------------------------
	// Helper: fetch metrics with authentication
	// -------------------------------------------------------------------------

	fetchMetrics := func(collect *assert.CollectT) string {
		req, err := http.NewRequest(http.MethodGet, metricsURL, nil)
		if !assert.NoError(collect, err) {
			return ""
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := tlsClient.Do(req)
		if !assert.NoError(collect, err) {
			return ""
		}
		// Always drain then close the body so the keep-alive connection is reused
		// across EventuallyWithT iterations. Without draining, each iteration opens
		// a new TCP connection and the port-forward connection backlog can be exhausted.
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		// A truncated body must fail the tick, or callers skip their assertions.
		if !assert.NoError(collect, err) {
			return ""
		}

		assert.Equal(collect, http.StatusOK, resp.StatusCode,
			"expected 200 for authenticated metrics request, got %d", resp.StatusCode)
		assert.NotEmpty(collect, body, "empty metrics response")
		return string(body)
	}

	// -------------------------------------------------------------------------
	// Create resources and verify Engine + RuleSet metrics appear
	// -------------------------------------------------------------------------

	s.Step("create Engine and RuleSet, verify metrics appear")
	t.Run("coraza_engine and coraza_ruleset metrics appear after resource creation", func(t *testing.T) {
		ns := s.GenerateNamespace("metrics-engine")

		s.CreateRuleSource(ns, "metrics-rs-source", `SecRuleEngine DetectionOnly`)
		s.CreateRuleSet(ns, "metrics-ruleset", []string{"metrics-rs-source"}, nil)

		s.CreateEngine(ns, "metrics-engine", framework.EngineOpts{
			RuleSetName: "metrics-ruleset",
			GatewayName: "non-existent-gateway",
		})

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			body := fetchMetrics(collect)
			if body == "" {
				return
			}
			hasEngineMetric := strings.Contains(body, "coraza_engine_info") ||
				strings.Contains(body, "coraza_engines")
			assert.True(collect, hasEngineMetric,
				"expected coraza_engine_info or coraza_engines metric after Engine creation")

			hasRulesetMetric := strings.Contains(body, "coraza_ruleset_info") ||
				strings.Contains(body, "coraza_rulesets")
			assert.True(collect, hasRulesetMetric,
				"expected coraza_ruleset_info or coraza_rulesets metric after RuleSet creation")

			for _, name := range []string{
				"coraza_rulesource_validations_total",
				"coraza_ruleset_validations_total",
				"coraza_ruleset_validation_duration_seconds_count",
			} {
				series := fmt.Sprintf(`%s{namespace=%q,outcome="valid"}`, name, ns)
				value, ok := metricSample(body, series)
				if assert.True(collect, ok, "expected %s to be exposed", series) {
					assert.GreaterOrEqual(collect, value, 1.0, "%s", series)
				}
			}
		}, framework.DefaultTimeout, framework.DefaultInterval)
	})

	// A gRPC request without a bearer token is rejected and counted.
	s.Step("send an unauthenticated ECDS request, verify the auth failure metric")
	t.Run("coraza_xds_auth_failures_total counts a request without a token", func(t *testing.T) {
		xds := s.ProxyToPod(operatorNamespace, operatorSelector, xdsPort)
		h2 := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test against self-signed cert
				ForceAttemptHTTP2: true,
			},
		}
		// The only ECDS gRPC method the listener serves.
		url := fmt.Sprintf("https://localhost:%s/envoy.service.extension.v3.ExtensionConfigDiscoveryService/StreamExtensionConfigs", xds.LocalPort())

		series := `coraza_xds_auth_failures_total{result="error"}`
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			// The counter is global to the operator, so compare against this
			// tick's baseline: an earlier failure must not satisfy the check.
			before := fetchMetrics(collect)
			if before == "" {
				return
			}
			baseline, _ := metricSample(before, series)

			req, err := http.NewRequest(http.MethodPost, url, nil)
			if !assert.NoError(collect, err) {
				return
			}
			req.Header.Set("Content-Type", "application/grpc")
			resp, err := h2.Do(req)
			if !assert.NoError(collect, err) {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			body := fetchMetrics(collect)
			if body == "" {
				return
			}
			value, ok := metricSample(body, series)
			if assert.True(collect, ok, "expected %s to be exposed", series) {
				assert.Greater(collect, value, baseline, "%s", series)
			}
		}, framework.DefaultTimeout, framework.DefaultInterval)
	})

	// -------------------------------------------------------------------------
	// Serve an Engine to a Gateway and verify the xDS serving-plane metrics
	// -------------------------------------------------------------------------

	s.Step("serve an Engine to a Gateway, verify xDS metrics")
	t.Run("coraza_xds metrics report a Gateway being served", func(t *testing.T) {
		ns := s.GenerateNamespace("metrics-xds")

		s.CreateGateway(ns, "gw")
		s.ExpectGatewayProgrammed(ns, "gw")

		s.CreateRuleSource(ns, "base-rules", `SecRuleEngine On`)
		s.CreateRuleSource(ns, "block-rules",
			`SecRule ARGS|REQUEST_URI "@contains xdsmetrics" "id:5201,phase:2,deny,status:403,msg:'xDS metrics'"`)
		s.CreateRuleSet(ns, "ruleset", []string{"base-rules", "block-rules"}, nil)
		s.CreateEngine(ns, "engine", framework.EngineOpts{
			RuleSetName: "ruleset",
			GatewayName: "gw",
		})
		s.ExpectEngineReady(ns, "engine")

		s.CreateEchoBackend(ns, "echo")
		s.CreateHTTPRoute(ns, "route", "gw", "echo")

		// The Gateway enforces the rules only once its proxy accepted the
		// ECDS configuration, so its stream is open and acknowledged.
		gw := s.ProxyToGateway(ns, "gw")
		gw.ExpectBlocked("/?test=xdsmetrics")
		gw.ExpectAllowed("/?test=safe")

		// The test cluster runs one operator replica, so the scraped pod is
		// the one serving the Gateway.
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			body := fetchMetrics(collect)
			if body == "" {
				return
			}
			atLeast := map[string]float64{
				"coraza_xds_streams_active":   1,
				"coraza_xds_streams_admitted": 1,
				"coraza_xds_max_streams":      1,
				"coraza_xds_acks_total":       1,
				"coraza_xds_responses_total":  1,
			}
			for series, minimum := range atLeast {
				value, ok := metricSample(body, series)
				if assert.True(collect, ok, "expected %s to be exposed", series) {
					assert.GreaterOrEqual(collect, value, minimum, "%s", series)
				}
			}

			// Exported at 0 from start, so every value must be present.
			for _, cause := range []string{"lifetime_expired", "revoked", "revalidate_failed", "resubscribe", "other"} {
				series := fmt.Sprintf(`coraza_xds_stream_closes_total{cause=%q}`, cause)
				_, ok := metricSample(body, series)
				assert.True(collect, ok, "expected %s to be exposed", series)
			}
			for _, result := range []string{"success", "error"} {
				series := fmt.Sprintf(`coraza_xds_token_review_duration_seconds_count{result=%q}`, result)
				_, ok := metricSample(body, series)
				assert.True(collect, ok, "expected %s to be exposed", series)
			}

			verified, ok := metricSample(body, "coraza_xds_serving_cert_verified")
			if assert.True(collect, ok, "expected coraza_xds_serving_cert_verified to be exposed") {
				assert.Equal(collect, 1.0, verified, "the cached CA must verify the serving certificate")
			}
		}, framework.DefaultTimeout, framework.DefaultInterval)
	})
}

// metricSample returns the value of one series from a Prometheus text
// exposition. series is the metric name with its labels as exposed, for
// example `coraza_xds_stream_closes_total{cause="other"}`.
func metricSample(body, series string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(line, series+" ")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		value, err := strconv.ParseFloat(fields[0], 64)
		return value, err == nil
	}
	return 0, false
}
