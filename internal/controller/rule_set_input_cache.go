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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/assemble"
)

const (
	maxRuleSetInputCacheEntries = 24
	maxRuleSetInputCacheBytes   = 16 << 20
	maxRuleSetInputCacheFlights = 16
)

var errRuleSetInputLoadPanicked = errors.New("RuleSet input load panicked")

type ruleSetInputCacheKey struct {
	ruleSetName                types.NamespacedName
	ruleSetUID                 types.UID
	ruleSetGeneration          int64
	acceptedContentHash        string
	acceptanceStateFingerprint string
	inputFingerprint           string
	inputStateFingerprint      string
}

type ruleSetInputCacheEntry struct {
	key      ruleSetInputCacheKey
	inputs   assemble.Inputs
	weight   int64
	lastUsed uint64
}

type ruleSetInputCacheFlight struct {
	done        chan struct{}
	err         error
	invalidated bool
}

type ruleSetInputPendingState struct {
	key      ruleSetInputCacheKey
	lastUsed uint64
}

// ruleSetInputCache retains a small process-local working set of verified full
// inputs. Hits are valid only for the same accepted hash and informer-visible
// RuleSet/input identities, validation annotation, and gating conditions. A
// miss reads full objects from the API reader and compares their metadata with
// the informer view before storing them. Consumers still assemble and compare
// the content hash before accepting or publishing anything. Hits use the latest
// informer-visible state, not a linearizable API read; while an input watch is
// lagging, only the previously accepted hash can still be reused.
type ruleSetInputCache struct {
	mu        sync.Mutex
	entries   map[ruleSetInputCacheKey]ruleSetInputCacheEntry
	flights   map[ruleSetInputCacheKey]*ruleSetInputCacheFlight
	pending   map[types.NamespacedName]ruleSetInputPendingState
	bytes     int64
	useClock  uint64
	evictions uint64
}

func newRuleSetInputCache() *ruleSetInputCache {
	return &ruleSetInputCache{}
}

// getOrLoad shares a single active load per accepted input view. Distinct
// accepted hashes for the same RuleSet do not invalidate one another. The
// flight registry has a fixed cap and stores no input payload; waiters use the
// bounded cache after a successful load. Waiting observes the caller's context.
func (c *ruleSetInputCache) getOrLoad(
	ctx context.Context,
	ruleset *wafv1alpha1.RuleSet,
	cachedView ruleSetInputView,
	acceptedContentHash string,
	load func(context.Context) (ruleSetInputView, bool, error),
) (ruleSetInputView, bool, error) {
	if err := ctx.Err(); err != nil {
		return ruleSetInputView{}, false, err
	}
	if c == nil {
		view, _, err := load(ctx)
		return view, false, err
	}

	key := ruleSetInputCacheKeyFor(ruleset, cachedView, acceptedContentHash)

	for {
		c.mu.Lock()
		if entry, ok := c.entries[key]; ok {
			c.useClock++
			entry.lastUsed = c.useClock
			c.entries[key] = entry
			inputs := entry.inputs
			c.mu.Unlock()
			view := cachedView
			view.inputs = cloneRuleSetInputs(inputs)
			return view, true, nil
		}

		if flight := c.flights[key]; flight != nil {
			c.mu.Unlock()
			if err := waitForRuleSetInputFlight(ctx, flight); err != nil {
				return ruleSetInputView{}, false, err
			}
			continue
		}

		if len(c.flights) >= maxRuleSetInputCacheFlights {
			c.mu.Unlock()
			view, _, err := load(ctx)
			return view, false, err
		}

		flight := &ruleSetInputCacheFlight{done: make(chan struct{})}
		if c.flights == nil {
			c.flights = make(map[ruleSetInputCacheKey]*ruleSetInputCacheFlight)
		}
		c.flights[key] = flight
		c.mu.Unlock()

		return c.loadFlight(ctx, key, flight, load)
	}
}

func waitForRuleSetInputFlight(
	ctx context.Context,
	flight *ruleSetInputCacheFlight,
) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-flight.done:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if flight.err != nil {
		return flight.err
	}
	if flight.invalidated {
		return errRuleSetInputsChanged
	}
	return nil
}

func (c *ruleSetInputCache) loadFlight(
	ctx context.Context,
	key ruleSetInputCacheKey,
	flight *ruleSetInputCacheFlight,
	load func(context.Context) (ruleSetInputView, bool, error),
) (ruleSetInputView, bool, error) {
	loadCompleted := false
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.flights[key] != flight {
			return
		}
		if !loadCompleted {
			flight.err = errRuleSetInputLoadPanicked
		}
		delete(c.flights, key)
		close(flight.done)
	}()

	view, cacheable, err := load(ctx)
	if err == nil && cacheable {
		c.store(key, flight, view.inputs)
	}
	flight.err = err
	loadCompleted = true
	return view, false, err
}

func (c *ruleSetInputCache) get(
	ruleset *wafv1alpha1.RuleSet,
	cachedView ruleSetInputView,
	acceptedContentHash string,
) (ruleSetInputView, bool) {
	if c == nil {
		return ruleSetInputView{}, false
	}
	key := ruleSetInputCacheKeyFor(ruleset, cachedView, acceptedContentHash)

	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return ruleSetInputView{}, false
	}
	c.useClock++
	entry.lastUsed = c.useClock
	c.entries[key] = entry
	inputs := entry.inputs
	c.mu.Unlock()

	view := cachedView
	view.inputs = cloneRuleSetInputs(inputs)
	return view, true
}

func (c *ruleSetInputCache) remember(
	ctx context.Context,
	ruleset *wafv1alpha1.RuleSet,
	view ruleSetInputView,
	acceptedContentHash string,
) {
	if c == nil || ctx.Err() != nil {
		return
	}
	key := ruleSetInputCacheKeyFor(ruleset, view, acceptedContentHash)

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		c.useClock++
		entry.lastUsed = c.useClock
		c.entries[key] = entry
		c.mu.Unlock()
		return
	}
	if c.flights[key] != nil || len(c.flights) >= maxRuleSetInputCacheFlights {
		c.mu.Unlock()
		return
	}
	flight := &ruleSetInputCacheFlight{done: make(chan struct{})}
	if c.flights == nil {
		c.flights = make(map[ruleSetInputCacheKey]*ruleSetInputCacheFlight)
	}
	c.flights[key] = flight
	c.mu.Unlock()

	_, _, _ = c.loadFlight(ctx, key, flight,
		func(context.Context) (ruleSetInputView, bool, error) {
			return view, true, nil
		})
}

func ruleSetInputCacheKeyFor(
	ruleset *wafv1alpha1.RuleSet,
	cachedView ruleSetInputView,
	acceptedContentHash string,
) ruleSetInputCacheKey {
	return ruleSetInputCacheKey{
		ruleSetName:                types.NamespacedName{Namespace: ruleset.Namespace, Name: ruleset.Name},
		ruleSetUID:                 ruleset.UID,
		ruleSetGeneration:          ruleset.Generation,
		acceptedContentHash:        acceptedContentHash,
		acceptanceStateFingerprint: ruleSetAcceptanceFingerprint(ruleset),
		inputFingerprint:           cachedView.inputFingerprint(),
		inputStateFingerprint:      cachedView.stateFingerprint(),
	}
}

// loadConsistentRuleSetInputView reads payloads only on a cache miss. The
// cached/live metadata check includes RuleSource UID/generation, validation
// annotation and Ready/Degraded state; RuleData UID/generation is checked too.
func loadConsistentRuleSetInputView(
	ctx context.Context,
	apiReader client.Reader,
	ruleset *wafv1alpha1.RuleSet,
	cachedView ruleSetInputView,
	acceptedContentHash string,
	cache *ruleSetInputCache,
) (ruleSetInputView, bool, error) {
	load := func(ctx context.Context) (ruleSetInputView, bool, error) {
		liveView, err := loadRuleSetInputView(ctx, apiReader, ruleset, true)
		if err != nil {
			return ruleSetInputView{}, false, err
		}
		if !cachedView.sameState(liveView) {
			return ruleSetInputView{}, false, errRuleSetInputsChanged
		}
		return liveView, true, nil
	}
	return cache.getOrLoad(ctx, ruleset, cachedView, acceptedContentHash, load)
}

func (c *ruleSetInputCache) store(
	key ruleSetInputCacheKey,
	flight *ruleSetInputCacheFlight,
	inputs assemble.Inputs,
) {
	weight := ruleSetInputCacheWeight(inputs)
	if weight > maxRuleSetInputCacheBytes {
		return
	}

	c.mu.Lock()
	stillCurrent := c.flights[key] == flight && !flight.invalidated
	c.mu.Unlock()
	if !stillCurrent {
		return
	}
	inputs = cloneRuleSetInputs(inputs)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights[key] != flight || flight.invalidated {
		return
	}
	if _, ok := c.entries[key]; ok {
		c.removeLocked(key)
	}
	for len(c.entries) >= maxRuleSetInputCacheEntries || c.bytes+weight > maxRuleSetInputCacheBytes {
		oldest, ok := c.oldestLocked()
		if !ok {
			return
		}
		c.removeLocked(oldest)
		c.evictions++
	}
	c.useClock++
	if c.entries == nil {
		c.entries = make(map[ruleSetInputCacheKey]ruleSetInputCacheEntry)
	}
	c.entries[key] = ruleSetInputCacheEntry{
		key:      key,
		inputs:   inputs,
		weight:   weight,
		lastUsed: c.useClock,
	}
	c.bytes += weight
}

func (c *ruleSetInputCache) invalidate(name types.NamespacedName) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, name)
	for key := range c.entries {
		if key.ruleSetName == name {
			c.removeLocked(key)
		}
	}
	for key, flight := range c.flights {
		if key.ruleSetName == name {
			flight.invalidated = true
		}
	}
}

func (c *ruleSetInputCache) invalidateStaleInputs(ruleset *wafv1alpha1.RuleSet, view ruleSetInputView) {
	if c == nil {
		return
	}
	current := ruleSetInputCacheKeyFor(ruleset, view, "")
	name := current.ruleSetName

	c.mu.Lock()
	defer c.mu.Unlock()
	if previous, ok := c.pending[name]; ok && previous.key == current {
		c.useClock++
		previous.lastUsed = c.useClock
		c.pending[name] = previous
		return
	}
	if len(c.pending) >= maxInputConsistencyRetryStates {
		c.evictOldestPendingLocked()
	}
	c.useClock++
	if c.pending == nil {
		c.pending = make(map[types.NamespacedName]ruleSetInputPendingState)
	}
	c.pending[name] = ruleSetInputPendingState{key: current, lastUsed: c.useClock}

	for cacheKey := range c.entries {
		if cacheKey.ruleSetName == name &&
			(cacheKey.ruleSetUID != current.ruleSetUID ||
				cacheKey.ruleSetGeneration != current.ruleSetGeneration ||
				cacheKey.acceptanceStateFingerprint != current.acceptanceStateFingerprint ||
				cacheKey.inputFingerprint != current.inputFingerprint ||
				cacheKey.inputStateFingerprint != current.inputStateFingerprint) {
			c.removeLocked(cacheKey)
		}
	}
	for cacheKey, flight := range c.flights {
		if cacheKey.ruleSetName == name &&
			(cacheKey.ruleSetUID != current.ruleSetUID ||
				cacheKey.ruleSetGeneration != current.ruleSetGeneration ||
				cacheKey.acceptanceStateFingerprint != current.acceptanceStateFingerprint ||
				cacheKey.inputFingerprint != current.inputFingerprint ||
				cacheKey.inputStateFingerprint != current.inputStateFingerprint) && !flight.invalidated {
			flight.invalidated = true
		}
	}
}

func (c *ruleSetInputCache) clearPendingState(name types.NamespacedName) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, name)
}

func (c *ruleSetInputCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
	c.pending = nil
	c.bytes = 0
	c.evictions = 0
	for _, flight := range c.flights {
		flight.invalidated = true
	}
}

func (c *ruleSetInputCache) evictOldestPendingLocked() {
	var oldest types.NamespacedName
	var lastUsed uint64
	first := true
	for key, state := range c.pending {
		if first || state.lastUsed < lastUsed {
			oldest = key
			lastUsed = state.lastUsed
			first = false
		}
	}
	if !first {
		delete(c.pending, oldest)
	}
}

func (c *ruleSetInputCache) stats() (entries int, retainedBytes int64, evictions uint64) {
	if c == nil {
		return 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.bytes, c.evictions
}

func (c *ruleSetInputCache) removeLocked(key ruleSetInputCacheKey) {
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.bytes -= entry.weight
}

func (c *ruleSetInputCache) oldestLocked() (ruleSetInputCacheKey, bool) {
	var oldest ruleSetInputCacheKey
	var lastUsed uint64
	found := false
	for key, entry := range c.entries {
		if !found || entry.lastUsed < lastUsed {
			oldest = key
			lastUsed = entry.lastUsed
			found = true
		}
	}
	return oldest, found
}

func ruleSetAcceptanceFingerprint(ruleset *wafv1alpha1.RuleSet) string {
	degraded := apimeta.FindStatusCondition(ruleset.Status.Conditions, conditionDegraded)
	if degraded != nil {
		degraded = degraded.DeepCopy()
	}
	raw, err := json.Marshal(struct {
		UID                       types.UID                           `json:"uid"`
		Generation                int64                               `json:"generation"`
		SkipUnsupportedRulesCheck string                              `json:"skip_unsupported_rules_check"`
		AcceptedContent           *wafv1alpha1.RuleSetAcceptedContent `json:"accepted_content,omitempty"`
		Degraded                  *metav1.Condition                   `json:"degraded,omitempty"`
	}{
		UID:                       ruleset.UID,
		Generation:                ruleset.Generation,
		SkipUnsupportedRulesCheck: ruleset.Annotations[wafv1alpha1.AnnotationSkipUnsupportedRulesCheck],
		AcceptedContent:           ruleset.Status.AcceptedContent,
		Degraded:                  degraded,
	})
	if err != nil {
		panic("controller: marshal RuleSet input-cache state: " + err.Error())
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ruleSetInputCacheWeight(inputs assemble.Inputs) int64 {
	const (
		baseOverhead   = 256
		sourceOverhead = 128
		dataOverhead   = 128
		fileOverhead   = 64
	)
	weight := int64(baseOverhead + len(inputs.RuleSetUID) + len(inputs.RuleSetName) + len(inputs.Namespace) + len(inputs.EmptyRulesPolicy))
	for _, source := range inputs.Sources {
		weight += int64(sourceOverhead + len(source.Name) + len(source.UID) + len(source.Rules))
	}
	for _, data := range inputs.Data {
		weight += int64(dataOverhead + len(data.Name) + len(data.UID))
		for name, content := range data.Files {
			weight += int64(fileOverhead + len(name) + len(content))
		}
	}
	return weight
}

func cloneRuleSetInputs(inputs assemble.Inputs) assemble.Inputs {
	clone := inputs
	clone.Sources = append([]assemble.SourceInput(nil), inputs.Sources...)
	clone.Data = make([]assemble.DataInput, len(inputs.Data))
	for i, data := range inputs.Data {
		clone.Data[i] = data
		if data.Files == nil {
			continue
		}
		clone.Data[i].Files = make(map[string]string, len(data.Files))
		for name, content := range data.Files {
			clone.Data[i].Files[name] = content
		}
	}
	return clone
}
