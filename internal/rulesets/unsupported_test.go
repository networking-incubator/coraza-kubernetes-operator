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

package rulesets

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRegistryCompleteness pins the registry contents. It is the one place a
// CRS re-baseline must update: the expected ID set catches both a pruned rule
// that was left behind and a rule that was added back by accident, and the
// category and tier table keeps the documented classification honest.
func TestRegistryCompleteness(t *testing.T) {
	want := map[int]struct {
		category string
		tier     Tier
	}{
		// Incompatible tier.
		920274: {"PL4 false positives", TierIncompatible},
		920171: {"GET/HEAD body detection", TierIncompatible},
		934120: {"enclosed alphanumerics HTTP/2", TierIncompatible},
		932300: {"multiphase evaluation", TierIncompatible},
		933120: {"multiphase evaluation", TierIncompatible},
		950020: {"multiphase response-rule phase handling", TierIncompatible},
		949110: {"request-body anomaly blocking", TierIncompatible},
		921140: {"under investigation", TierIncompatible},
		922130: {"under investigation", TierIncompatible},
		932200: {"under investigation", TierIncompatible},
		941210: {"under investigation", TierIncompatible},
		944200: {"under investigation", TierIncompatible},
		980170: {"under investigation", TierIncompatible},
		// Redundant tier.
		920100: {"HTTP method handling", TierRedundant},
		920181: {"protocol enforcement", TierRedundant},
		920210: {"protocol enforcement", TierRedundant},
		920430: {"protocol enforcement", TierRedundant},
		920280: {"HTTP/2 normalization", TierRedundant},
		920290: {"HTTP/2 normalization", TierRedundant},
		920610: {"URI normalization", TierRedundant},
		932161: {"header sanitization", TierRedundant},
		932207: {"header sanitization", TierRedundant},
		932239: {"header sanitization", TierRedundant},
		932390: {"header sanitization", TierRedundant},
		941101: {"header sanitization", TierRedundant},
		941110: {"header sanitization", TierRedundant},
		941120: {"header sanitization", TierRedundant},
		942280: {"header sanitization", TierRedundant},
	}

	wantIDs := make([]int, 0, len(want))
	for id := range want {
		wantIDs = append(wantIDs, id)
	}
	sort.Ints(wantIDs)

	assert.Equal(t, wantIDs, AllUnsupportedRuleIDs(), "registry IDs")

	for id, entry := range want {
		assert.Equal(t, entry.category, unsupportedRules[id].Category, "category of rule %d", id)
		assert.Equal(t, entry.tier, unsupportedRules[id].Tier, "tier of rule %d", id)
		assert.NotEmpty(t, unsupportedRules[id].Description, "description of rule %d", id)
	}

	assert.Len(t, IncompatibleRuleIDs(), 13, "incompatible tier count")
	assert.Len(t, RedundantRuleIDs(), 15, "redundant tier count")
}

func TestAllUnsupportedRuleIDs(t *testing.T) {
	all := AllUnsupportedRuleIDs()
	incompatible := IncompatibleRuleIDs()
	redundant := RedundantRuleIDs()

	assert.Len(t, all, len(incompatible)+len(redundant), "AllUnsupportedRuleIDs should return both tiers")

	for i := 1; i < len(all); i++ {
		assert.Less(t, all[i-1], all[i], "IDs should be sorted ascending")
	}

	idSet := make(map[int]bool, len(all))
	for _, id := range all {
		idSet[id] = true
	}
	for _, id := range incompatible {
		assert.True(t, idSet[id], "incompatible ID %d should be in AllUnsupportedRuleIDs", id)
	}
	for _, id := range redundant {
		assert.True(t, idSet[id], "redundant ID %d should be in AllUnsupportedRuleIDs", id)
	}
}

func TestCheckUnsupportedRules_AllIncompatibleIDs(t *testing.T) {
	for _, id := range IncompatibleRuleIDs() {
		t.Run(fmt.Sprintf("rule_%d", id), func(t *testing.T) {
			found := CheckUnsupportedRules(secRuleWithID(id))
			require.Len(t, found, 1, "incompatible rule %d should be detected", id)
			assert.Equal(t, id, found[0].ID)
			assert.Equal(t, TierIncompatible, found[0].Tier)
		})
	}
}

func TestCheckUnsupportedRules_AllRedundantIDs(t *testing.T) {
	for _, id := range RedundantRuleIDs() {
		t.Run(fmt.Sprintf("rule_%d", id), func(t *testing.T) {
			found := CheckUnsupportedRules(secRuleWithID(id))
			require.Len(t, found, 1, "redundant rule %d should be detected", id)
			assert.Equal(t, id, found[0].ID)
			assert.Equal(t, TierRedundant, found[0].Tier)
		})
	}
}

func TestCheckUnsupportedRules_Clean(t *testing.T) {
	tests := []struct {
		name  string
		rules string
	}{
		{
			name:  "supported rule",
			rules: `SecRule REQUEST_URI "@contains /admin" "id:1,phase:1,deny"`,
		},
		{
			name:  "multiple supported rules",
			rules: secRulesWithIDs(1, 2, 3, 100, 200),
		},
		{
			name:  "directive without id",
			rules: `SecDefaultAction "phase:1,log,auditlog,pass"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found := CheckUnsupportedRules(tt.rules)
			assert.Nil(t, found)
		})
	}
}

func TestCheckUnsupportedRules_EmptyInput(t *testing.T) {
	assert.Nil(t, CheckUnsupportedRules(""))
}

func TestCheckUnsupportedRules_NoIDs(t *testing.T) {
	rules := "SecRuleEngine On\nSecRequestBodyAccess On\nSecResponseBodyAccess On"
	assert.Nil(t, CheckUnsupportedRules(rules))
}

func TestCheckUnsupportedRules_MixedSupportedAndUnsupported(t *testing.T) {
	ids := IncompatibleRuleIDs()
	require.GreaterOrEqual(t, len(ids), 2, "registry needs two incompatible rules for this test")
	first, second := ids[0], ids[1]
	found := CheckUnsupportedRules(secRulesWithIDs(1, first, 2, second, 3))
	require.Len(t, found, 2)
	assert.Equal(t, first, found[0].ID)
	assert.Equal(t, second, found[1].ID)
}

func TestCheckUnsupportedRules_DuplicateIDsDeduped(t *testing.T) {
	id := IncompatibleRuleIDs()[0]
	found := CheckUnsupportedRules(secRuleWithID(id) + "\n" + secRuleWithID(id))
	require.Len(t, found, 1)
	assert.Equal(t, id, found[0].ID)
}

func TestCheckUnsupportedRules_CommentedOutRulesIgnored(t *testing.T) {
	rules := "# " + secRuleWithID(IncompatibleRuleIDs()[0]) + "\n" +
		`SecRule REQUEST_URI "@contains /admin" "id:1,phase:1,deny"`
	found := CheckUnsupportedRules(rules)
	assert.Nil(t, found, "commented-out unsupported rule should be ignored")
}

func TestCheckUnsupportedRules_MixedCommentAndActive(t *testing.T) {
	active := RedundantRuleIDs()[0]
	rules := "# " + secRuleWithID(IncompatibleRuleIDs()[0]) + "\n" +
		secRuleWithID(active)
	found := CheckUnsupportedRules(rules)
	require.Len(t, found, 1)
	assert.Equal(t, active, found[0].ID, "only the active unsupported rule should be detected")
}

func TestCheckUnsupportedRules_QuotedIDs(t *testing.T) {
	id := IncompatibleRuleIDs()[0]
	rules := fmt.Sprintf(`SecRule REQUEST_URI "@rx test" "id:'%d',phase:1,pass"`, id)
	found := CheckUnsupportedRules(rules)
	require.Len(t, found, 1)
	assert.Equal(t, id, found[0].ID)
}

func TestCheckUnsupportedRules_MixedTiers(t *testing.T) {
	found := CheckUnsupportedRules(secRulesWithIDs(IncompatibleRuleIDs()[0], RedundantRuleIDs()[0]))
	require.Len(t, found, 2)

	tiers := []Tier{found[0].Tier, found[1].Tier}
	assert.ElementsMatch(t, []Tier{TierIncompatible, TierRedundant}, tiers)
}

func TestFormatUnsupportedMessage_Empty(t *testing.T) {
	assert.Equal(t, "", FormatUnsupportedMessage(nil))
	assert.Equal(t, "", FormatUnsupportedMessage([]UnsupportedRule{}))
}

func TestFormatUnsupportedMessage_SingleRule(t *testing.T) {
	found := []UnsupportedRule{
		{ID: 920171, Category: "GET/HEAD body detection", Tier: TierIncompatible, Description: "GET/HEAD request bodies are not detected by envoy-coraza"},
	}
	msg := FormatUnsupportedMessage(found)
	assert.Contains(t, msg, "1 unsupported rule(s)")
	assert.Contains(t, msg, "rule 920171")
	assert.Contains(t, msg, "GET/HEAD body detection")
	assert.Contains(t, msg, "LIMITATIONS.md")
}

func TestFormatUnsupportedMessage_MultipleRules(t *testing.T) {
	found := []UnsupportedRule{
		{ID: 920274, Category: "PL4 false positives", Tier: TierIncompatible, Description: "PL4 false positives from Envoy :path pseudo-header population"},
		{ID: 920171, Category: "GET/HEAD body detection", Tier: TierIncompatible, Description: "GET/HEAD request bodies are not detected by envoy-coraza"},
	}
	msg := FormatUnsupportedMessage(found)
	assert.Contains(t, msg, "2 unsupported rule(s)")
	assert.Contains(t, msg, "rule 920171")
	assert.Contains(t, msg, "rule 920274")
}

// -----------------------------------------------------------------------------
// Test Helpers
// -----------------------------------------------------------------------------

// secRuleWithID returns a minimal SecLang rule with the given ID.
func secRuleWithID(id int) string {
	return fmt.Sprintf(`SecRule REQUEST_URI "@rx test" "id:%d,phase:1,pass,nolog"`, id)
}

// secRulesWithIDs returns one rule per ID, joined by newlines.
func secRulesWithIDs(ids ...int) string {
	var rules strings.Builder
	for i, id := range ids {
		if i > 0 {
			rules.WriteString("\n")
		}
		rules.WriteString(secRuleWithID(id))
	}
	return rules.String()
}
