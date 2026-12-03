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
	"net/http"
	"testing"
	"time"

	corazae2e "github.com/corazawaf/coraza/v3/http/e2e"
	"github.com/stretchr/testify/require"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

// upstreamSuiteTimeout bounds corazae2e.Run, whose HTTP client has no timeout, so a
// stalled port-forward fails this test instead of the whole run.
const upstreamSuiteTimeout = 3 * framework.DefaultTimeout

// TestE2E_CorazaUpstreamSuite runs Coraza's connector e2e suite against a Gateway
// whose Engine carries the suite's own directives, with go-httpbin behind it.
// The expectations come from the github.com/corazawaf/coraza/v3 version in
// go.mod, so bumping that module can change this test.
func TestE2E_CorazaUpstreamSuite(t *testing.T) {
	t.Parallel()
	s := fw.NewScenario(t)

	ns := s.GenerateNamespace("coraza-upstream-e2e")

	s.Step("create gateway")
	s.CreateGateway(ns, "gw")
	s.ExpectGatewayProgrammed(ns, "gw")

	s.Step("deploy the suite's directives")
	s.CreateRuleSource(ns, "e2e-rules", corazae2e.Directives)
	s.CreateRuleSet(ns, "ruleset", []string{"e2e-rules"}, nil)

	s.Step("create engine")
	s.CreateEngine(ns, "engine", framework.EngineOpts{
		RuleSetName: "ruleset",
		GatewayName: "gw",
	})
	s.ExpectEngineReady(ns, "engine")

	s.Step("deploy httpbin and route")
	s.CreateHTTPBinBackend(ns, "httpbin")
	s.CreateHTTPRoute(ns, "route", "gw", "httpbin")

	s.Step("set up port-forwards")
	gw := s.ProxyToGateway(ns, "gw")
	httpbin := s.ProxyToPod(ns, "app=httpbin", 8080)

	// The fail-closed bootstrap also refuses, so wait until the rules let a
	// request carrying the suite's header through.
	s.Step("wait for the rules to be active")
	gw.ExpectHeaderStatus("/", map[string]string{"coraza-e2e": "ok"}, http.StatusOK)

	s.Step("run the upstream suite")
	done := make(chan error, 1)
	go func() {
		done <- corazae2e.Run(corazae2e.Config{
			ProxiedEntrypoint: gw.URL(""),
			HttpbinEntrypoint: "localhost:" + httpbin.LocalPort(),
		})
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(upstreamSuiteTimeout):
		t.Fatalf("the upstream suite did not finish within %s", upstreamSuiteTimeout)
	}
}
