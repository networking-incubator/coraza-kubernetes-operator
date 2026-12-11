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

// TODO: move this into perf test suite when ready: https://github.com/networking-incubator/coraza-kubernetes-operator/issues/115

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

// TestHighThroughput sends many concurrent requests to verify that
// WAF rules are consistently enforced under load.
func TestHighThroughput(t *testing.T) {
	t.Parallel()
	s := fw.NewScenario(t)

	ns := s.GenerateNamespace("high-throughput")

	s.Step("create gateway")
	s.CreateGateway(ns, "gw")
	s.ExpectGatewayProgrammed(ns, "gw")

	s.Step("deploy rules")
	s.CreateRuleSource(ns, "base-rules", `SecRuleEngine On`)
	s.CreateRuleSource(ns, "block-rules", framework.SimpleBlockRule(12001, "blocked"))
	s.CreateRuleSet(ns, "ruleset", []string{"base-rules", "block-rules"}, nil)

	s.CreateEngine(ns, "engine", framework.EngineOpts{
		RuleSetName: "ruleset",
		GatewayName: "gw",
	})
	s.ExpectEngineReady(ns, "engine")

	s.CreateEchoBackend(ns, "echo")
	s.CreateHTTPRoute(ns, "route", "gw", "echo")

	gw := s.ProxyToGateway(ns, "gw")

	// Wait for WAF to be ready
	gw.ExpectBlocked("/?test=blocked")
	gw.ExpectAllowed("/?test=safe")

	s.Step("send 100 concurrent blocked requests")
	var blockedCount atomic.Int32
	var blockedErrors atomic.Int32

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			result := gw.Get(fmt.Sprintf("/?test=blocked&req=%d", i))
			if result.Err != nil {
				blockedErrors.Add(1)
				return
			}
			if result.StatusCode == http.StatusForbidden {
				blockedCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	t.Logf("Blocked requests: %d/100, errors: %d", blockedCount.Load(), blockedErrors.Load())
	successfulBlocked := int32(100) - blockedErrors.Load()
	assert.Equal(t, successfulBlocked, blockedCount.Load(),
		"all non-error blocked requests must return 403; WAF enforcement is deterministic")

	s.Step("send 100 concurrent allowed requests")
	var allowedCount atomic.Int32
	var allowedErrors atomic.Int32

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			result := gw.Get(fmt.Sprintf("/?test=safe&req=%d", i))
			if result.Err != nil {
				allowedErrors.Add(1)
				return
			}
			if result.StatusCode == http.StatusOK {
				allowedCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	t.Logf("Allowed requests: %d/100, errors: %d", allowedCount.Load(), allowedErrors.Load())
	successfulAllowed := int32(100) - allowedErrors.Load()
	assert.Equal(t, successfulAllowed, allowedCount.Load(),
		"all non-error allowed requests must return 200; WAF enforcement is deterministic")
}

// TestMixedTrafficLoad sends a mix of blocked and allowed requests
// concurrently to verify consistent WAF behavior.
func TestMixedTrafficLoad(t *testing.T) {
	t.Parallel()
	s := fw.NewScenario(t)

	ns := s.GenerateNamespace("mixed-load")

	s.Step("create gateway")
	s.CreateGateway(ns, "gw")
	s.ExpectGatewayProgrammed(ns, "gw")

	s.Step("deploy multiple rules")
	s.CreateRuleSource(ns, "base-rules", `SecRuleEngine On`)
	s.CreateRuleSource(ns, "block-rules", `
SecRule ARGS:attack "@contains sqli" "id:12101,phase:2,deny,status:403,msg:'SQL injection'"
SecRule ARGS:attack "@contains xss" "id:12102,phase:2,deny,status:403,msg:'XSS'"
SecRule ARGS:attack "@contains rce" "id:12103,phase:2,deny,status:403,msg:'RCE'"
`)
	s.CreateRuleSet(ns, "ruleset", []string{"base-rules", "block-rules"}, nil)

	s.CreateEngine(ns, "engine", framework.EngineOpts{
		RuleSetName: "ruleset",
		GatewayName: "gw",
	})
	s.ExpectEngineReady(ns, "engine")

	s.CreateEchoBackend(ns, "echo")
	s.CreateHTTPRoute(ns, "route", "gw", "echo")

	gw := s.ProxyToGateway(ns, "gw")

	// Wait for WAF to be ready
	gw.ExpectBlocked("/?attack=sqli")
	gw.ExpectAllowed("/?safe=true")

	s.Step("send mixed traffic")

	type result struct {
		path         string
		expected     int
		actual       int
		err          error
		responseTime time.Duration
	}

	requests := []struct {
		path     string
		expected int
	}{
		{"/?attack=sqli", http.StatusForbidden},
		{"/?attack=xss", http.StatusForbidden},
		{"/?attack=rce", http.StatusForbidden},
		{"/?safe=true", http.StatusOK},
		{"/?param=value", http.StatusOK},
		{"/api/data", http.StatusOK},
	}

	var wg sync.WaitGroup
	results := make(chan result, len(requests)*20)

	// Send each request type 20 times concurrently
	for _, req := range requests {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(path string, expected int) {
				defer wg.Done()
				start := time.Now()
				r := gw.Get(path)
				results <- result{
					path:         path,
					expected:     expected,
					actual:       r.StatusCode,
					err:          r.Err,
					responseTime: time.Since(start),
				}
			}(req.path, req.expected)
		}
	}

	wg.Wait()
	close(results)

	s.Step("analyze results")
	var correct, incorrect, errors int
	var totalTime time.Duration

	for r := range results {
		if r.err != nil {
			errors++
			continue
		}
		totalTime += r.responseTime
		if r.actual == r.expected {
			correct++
		} else {
			incorrect++
			t.Logf("Unexpected result: %s expected %d, got %d", r.path, r.expected, r.actual)
		}
	}

	total := correct + incorrect + errors
	t.Logf("Results: %d/%d correct (%.1f%%), %d errors, avg response time: %v",
		correct, total, float64(correct)/float64(total)*100,
		errors, totalTime/time.Duration(total))

	nonErrorTotal := correct + incorrect
	if nonErrorTotal > 0 {
		require.Equal(t, nonErrorTotal, correct,
			"all non-error requests must match expected status; WAF enforcement is deterministic")
	}
}

// TestSustainedLoad sends requests over a sustained period to verify
// WAF stability over time.
func TestSustainedLoad(t *testing.T) {
	t.Parallel()
	s := fw.NewScenario(t)

	ns := s.GenerateNamespace("sustained-load")

	s.Step("create gateway")
	s.CreateGateway(ns, "gw")
	s.ExpectGatewayProgrammed(ns, "gw")

	s.Step("deploy rules")
	s.CreateRuleSource(ns, "base-rules", `SecRuleEngine On`)
	s.CreateRuleSource(ns, "block-rules", framework.SimpleBlockRule(12201, "blocked"))
	s.CreateRuleSet(ns, "ruleset", []string{"base-rules", "block-rules"}, nil)

	s.CreateEngine(ns, "engine", framework.EngineOpts{
		RuleSetName: "ruleset",
		GatewayName: "gw",
	})
	s.ExpectEngineReady(ns, "engine")

	s.CreateEchoBackend(ns, "echo")
	s.CreateHTTPRoute(ns, "route", "gw", "echo")

	gw := s.ProxyToGateway(ns, "gw")

	// The fail-closed bootstrap also returns 403, so prove the WAF is active
	// with a request it must allow before trusting a 403 as a WAF verdict.
	gw.ExpectAllowed("/?test=safe")
	gw.ExpectBlocked("/?test=blocked")

	s.Step("send sustained load for 10 seconds")
	duration := 10 * time.Second
	deadline := time.Now().Add(duration)

	var blockedCorrect, allowedCorrect, total, connErrors atomic.Int32
	var mu sync.Mutex
	unexpected := map[string]int{} // "path -> status" counts, for the failure message
	var wg sync.WaitGroup

	// Worker pool of 10 concurrent requesters
	for w := 0; w < 10; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				path, want, correct := "/?test=safe", http.StatusOK, &allowedCorrect
				if total.Add(1)%2 == 0 {
					path, want, correct = "/?test=blocked", http.StatusForbidden, &blockedCorrect
				}

				result := gw.Get(path)
				switch {
				case result.Err != nil:
					connErrors.Add(1)
				case result.StatusCode == want:
					correct.Add(1)
				default:
					mu.Lock()
					unexpected[fmt.Sprintf("%s -> %d", path, result.StatusCode)]++
					mu.Unlock()
				}
			}
		}()
	}

	wg.Wait()

	correctTotal := blockedCorrect.Load() + allowedCorrect.Load()
	t.Logf("Sustained load: %d total, %d correct, %d errors, blocked=%d, allowed=%d",
		total.Load(), correctTotal, connErrors.Load(),
		blockedCorrect.Load(), allowedCorrect.Load())

	assert.Empty(t, unexpected,
		"all non-error requests must match expected status; WAF enforcement is deterministic")
}
