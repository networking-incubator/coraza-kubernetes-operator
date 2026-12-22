//go:build conformance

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

package conformance

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/coreruleset/go-ftw/v2/config"
	"github.com/coreruleset/go-ftw/v2/output"
	"github.com/coreruleset/go-ftw/v2/runner"
	"github.com/coreruleset/go-ftw/v2/test"
	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	// rulesetName matches the default from kubectl-coraza / tools/corerulesetgen (default-ruleset).
	rulesetName = "default-ruleset"

	// gwName defines the gateway name for this test
	gwName = "gateway-conformance"

	// request999RuleSource is the CRS patch-only RuleSource annotated for skip-validation.
	request999RuleSource = "request-999-common-exceptions-after"
)

// TestCoreRuleSetConformance executes a Coreruleset conformance test. It will use the
// project FTW (https://github.com/coreruleset/go-ftw) and the test rules defined by
// coreruleset and execute them against a Gateway with a full RuleSet attached to it.
func TestCoreRuleSetConformance(t *testing.T) {
	// -------------------------------------------------------------------------
	// Step 0: Get environment variables
	// -------------------------------------------------------------------------

	ruleLocation := os.Getenv("RULESET_PATH")
	require.NotEmpty(t, ruleLocation, "RULESET_PATH must contain a path for a manifests of RuleSet to be deployed for tests")
	testManifestsLocation := os.Getenv("TESTMANIFESTS_PATH")
	require.NotEmpty(t, testManifestsLocation, "TESTMANIFESTS_PATH must contain the path with the directory containing FTW test manifests")
	configFile := os.Getenv("FTW_CONFIG")
	require.NotEmpty(t, configFile, "FTW_CONFIG must contain the full path for the ftw.yml file")
	overridesFile := os.Getenv("FTW_OVERRIDES") // optional: platform-specific output overrides

	_, err := os.Stat(ruleLocation)
	require.NoError(t, err, "RULESET_PATH must be a valid and existing path for the ruleset")
	_, err = os.Stat(configFile)
	require.NoError(t, err, "FTW_CONFIG must be a valid and existing path for the ruleset")

	var includeTests *regexp.Regexp
	if includeEnv, ok := os.LookupEnv("INCLUDE_TESTS"); ok {
		var err error
		includeTests, err = regexp.Compile(includeEnv)
		require.NoError(t, err)
	}

	// Load FTW tests and bail out immediately in case of unexpected errors.
	// Whether to ignore individual FTW test parsing errors is configurable via
	// the FTW_IGNORE_TEST_ERRORS environment variable.
	// -------------------------------------------------------------------------
	// Step 1: Initialize Coreruleset conformance framework
	// -------------------------------------------------------------------------

	ignoreErrors := false
	if v, ok := os.LookupEnv("IGNORE_TEST_MANIFEST_ERRORS"); ok {
		parsed, err := strconv.ParseBool(v)
		require.NoError(t, err, "IGNORE_TEST_MANIFEST_ERRORS must be a boolean")
		ignoreErrors = parsed
	}
	tests, err := loadTests(t, testManifestsLocation, ignoreErrors)
	require.NoError(t, err, "error loading FTW tests")
	require.NotZero(t, len(tests), "no test was loaded")

	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	cfg, err := config.NewConfigFromFile(configFile)
	require.NoError(t, err)

	s := fw.NewScenario(t)
	ns := s.GenerateNamespace("crs-conformance")

	// -------------------------------------------------------------------------
	// Step 2: Set up a Gateway for this test
	// -------------------------------------------------------------------------

	s.Step("create gateway")
	s.CreateGateway(ns, gwName)
	s.ExpectGatewayProgrammed(ns, gwName)
	s.Step("deploy echo backend")
	s.CreateConformanceEcho(ns, "echo")
	s.CreateHTTPRoute(ns, "echo-route", gwName, "echo")

	// -------------------------------------------------------------------------
	// Step 3: Deploy CRS Coreruleset
	// -------------------------------------------------------------------------

	s.Step("deploy coreruleset-compatible rules")
	requireRuleSourceAnnotationInManifest(t, ruleLocation, request999RuleSource,
		wafv1alpha1.AnnotationSkipValidation, "false")
	// CRS contains rules that the operator flags as unsupported in WASM mode
	// (see LIMITATIONS.md). Inject the skip annotation into the RuleSet manifest
	// BEFORE applying so the very first reconciliation sees it. Annotating after
	// creation races with the controller and may leave the RuleSet Degraded.
	annotatedManifest := injectRuleSetAnnotation(t, ruleLocation,
		wafv1alpha1.AnnotationSkipUnsupportedRulesCheck, "true")
	s.OnCleanup(func() { _ = os.Remove(annotatedManifest) })
	s.ApplyManifest(ns, annotatedManifest)
	s.ExpectRuleSourceAnnotation(ns, request999RuleSource,
		wafv1alpha1.AnnotationSkipValidation, "false")
	s.ExpectRuleSetReady(ns, rulesetName)

	// -------------------------------------------------------------------------
	// Step 4: Create Engine targeting the gateway
	// -------------------------------------------------------------------------

	s.Step("create engine")
	s.CreateEngine(ns, "conformance-engine", framework.EngineOpts{
		RuleSetName: rulesetName,
		GatewayName: gwName,
	})

	s.Step("wait for engine ready")
	s.ExpectEngineReady(ns, "conformance-engine")
	s.ExpectEnvoyFilterExists(ns, "coraza-engine-conformance-engine")

	s.Step("wait for gateway pod rollout to complete")
	s.WaitForGatewayPodStable(ns, gwName)

	s.Step("verify operator emitted expected events")
	s.ExpectEvent(ns, framework.EventMatch{Type: "Normal", Reason: "RulesAccepted"})
	s.ExpectEvent(ns, framework.EventMatch{Type: "Normal", Reason: "ConfigurationAccepted"})

	s.Step("wait for WASM plugin to load rules")
	gw := s.ProxyToGateway(ns, gwName)
	require.Eventually(t, func() bool {
		// Fail-closed bootstrap also returns 403, so require a safe request to reach the backend.
		allowed := gw.Get("/")
		probe := gw.Get("/probe-cko-readiness")
		s.T.Logf("received responses when checking for WASM readiness: allowed=%+v probe=%+v", allowed, probe)
		return allowed.Err == nil && allowed.StatusCode == 200 && probe.Err == nil && probe.StatusCode == 403
	}, framework.WasmEnforcementTimeout, framework.DefaultInterval,
		"normal traffic did not pass and readiness probe was not blocked; WASM plugin may not have loaded rules")

	// -------------------------------------------------------------------------
	// Step 5: Start logstreaming and proxy, and fix FTW configuration
	// -------------------------------------------------------------------------

	s.Step("start log streaming to file")
	logStream := s.StreamGatewayLogs(ns, gwName)

	// Create temporary file for gateway logs
	logFile, err := os.CreateTemp("", "gateway-logs-*.log")
	require.NoError(t, err, "create temporary log file")

	// Stream logs to file with immediate writes (no buffering)
	outputErrors := make([]error, 0)
	logDone := make(chan struct{})
	logsReady := make(chan error, 1) // Report the result of the first log write
	go func() {
		defer close(logDone)
		buf := make([]byte, 64*1024)
		totalBytes := 0
		firstWrite := true
		for {
			n, err := logStream.Read(buf)
			if n > 0 {
				totalBytes += n
				written, werr := logFile.Write(buf[:n])
				if werr != nil {
					outputErrors = append(outputErrors, werr)
				}
				if firstWrite {
					firstWrite = false
					if werr != nil {
						logsReady <- fmt.Errorf("write first gateway log chunk: %w", werr)
					} else {
						// Direct file writes are immediately visible to the concurrent
						// FTW reader through the page cache; durability is only needed
						// once, when the stream finishes.
						logsReady <- nil
						t.Logf("log streaming started (wrote %d bytes)", written)
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					t.Logf("log streaming ended: %v (wrote %d bytes)", err, totalBytes)
				} else {
					t.Logf("log streaming completed: wrote %d bytes", totalBytes)
				}
				break
			}
		}
		if serr := logFile.Sync(); serr != nil { // Final sync before goroutine exits
			outputErrors = append(outputErrors, serr)
		}
		if len(outputErrors) > 0 {
			t.Logf("some errors occurred during the log streaming: %+v", outputErrors)
		}
	}()

	s.OnCleanup(func() {
		// Close the log stream first to unblock the streaming goroutine,
		// then wait for it to finish before closing the file.
		_ = logStream.Close()
		select {
		case <-logDone:
		case <-time.After(10 * time.Second):
			s.T.Log("warning: timed out waiting for log streaming goroutine")
		}
		_ = logFile.Close()
		s.T.Logf("Gateway logs saved to: %s", logFile.Name())
	})

	s.Step("override FTW configuration")
	gwUrl, err := url.Parse(gw.URL(""))
	require.NoError(t, err)
	port, err := strconv.Atoi(gwUrl.Port())
	require.NoError(t, err, "invalid port for proxy")
	cfg.LogFile = logFile.Name()
	cfg.TestOverride.Overrides.DestAddr = new(gwUrl.Hostname())
	cfg.TestOverride.Overrides.Port = &port

	// Wait for log streaming to start before running FTW tests
	// This prevents the "can't find log marker" race condition
	s.Step("wait for log streaming to start")
	select {
	case err := <-logsReady:
		require.NoError(t, err, "start log streaming")
		t.Log("log streaming confirmed ready")
	case <-time.After(30 * time.Second):
		t.Fatal("timeout waiting for log streaming to start - no logs received after 30s")
	}

	// -------------------------------------------------------------------------
	// Step 6: Run FTW tests
	// -------------------------------------------------------------------------

	testOutput := buildOutput(t)
	runnerConfig := config.NewRunnerConfiguration(cfg)
	runnerConfig.ShowTime = false
	runnerConfig.ReadTimeout = 10 * time.Second
	runnerConfig.FailFast = false
	runnerConfig.Include = includeTests
	if overridesFile != "" {
		err = runnerConfig.LoadPlatformOverrides(overridesFile)
		require.NoError(t, err, "error loading platform overrides from %s", overridesFile)
	}
	res, err := runner.Run(runnerConfig, tests, testOutput)
	require.NoError(t, err, "error running conformance")

	totalIgnored := len(res.Stats.Ignored)
	if totalIgnored > 0 {
		t.Logf("[info] %d ignored tests: %v", totalIgnored, res.Stats.Ignored)
	}
	totalFailed := len(res.Stats.Failed)
	if totalFailed > 0 {
		// FTW proves a rule matched by reading the gateway log between marker
		// requests. The module's log write and the marker request are served by
		// different Envoy workers, so under load a rule line can land after the
		// end marker and the window misses it. Retry the failed tests once: a
		// real rule gap fails again, a marker race does not (see #577).
		runnerConfig.Include = failedTestPattern(res.Stats.Failed)
		retried, retryErr := runner.Run(runnerConfig, tests, testOutput)
		require.NoError(t, retryErr, "error retrying failed conformance tests")
		if stillFailed := retried.Stats.Failed; len(stillFailed) > 0 {
			t.Errorf("[fatal] %d test(s) still failed after one retry: %v (first pass: %v)",
				len(stillFailed), stillFailed, res.Stats.Failed)
		} else {
			t.Logf("[info] %d test(s) passed on retry: %v", totalFailed, res.Stats.Failed)
		}
	}

}

// failedTestPattern matches exactly the given FTW test IDs, so a retry runs
// only the tests that failed the first pass.
func failedTestPattern(ids []string) *regexp.Regexp {
	return regexp.MustCompile("^(" + strings.Join(ids, "|") + ")$")
}

func TestFailedTestPattern(t *testing.T) {
	pattern := failedTestPattern([]string{"920640-10", "944300-76"})
	require.True(t, pattern.MatchString("920640-10"))
	require.True(t, pattern.MatchString("944300-76"))
	require.False(t, pattern.MatchString("920640-1"), "a prefix of a failed ID must not match")
	require.False(t, pattern.MatchString("x920640-10"))
}

// -----------------------------------------------------------------------------
// Test Utilities
// -----------------------------------------------------------------------------

func loadTests(t *testing.T, manifestDir string, ignoreErrors bool) ([]*test.FTWTest, error) {
	// sample from https://github.com/corazawaf/coraza/blob/main/testing/coreruleset/coreruleset_test.go#L235-L253
	t.Helper()
	var tests []*test.FTWTest
	fsys := os.DirFS(manifestDir)
	err := doublestar.GlobWalk(fsys, "**/*.yaml", func(path string, d os.DirEntry) error {
		yaml, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		ftwt, err := test.GetTestFromYaml(yaml, path)
		if err != nil {
			if !ignoreErrors {
				return err
			}
			t.Logf("an error occurred when processing %s: %s. skipping", path, err)
			return nil
		}
		tests = append(tests, ftwt)
		return nil
	})
	return tests, err
}

func buildOutput(t *testing.T) *output.Output {
	t.Helper()
	outputFilename := os.Getenv("OUTPUT_FILE")
	outputFormat, ok := os.LookupEnv("OUTPUT_FORMAT")
	if !ok {
		outputFormat = "quiet"
	}

	// use outputFile to write to file
	var outputFile *os.File
	var err error
	if outputFilename == "" {
		outputFile = os.Stdout
	} else {
		outputFile, err = os.Create(outputFilename)
		require.NoError(t, err)
		t.Cleanup(func() {
			err := outputFile.Close()
			require.NoError(t, err)
		})
	}
	return output.NewOutput(outputFormat, outputFile)
}

// requireRuleSourceAnnotationInManifest asserts a RuleSource document in the
// manifest has the expected metadata annotation before apply.
func requireRuleSourceAnnotationInManifest(t *testing.T, path, ruleSourceName, key, value string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read manifest %s", path)

	found := false
	for _, doc := range strings.Split(string(data), "---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			continue
		}
		if m["kind"] != "RuleSource" {
			continue
		}
		meta, _ := m["metadata"].(map[string]any)
		if meta == nil || meta["name"] != ruleSourceName {
			continue
		}
		found = true
		anns, _ := meta["annotations"].(map[string]any)
		require.NotNil(t, anns, "RuleSource %q missing annotations", ruleSourceName)
		got, ok := anns[key]
		require.True(t, ok, "RuleSource %q missing annotation %q", ruleSourceName, key)
		require.Equal(t, value, fmt.Sprint(got), "RuleSource %q annotation %q", ruleSourceName, key)
		break
	}
	require.True(t, found, "RuleSource %q not found in manifest %s", ruleSourceName, path)
}

// injectRuleSetAnnotation reads a multi-document YAML manifest file and adds
// the given annotation to every RuleSet document. Returns the path to a
// temporary file containing the modified manifest.
func injectRuleSetAnnotation(t *testing.T, path, key, value string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err, "read manifest %s", path)

	annotation := fmt.Sprintf("    %s: %q", key, value)

	var result []string
	for _, doc := range strings.Split(string(data), "---") {
		if strings.Contains(doc, "kind: RuleSet") {
			// Insert annotation after the "metadata:" line. If an
			// "annotations:" block already exists, append to it;
			// otherwise create one.
			if strings.Contains(doc, "  annotations:") {
				doc = strings.Replace(doc, "  annotations:", "  annotations:\n"+annotation, 1)
			} else {
				doc = strings.Replace(doc, "metadata:", "metadata:\n  annotations:\n"+annotation, 1)
			}
		}
		result = append(result, doc)
	}

	tmp, err := os.CreateTemp("", "crs-annotated-*.yaml")
	require.NoError(t, err)

	_, err = tmp.WriteString(strings.Join(result, "---"))
	require.NoError(t, err)
	require.NoError(t, tmp.Close())

	return tmp.Name()
}
