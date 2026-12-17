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

// TestRegistryCompleteness pins the registry contents so a pruned rule left
// behind or an accidentally restored rule is caught.
func TestRegistryCompleteness(t *testing.T) {
	want := map[int]string{
		920274: "PL4 false positives",
		950020: "multiphase response-rule phase handling",
	}

	wantIDs := make([]int, 0, len(want))
	for id := range want {
		wantIDs = append(wantIDs, id)
	}
	sort.Ints(wantIDs)

	assert.Equal(t, wantIDs, AllUnsupportedRuleIDs(), "registry IDs")

	for id, category := range want {
		assert.Equal(t, category, unsupportedRules[id].Category, "category of rule %d", id)
		assert.NotEmpty(t, unsupportedRules[id].Description, "description of rule %d", id)
	}
}

func TestCheckUnsupportedRules_AllRegisteredIDs(t *testing.T) {
	for _, id := range AllUnsupportedRuleIDs() {
		t.Run(fmt.Sprintf("rule_%d", id), func(t *testing.T) {
			found := CheckUnsupportedRules(secRuleWithID(id))
			require.Len(t, found, 1, "registered rule %d should be detected", id)
			assert.Equal(t, id, found[0].ID)
			assert.NotEmpty(t, found[0].Category)
			assert.NotEmpty(t, found[0].Description)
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
	ids := AllUnsupportedRuleIDs()
	require.GreaterOrEqual(t, len(ids), 2, "registry needs at least two IDs for this test")
	first, second := ids[0], ids[1]
	require.Less(t, first, second, "registry IDs are sorted for this test")
	found := CheckUnsupportedRules(secRulesWithIDs(1, second, 2, first, 3))
	require.Len(t, found, 2)
	assert.Equal(t, []int{first, second}, []int{found[0].ID, found[1].ID})
}

func TestCheckUnsupportedRules_DuplicateIDsDeduped(t *testing.T) {
	id := AllUnsupportedRuleIDs()[0]
	found := CheckUnsupportedRules(secRuleWithID(id) + "\n" + secRuleWithID(id))
	require.Len(t, found, 1)
	assert.Equal(t, id, found[0].ID)
}

func TestCheckUnsupportedRules_CommentedOutRulesIgnored(t *testing.T) {
	rules := "# " + secRuleWithID(AllUnsupportedRuleIDs()[0]) + "\n" +
		`SecRule REQUEST_URI "@contains /admin" "id:1,phase:1,deny"`
	found := CheckUnsupportedRules(rules)
	assert.Nil(t, found, "commented-out unsupported rule should be ignored")
}

func TestCheckUnsupportedRules_MixedCommentAndActive(t *testing.T) {
	ids := AllUnsupportedRuleIDs()
	require.GreaterOrEqual(t, len(ids), 2, "registry needs at least two IDs for this test")
	active, commented := ids[0], ids[1]
	rules := "# " + secRuleWithID(commented) + "\n" +
		secRuleWithID(active)
	found := CheckUnsupportedRules(rules)
	require.Len(t, found, 1)
	assert.Equal(t, active, found[0].ID, "only the active unsupported rule should be detected")
}

func TestCheckUnsupportedRules_QuotedIDs(t *testing.T) {
	id := AllUnsupportedRuleIDs()[0]
	rules := fmt.Sprintf(`SecRule REQUEST_URI "@rx test" "id:'%d',phase:1,pass"`, id)
	found := CheckUnsupportedRules(rules)
	require.Len(t, found, 1)
	assert.Equal(t, id, found[0].ID)
}

func TestFormatUnsupportedMessage_Empty(t *testing.T) {
	assert.Equal(t, "", FormatUnsupportedMessage(nil))
	assert.Equal(t, "", FormatUnsupportedMessage([]UnsupportedRule{}))
}

func TestFormatUnsupportedMessage_SingleRule(t *testing.T) {
	found := []UnsupportedRule{unsupportedRules[920274]}
	msg := FormatUnsupportedMessage(found)
	assert.Contains(t, msg, "1 unsupported rule(s)")
	assert.Contains(t, msg, "rule 920274")
	assert.Contains(t, msg, "PL4 false positives")
	assert.Contains(t, msg, "LIMITATIONS.md")
}

func TestFormatUnsupportedMessage_MultipleRules(t *testing.T) {
	found := []UnsupportedRule{
		unsupportedRules[920274],
		unsupportedRules[950020],
	}
	msg := FormatUnsupportedMessage(found)
	assert.Contains(t, msg, "2 unsupported rule(s)")
	assert.Contains(t, msg, "rule 920274")
	assert.Contains(t, msg, "rule 950020")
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
