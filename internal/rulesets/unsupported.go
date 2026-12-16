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

// Package rulesets provides rule analysis utilities for the operator.
package rulesets

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// -----------------------------------------------------------------------------
// Vars
// -----------------------------------------------------------------------------

// ruleIDPattern matches SecLang rule IDs: "id:12345" or "id:'12345'".
var ruleIDPattern = regexp.MustCompile(`\bid:['"]?(\d+)['"]?`)

// unsupportedRules is the registry of all known unsupported rule IDs.
// Coupled to CoreRuleSet v4.31.0 (source: LIMITATIONS.md, test/conformance/ftw.yml).
var unsupportedRules = buildRegistry()

// -----------------------------------------------------------------------------
// Unsupported Rules Analysis
// -----------------------------------------------------------------------------

// CheckUnsupportedRules scans active (non-comment) rule directives for IDs
// known to be unsupported. Lines starting with # are ignored.
func CheckUnsupportedRules(rules string) []UnsupportedRule {
	active := stripCommentLines(rules)
	matches := ruleIDPattern.FindAllStringSubmatch(active, -1)
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[int]bool)
	var found []UnsupportedRule

	for _, match := range matches {
		id, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		if seen[id] {
			continue
		}
		if entry, ok := unsupportedRules[id]; ok {
			seen[id] = true
			found = append(found, entry)
		}
	}

	if len(found) == 0 {
		return nil
	}

	sort.Slice(found, func(i, j int) bool {
		return found[i].ID < found[j].ID
	})

	return found
}

// IncompatibleRuleIDs returns all registered incompatible-tier rule IDs.
func IncompatibleRuleIDs() []int {
	return ruleIDsByTier(TierIncompatible)
}

// RedundantRuleIDs returns all registered redundant-tier rule IDs.
func RedundantRuleIDs() []int {
	return ruleIDsByTier(TierRedundant)
}

// AllUnsupportedRuleIDs returns all registered unsupported rule IDs (both
// incompatible and redundant tiers), sorted ascending.
func AllUnsupportedRuleIDs() []int {
	ids := make([]int, 0, len(unsupportedRules))
	for id := range unsupportedRules {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// FormatUnsupportedMessage returns a human-readable status message for the given unsupported rules.
func FormatUnsupportedMessage(found []UnsupportedRule) string {
	if len(found) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "RuleSet contains %d unsupported rule(s) for the current WASM engine mode:", len(found))
	for _, r := range found {
		fmt.Fprintf(&b, "\n  - rule %d (%s): %s", r.ID, r.Category, r.Description)
	}
	b.WriteString("\nSee LIMITATIONS.md for details and mitigation options.")

	return b.String()
}

// -----------------------------------------------------------------------------
// Types
// -----------------------------------------------------------------------------

// UnsupportedRule describes a single unsupported rule.
type UnsupportedRule struct {
	ID          int
	Category    string
	Tier        Tier
	Description string
}

// Tier classifies the severity of an unsupported rule.
type Tier string

const (
	// TierIncompatible marks rules that do not function in WASM mode (fail silently).
	TierIncompatible Tier = "incompatible"

	// TierRedundant marks rules where Envoy handles the attack case before the WAF.
	TierRedundant Tier = "redundant"
)

// -----------------------------------------------------------------------------
// Registry
// -----------------------------------------------------------------------------

// buildRegistry constructs the unsupported rule registry.
func buildRegistry() map[int]UnsupportedRule {
	r := make(map[int]UnsupportedRule)

	// -------------------------------------------------------------------------
	// Incompatible Tier — rules that do not function in WASM mode
	// -------------------------------------------------------------------------

	// Keep registered: 920274-1 passes, but the four PL4 false-positive cases
	// still trigger this rule against Envoy's :path value.
	r[920274] = UnsupportedRule{
		ID:          920274,
		Category:    "PL4 false positives",
		Tier:        TierIncompatible,
		Description: "PL4 false positives from Envoy :path normalization",
	}

	// CRS 4.31 conformance gaps in envoy-coraza.
	r[920171] = UnsupportedRule{
		ID:          920171,
		Category:    "GET/HEAD body detection",
		Tier:        TierIncompatible,
		Description: "GET/HEAD request bodies are not detected by envoy-coraza",
	}
	r[934120] = UnsupportedRule{
		ID:          934120,
		Category:    "enclosed alphanumerics HTTP/2",
		Tier:        TierIncompatible,
		Description: "enclosed alphanumerics are not detected in some HTTP/2 requests by envoy-coraza",
	}
	r[932300] = UnsupportedRule{
		ID:          932300,
		Category:    "multiphase evaluation",
		Tier:        TierIncompatible,
		Description: "CRS 4.31 multiphase evaluation does not produce the expected result in envoy-coraza",
	}
	r[933120] = UnsupportedRule{
		ID:          933120,
		Category:    "multiphase evaluation",
		Tier:        TierIncompatible,
		Description: "CRS 4.31 multiphase evaluation does not produce the expected result in envoy-coraza",
	}
	// envoy-coraza always enables multiphase evaluation. This phase-4
	// skipAfter rule inspects RESPONSE_HEADERS:Content-Encoding, so it is
	// promoted into phase 3 and skips phase-3 response checks such as 950100;
	// its skip role is moot because envoy-coraza refuses inspectable
	// compressed responses fail-closed with 502 before phase-4 body rules run.
	r[950020] = UnsupportedRule{
		ID:          950020,
		Category:    "multiphase response-rule phase handling",
		Tier:        TierIncompatible,
		Description: "phase-4 skipAfter runs in phase 3 and skips response rules under multiphase evaluation; compressed inspectable responses are already refused with 502",
	}

	// 949110 is the phase-2 inbound blocking rule. Its -1 and -5 cases pass and
	// -4 stops at Envoy's method rejection, but -2 and -3 are benign requests
	// that it blocks only because a PL4 false positive (920274, Envoy's :path
	// value) raises the score, the same class as 920274. Stripping it leaves
	// phase-2 request-body anomalies detected but never blocked: only the
	// phase-1 early-blocking rule 949111 remains active.
	r[949110] = UnsupportedRule{
		ID:          949110,
		Category:    "request-body anomaly blocking",
		Tier:        TierIncompatible,
		Description: "PL4 false positives trip phase-2 blocking (same class as 920274); stripped by default, so request-body anomalies are detected but not blocked",
	}

	// -------------------------------------------------------------------------
	// Under Investigation - incompatible rules with unclear cause
	// -------------------------------------------------------------------------

	for _, entry := range []struct {
		id   int
		desc string
	}{
		{921140, "behavioral difference — blocked at different layer"},
		{922130, "match_regex behavior difference"},
		{932200, "detected by earlier rule instead of expected rule"},
		{941210, "HTML entity decoding — transformation chain issue"},
		{944200, "Java deserialization pattern not detected"},
		// 980170-1/-2 pass, but 980170-3 still fails and logs the rule twice.
		// It is a phase-5 reporting SecAction (anomaly-score message), not a
		// blocking rule, so stripping it removes only that log line.
		{980170, "retry_once fails; rule 980170 is logged on both attempts"},
	} {
		r[entry.id] = UnsupportedRule{
			ID:          entry.id,
			Category:    "under investigation",
			Tier:        TierIncompatible,
			Description: entry.desc,
		}
	}

	// -------------------------------------------------------------------------
	// Redundant Tier — rules that work but Envoy handles some cases first
	// -------------------------------------------------------------------------

	// Envoy rejects malformed methods before the WAF in 920100-10/-14;
	// envoy-coraza refuses authority-form CONNECT (920100-4) fail-closed
	// with 503 because the request carries no :path to inspect.
	r[920100] = UnsupportedRule{
		ID:          920100,
		Category:    "HTTP method handling",
		Tier:        TierRedundant,
		Description: "some request patterns handled by Envoy before reaching WAF",
	}

	// Protocol enforcement
	for _, id := range []int{920181, 920210} {
		r[id] = UnsupportedRule{
			ID:          id,
			Category:    "protocol enforcement",
			Tier:        TierRedundant,
			Description: "protocol enforcement handled by Envoy proxy layer",
		}
	}
	// Of the 920430 FTW cases, only -5, -8 and -11 expect the rule to fire and
	// all three are ignored or overridden to no-match; -6, -7 and -10 expect
	// the 400 Envoy itself returns, -1, -2 and -4 assert only that the rule
	// does not fire, and -12 asserts the same for HTTP/1.0. No case shows the
	// rule firing behind Envoy's codec.
	r[920430] = UnsupportedRule{
		ID:          920430,
		Category:    "protocol enforcement",
		Tier:        TierRedundant,
		Description: "Envoy's codec rejects or normalizes anomalous HTTP protocol versions before the WAF sees them",
	}

	// 920290-1 logs 920280 instead of 920290; 920280 also has cases where
	// Envoy rejects the request before the WAF sees it.
	for _, id := range []int{920280, 920290} {
		r[id] = UnsupportedRule{
			ID:          id,
			Category:    "HTTP/2 normalization",
			Tier:        TierRedundant,
			Description: "header normalization handled by Envoy in HTTP/2",
		}
	}
	r[920610] = UnsupportedRule{
		ID:          920610,
		Category:    "URI normalization",
		Tier:        TierRedundant,
		Description: "Envoy removes raw URI fragments before CRS 920610 can inspect them",
	}

	// Envoy sanitizes malicious Referer payloads (and rejects HTTP/1.0 in
	// 932207) before the WAF sees them.
	for _, id := range []int{932161, 932207, 932239, 932390, 941101, 941110, 941120, 942280} {
		r[id] = UnsupportedRule{
			ID:          id,
			Category:    "header sanitization",
			Tier:        TierRedundant,
			Description: "malicious header payloads sanitized by Envoy before reaching WAF",
		}
	}

	return r
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// ruleIDsByTier returns sorted rule IDs for the given tier.
func ruleIDsByTier(tier Tier) []int {
	var ids []int
	for id, rule := range unsupportedRules {
		if rule.Tier == tier {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)

	return ids
}

// stripCommentLines returns rules with comment-only lines removed.
// SecLang comments are lines whose first non-whitespace character is #.
func stripCommentLines(rules string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(rules, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}
