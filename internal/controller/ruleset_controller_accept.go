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
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
	"github.com/networking-incubator/coraza-kubernetes-operator/internal/rulesets/assemble"
)

// -----------------------------------------------------------------------------
// RuleSetReconciler - Content Acceptance
// -----------------------------------------------------------------------------

// acceptRules records the content hash of the assembled RuleSet and marks it
// Ready in one status patch. The inputs are re-read first: if the RuleSet, any
// RuleSource, or any RuleData changed since they were loaded, nothing is
// accepted and the RuleSet is requeued.
func (r *RuleSetReconciler) acceptRules(
	ctx context.Context,
	log logr.Logger,
	req ctrl.Request,
	ruleset *wafv1alpha1.RuleSet,
	hash string,
	inputs assemble.Inputs,
	unsupportedMsg string,
) (ctrl.Result, error) {
	changed, err := ruleSetInputsChanged(ctx, r.Client, ruleset, inputs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		logInfo(log, req, "RuleSet", "Inputs changed before acceptance; requeueing")
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}

	statusMsg := buildAcceptReadyMessage(ruleset.Namespace, ruleset.Name, unsupportedMsg)
	if err := patchRuleSetAccepted(ctx, r.Status(), r.Recorder, log, req, ruleset, hash, statusMsg); err != nil {
		return ctrl.Result{}, err
	}
	logInfo(log, req, "RuleSet", "Accepted rules", "contentHash", hash)
	return ctrl.Result{}, nil
}

// isRuleSetContentAccepted reports whether status.acceptedContent already
// records contentHash for the RuleSet's current generation.
func isRuleSetContentAccepted(ruleset *wafv1alpha1.RuleSet, contentHash string) bool {
	accepted := ruleset.Status.AcceptedContent
	return accepted != nil &&
		accepted.ObservedGeneration == ruleset.Generation &&
		accepted.ContentHash == contentHash
}

// patchRuleSetAccepted records the accepted content and marks the RuleSet
// Ready in a single status patch, so a Ready condition is never observed
// without the matching accepted record.
func patchRuleSetAccepted(
	ctx context.Context,
	statusWriter client.StatusWriter,
	recorder events.EventRecorder,
	log logr.Logger,
	req ctrl.Request,
	ruleset *wafv1alpha1.RuleSet,
	contentHash, message string,
) error {
	recorder.Eventf(ruleset, nil, "Normal", ruleSetReadyReasonRulesAccepted, "Reconcile", truncateEventNote(message))
	return patchStatus(ctx, statusWriter, log, req, "RuleSet", ruleset, &ruleset.Status.Conditions, "Failed to patch status", func() {
		ruleset.Status.AcceptedContent = &wafv1alpha1.RuleSetAcceptedContent{
			ObservedGeneration: ruleset.Generation,
			ContentHash:        contentHash,
		}
		applyStatusReady(&ruleset.Status.Conditions, ruleset.Generation, ruleSetReadyReasonRulesAccepted, message)
	})
}
