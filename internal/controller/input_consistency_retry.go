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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

const maxInputConsistencyRetryStates = 256
const inputConsistencyRetryJitterFraction = 10

type inputConsistencyRetryState struct {
	since    time.Time
	lastUsed uint64
}

// inputConsistencyRetries bounds exponential retry state to recently skewed resources.
type inputConsistencyRetries struct {
	mu     sync.Mutex
	states map[types.NamespacedName]inputConsistencyRetryState
	clock  uint64
	jitter func(time.Duration) time.Duration
}

func (r *inputConsistencyRetries) delay(key types.NamespacedName) time.Duration {
	now := time.Now()

	r.mu.Lock()
	state, found := r.states[key]
	if !found {
		if len(r.states) >= maxInputConsistencyRetryStates {
			r.evictOldestLocked()
		}
		if r.states == nil {
			r.states = make(map[types.NamespacedName]inputConsistencyRetryState)
		}
		state.since = now
	}
	r.clock++
	state.lastUsed = r.clock
	r.states[key] = state
	elapsed := now.Sub(state.since)
	r.mu.Unlock()

	return r.retryDelay(ruleInputConsistencyRetryAfter(elapsed))
}

func (r *inputConsistencyRetries) retryDelay(delay time.Duration) time.Duration {
	return ruleInputConsistencyRetryDelay(delay, r.jitter)
}

func ruleInputConsistencyRetryDelay(
	delay time.Duration,
	jitter func(time.Duration) time.Duration,
) time.Duration {
	if jitter != nil {
		return ruleInputConsistencyRetryAfterWithJitter(delay, jitter(delay))
	}
	return jitterRuleInputConsistencyRetryAfter(delay)
}

func jitterRuleInputConsistencyRetryAfter(delay time.Duration) time.Duration {
	jitterRange := delay / inputConsistencyRetryJitterFraction
	lower := delay - jitterRange
	maxFactor := float64(2*jitterRange) / float64(lower)
	if delay >= ruleInputConsistencyMaxRetry {
		maxFactor = float64(jitterRange) / float64(lower)
	}
	return ruleInputConsistencyRetryAfterWithJitter(delay, wait.Jitter(lower, maxFactor)-delay)
}

func ruleInputConsistencyRetryAfterWithJitter(delay, jitter time.Duration) time.Duration {
	jitterRange := delay / inputConsistencyRetryJitterFraction
	if jitter > jitterRange {
		jitter = jitterRange
	} else if jitter < -jitterRange {
		jitter = -jitterRange
	}
	if delay >= ruleInputConsistencyMaxRetry && jitter > 0 {
		jitter = 0
	}

	retryAfter := delay + jitter
	if retryAfter > ruleInputConsistencyMaxRetry {
		retryAfter = ruleInputConsistencyMaxRetry
	}
	// RuleSet reconciliation uses exactly 3s for the unrelated validation wait.
	if retryAfter == ruleSourceValidationRequeue {
		if jitter < 0 {
			retryAfter--
		} else {
			retryAfter++
		}
	}
	return retryAfter
}

func (r *inputConsistencyRetries) clear(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.states, key)
}

func (r *inputConsistencyRetries) evictOldestLocked() {
	var oldest types.NamespacedName
	var lastUsed uint64
	first := true
	for key, state := range r.states {
		if first || state.lastUsed < lastUsed {
			oldest = key
			lastUsed = state.lastUsed
			first = false
		}
	}
	if !first {
		delete(r.states, oldest)
	}
}
