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

// AllUnsupportedRuleIDs returns all registered unsupported rule IDs,
// sorted ascending.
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
	Description string
}

// -----------------------------------------------------------------------------
// Registry
// -----------------------------------------------------------------------------

// buildRegistry constructs the unsupported rule registry.
func buildRegistry() map[int]UnsupportedRule {
	r := make(map[int]UnsupportedRule)

	// At PL4, Istio's x-envoy-peer-metadata-id (~) triggers this rule on every
	// gateway request, and Envoy's :path (?) triggers it on query requests.
	r[920274] = UnsupportedRule{
		ID:          920274,
		Category:    "PL4 false positives",
		Description: "PL4 false positives: Istio adds x-envoy-peer-metadata-id with '~' on every gateway request, and Envoy's :path includes '?' on query URIs; both bytes are outside @validateByteRange 32,34,38,42-59,61,65-90,95,97-122 in REQUEST_HEADERS",
	}

	// envoy-coraza always enables multiphase evaluation. This phase-4
	// skipAfter rule inspects RESPONSE_HEADERS:Content-Encoding, so it is
	// promoted into phase 3 and skips phase-3 response checks such as 950100;
	// its skip role is moot because envoy-coraza refuses inspectable
	// compressed responses fail-closed with 502 before phase-4 body rules run.
	r[950020] = UnsupportedRule{
		ID:          950020,
		Category:    "multiphase response-rule phase handling",
		Description: "phase-4 skipAfter runs in phase 3 and skips response rules under multiphase evaluation; compressed inspectable responses are already refused with 502",
	}

	return r
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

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
