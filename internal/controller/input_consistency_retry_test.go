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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func TestInputConsistencyRetriesBackOffAndBoundState(t *testing.T) {
	retries := inputConsistencyRetries{jitter: func(time.Duration) time.Duration { return 0 }}
	key := types.NamespacedName{Namespace: "cache-test", Name: "ruleset"}

	require.Equal(t, ruleInputConsistencyRetry, retries.delay(key))
	retries.mu.Lock()
	state := retries.states[key]
	state.since = time.Now().Add(-2 * time.Second)
	retries.states[key] = state
	retries.mu.Unlock()
	require.GreaterOrEqual(t, retries.delay(key), 2*time.Second)

	retries.mu.Lock()
	state = retries.states[key]
	state.since = time.Now().Add(-2 * time.Minute)
	retries.states[key] = state
	retries.mu.Unlock()
	require.Equal(t, ruleInputConsistencyMaxRetry, retries.delay(key))

	retries.clear(key)
	require.Equal(t, ruleInputConsistencyRetry, retries.delay(key), "a recovered input starts at the base delay")

	var bounded inputConsistencyRetries
	for i := range maxInputConsistencyRetryStates + 1 {
		bounded.delay(types.NamespacedName{Namespace: "cache-test", Name: fmt.Sprintf("ruleset-%d", i)})
	}
	bounded.mu.Lock()
	stateCount := len(bounded.states)
	bounded.mu.Unlock()
	require.LessOrEqual(t, stateCount, maxInputConsistencyRetryStates)
}

func TestInputConsistencyRetriesJittersConcurrentKeysWithoutExceedingBounds(t *testing.T) {
	offsets := []time.Duration{-100 * time.Millisecond, 100 * time.Millisecond}
	nextOffset := 0
	retries := inputConsistencyRetries{jitter: func(time.Duration) time.Duration {
		offset := offsets[nextOffset]
		nextOffset++
		return offset
	}}

	first := retries.delay(types.NamespacedName{Namespace: "tenant-a", Name: "ruleset"})
	second := retries.delay(types.NamespacedName{Namespace: "tenant-b", Name: "ruleset"})
	require.Equal(t, 900*time.Millisecond, first)
	require.Equal(t, 1100*time.Millisecond, second)
	require.NotEqual(t, first, second, "simultaneous retries must not share one synchronized delay")
}

func TestInputConsistencyRetryJitterAvoidsRuleSourceWaitAndCapsAtMaximum(t *testing.T) {
	for _, base := range []time.Duration{
		ruleInputConsistencyRetry,
		2 * ruleInputConsistencyRetry,
		ruleSourceValidationRequeue,
		4 * ruleInputConsistencyRetry,
		8 * ruleInputConsistencyRetry,
		16 * ruleInputConsistencyRetry,
		32 * ruleInputConsistencyRetry,
		ruleInputConsistencyMaxRetry,
	} {
		for _, offset := range []time.Duration{-base / inputConsistencyRetryJitterFraction, 0, base / inputConsistencyRetryJitterFraction} {
			retryAfter := ruleInputConsistencyRetryAfterWithJitter(base, offset)
			require.NotZero(t, retryAfter)
			require.LessOrEqual(t, retryAfter, ruleInputConsistencyMaxRetry)
			require.NotEqual(t, ruleSourceValidationRequeue, retryAfter)
		}
	}

	require.Equal(
		t,
		ruleInputConsistencyMaxRetry,
		ruleInputConsistencyRetryAfterWithJitter(ruleInputConsistencyMaxRetry, 10*time.Second),
		"positive jitter must not extend the maximum retry",
	)
	require.Equal(
		t,
		54*time.Second,
		ruleInputConsistencyRetryAfterWithJitter(ruleInputConsistencyMaxRetry, -10*time.Second),
		"the capped retry may be shortened to spread long-lived retries",
	)
}

func requireInputConsistencyRetryWithin(t testing.TB, got time.Duration, msgAndArgs ...any) {
	t.Helper()
	base := ruleInputConsistencyRetry
	require.GreaterOrEqual(t, got, base-base/inputConsistencyRetryJitterFraction, msgAndArgs...)
	require.LessOrEqual(t, got, ruleInputConsistencyMaxRetry, msgAndArgs...)
	if base < ruleInputConsistencyMaxRetry {
		require.LessOrEqual(t, got, base+base/inputConsistencyRetryJitterFraction, msgAndArgs...)
	}
	require.NotEqual(t, ruleSourceValidationRequeue, got, msgAndArgs...)
}
