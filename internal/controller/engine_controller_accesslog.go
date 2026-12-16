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
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	accesslogv3 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	grpcaccesslogv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/grpc/v3"
	opentelemetryv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/open_telemetry/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/types/known/anypb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

const (
	wafAccessLogNamePrefix   = "coraza-als-"
	maxEnvoyFilterNameLength = 253
	maxLabelValueLength      = 63
	nameHashLength           = 8

	wafAccessLogLoggerName       = "envoy.access_loggers.open_telemetry"
	hcmNetworkFilterName         = "envoy.filters.network.http_connection_manager"
	referencedServicesAnnotation = "envoyfilter.istio.io/referenced-services"

	accessLogRetryAfter = 30 * time.Second
)

type wafLogCollectorConfig struct {
	address string
	host    string
	port    string
	err     error
}

func parseWAFLogCollectorAddress(address string) wafLogCollectorConfig {
	cfg := wafLogCollectorConfig{address: address}
	if address == "" {
		return cfg
	}

	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		cfg.err = fmt.Errorf("must be <service>.<namespace>.svc.<cluster-domain>:<port>: %w", err)
		return cfg
	}
	if net.ParseIP(host) != nil {
		cfg.err = errors.New("must use a Service DNS name, not an IP address")
		return cfg
	}

	parts := strings.Split(host, ".")
	if len(parts) < 4 || parts[2] != "svc" {
		cfg.err = errors.New("must use a Service FQDN in <service>.<namespace>.svc.<cluster-domain> form")
		return cfg
	}
	if problems := validation.IsDNS1123Subdomain(host); len(problems) > 0 {
		cfg.err = fmt.Errorf("invalid Service FQDN %q: %s", host, strings.Join(problems, "; "))
		return cfg
	}
	if problems := validation.IsDNS1035Label(parts[0]); len(problems) > 0 {
		cfg.err = fmt.Errorf("invalid Service name %q: %s", parts[0], strings.Join(problems, "; "))
		return cfg
	}
	if problems := validation.IsDNS1123Label(parts[1]); len(problems) > 0 {
		cfg.err = fmt.Errorf("invalid namespace %q: %s", parts[1], strings.Join(problems, "; "))
		return cfg
	}
	for _, label := range parts[2:] {
		if problems := validation.IsDNS1123Label(label); len(problems) > 0 {
			cfg.err = fmt.Errorf("invalid cluster-domain label %q: %s", label, strings.Join(problems, "; "))
			return cfg
		}
	}
	for _, r := range portText {
		if r < '0' || r > '9' {
			cfg.err = fmt.Errorf("port %q must be numeric", portText)
			return cfg
		}
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		cfg.err = fmt.Errorf("port %q must be between 1 and 65535", portText)
		return cfg
	}

	cfg.host = host
	cfg.port = strconv.FormatUint(port, 10)
	return cfg
}

func wafAccessLogEnvoyFilterName(engineName string) string {
	return boundedName(wafAccessLogNamePrefix+engineName, maxEnvoyFilterNameLength)
}

func boundedName(value string, maxLength int) string {
	if len(value) <= maxLength {
		return value
	}
	hash := sha256.Sum256([]byte(value))
	prefix := strings.TrimRight(value[:maxLength-nameHashLength-1], "-.")
	return fmt.Sprintf("%s-%x", prefix, hash[:nameHashLength/2])
}

func buildWAFAccessLogEnvoyFilter(
	engine *wafv1alpha1.Engine,
	collector wafLogCollectorConfig,
	istioRevision, driverType string,
) (*unstructured.Unstructured, error) {
	if engine == nil {
		return nil, errors.New("engine is required")
	}
	if collector.err != nil {
		return nil, collector.err
	}
	if collector.host == "" || collector.port == "" {
		return nil, errors.New("collector address is required")
	}
	if targetLabelSelector(engine) == nil {
		return nil, fmt.Errorf("target type %q name %q yields no Gateway target reference", engine.Spec.Target.Type, engine.Spec.Target.Name)
	}

	accessLogger, err := anypb.New(&opentelemetryv3.OpenTelemetryAccessLogConfig{
		CommonConfig: &grpcaccesslogv3.CommonGrpcAccessLogConfig{
			LogName: "coraza-waf-access",
			GrpcService: &corev3.GrpcService{
				TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
					EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
						// shortcut: referenced-services retention was verified on KIND (Istio 1.31.1) but not across Istio upgrades; re-run the design/003 gate scenario after an Istio bump.
						ClusterName: "outbound|" + collector.port + "||" + collector.host,
						Authority:   collector.host,
					},
				},
			},
			TransportApiVersion: corev3.ApiVersion_V3,
		},
		DisableBuiltinLabels: true,
		Attributes: &commonv1.KeyValueList{Values: []*commonv1.KeyValue{
			stringLogAttribute("engine", engine.Name),
			stringLogAttribute("namespace", engine.Namespace),
			stringLogAttribute("driver_type", driverType),
			filterStateLogAttribute("waf_event", "event"),
			filterStateLogAttribute("rule_id", "rule_id"),
			filterStateLogAttribute("action", "action"),
			filterStateLogAttribute("phase", "phase"),
			filterStateLogAttribute("waf_status", "status"),
			filterStateLogAttribute("severity", "severity"),
			filterStateLogAttribute("category", "category"),
			filterStateLogAttribute("inspection_complete", "inspection_complete"),
			filterStateLogAttribute("inspection_reason", "inspection_reason"),
			filterStateLogAttribute("terminal_outcome", "terminal_outcome"),
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("wrap OpenTelemetry access logger: %w", err)
	}
	hcmConfig, err := anypb.New(&hcmv3.HttpConnectionManager{
		AccessLog: []*accesslogv3.AccessLog{{
			Name: wafAccessLogLoggerName,
			ConfigType: &accesslogv3.AccessLog_TypedConfig{
				TypedConfig: accessLogger,
			},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("wrap HTTP connection manager patch: %w", err)
	}
	filterValue, err := protoToMap(&listenerv3.Filter{
		Name: hcmNetworkFilterName,
		ConfigType: &listenerv3.Filter_TypedConfig{
			TypedConfig: hcmConfig,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal HTTP connection manager patch: %w", err)
	}

	labels := map[string]string{
		"app.kubernetes.io/managed-by": "coraza-kubernetes-operator",
		engineNameLabel:                boundedName(engine.Name, maxLabelValueLength),
	}
	if istioRevision != "" {
		labels[istioRevisionLabel] = istioRevision
	}

	envoyFilter := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": envoyFilterGVK.GroupVersion().String(),
		"kind":       envoyFilterGVK.Kind,
		"metadata": map[string]any{
			"name":      wafAccessLogEnvoyFilterName(engine.Name),
			"namespace": engine.Namespace,
		},
		"spec": map[string]any{
			"targetRefs": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "Gateway",
				"name":  engine.Spec.Target.Name,
			}},
			"configPatches": []any{map[string]any{
				"applyTo": "NETWORK_FILTER",
				"match": map[string]any{
					"context": "GATEWAY",
					"listener": map[string]any{
						"filterChain": map[string]any{
							"filter": map[string]any{"name": hcmNetworkFilterName},
						},
					},
				},
				"patch": map[string]any{
					"operation": "MERGE",
					"value":     filterValue,
				},
			}},
		},
	}}
	envoyFilter.SetLabels(labels)
	envoyFilter.SetAnnotations(map[string]string{referencedServicesAnnotation: collector.host})
	envoyFilter.SetGroupVersionKind(envoyFilterGVK)
	return envoyFilter, nil
}

func stringLogAttribute(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{
		Key:   key,
		Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}},
	}
}

func filterStateLogAttribute(key, state string) *commonv1.KeyValue {
	return stringLogAttribute(key, "%FILTER_STATE(wasm.io.coraza.waf.v1."+state+":PLAIN)%")
}

func (r *EngineReconciler) reconcileWAFAccessLog(
	ctx context.Context,
	engine *wafv1alpha1.Engine,
) error {
	if !observabilityEnabled(engine) {
		if err := r.deleteWAFAccessLog(ctx, engine); err != nil {
			return err
		}
		return r.clearObservabilityReady(ctx, engine)
	}

	accepted := engine.Status.AcceptedConfiguration
	if accepted == nil || accepted.FilterStateLogs != wafv1alpha1.FilterStateLogsEnabled ||
		accepted.DriverType != wafv1alpha1.DriverTypeWasm {
		if err := r.deleteWAFAccessLog(ctx, engine); err != nil {
			return err
		}
		return r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "WAFNotProvisioned",
			"No accepted filter-state WAF configuration is attached to the current target")
	}

	var wafFilter unstructured.Unstructured
	wafFilter.SetGroupVersionKind(envoyFilterGVK)
	err := r.Get(ctx, types.NamespacedName{
		Namespace: engine.Namespace,
		Name:      envoyFilterName(engine.Name),
	}, &wafFilter)
	if err != nil && !apierrors.IsNotFound(err) {
		return r.failWAFAccessLog(ctx, engine, fmt.Errorf("get WAF EnvoyFilter: %w", err))
	}
	if apierrors.IsNotFound(err) || !metav1.IsControlledBy(&wafFilter, engine) ||
		wafFilter.GetDeletionTimestamp() != nil ||
		!wafEnvoyFilterTargetsGateway(&wafFilter, engine.Spec.Target.Name) {
		if err := r.deleteWAFAccessLog(ctx, engine); err != nil {
			return err
		}
		return r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "WAFNotProvisioned",
			"No accepted filter-state WAF configuration is attached to the current target")
	}

	if r.wafLogCollector.address == "" || r.wafLogCollector.err != nil {
		if err := r.deleteWAFAccessLog(ctx, engine); err != nil {
			return err
		}
		if r.wafLogCollector.address == "" {
			return r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "CollectorNotConfigured",
				"Set --waf-log-collector-address to an Istio-visible Service FQDN and port")
		}
		return r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "InvalidCollectorAddress",
			"--waf-log-collector-address is invalid; see operator logs and correct it")
	}

	return r.applyWAFAccessLog(ctx, engine, string(accepted.DriverType))
}

func wafEnvoyFilterTargetsGateway(filter *unstructured.Unstructured, gatewayName string) bool {
	targetRefs, found, err := unstructured.NestedSlice(filter.Object, "spec", "targetRefs")
	if err != nil || !found {
		return false
	}
	for _, targetRef := range targetRefs {
		ref, ok := targetRef.(map[string]any)
		if ok && ref["group"] == "gateway.networking.k8s.io" &&
			ref["kind"] == "Gateway" && ref["name"] == gatewayName {
			return true
		}
	}
	return false
}

func (r *EngineReconciler) applyWAFAccessLog(
	ctx context.Context,
	engine *wafv1alpha1.Engine,
	driverType string,
) error {
	envoyFilter, err := buildWAFAccessLogEnvoyFilter(engine, r.wafLogCollector, r.istioRevision, driverType)
	if err != nil {
		return r.failWAFAccessLog(ctx, engine, err)
	}
	if err := controllerutil.SetControllerReference(engine, envoyFilter, r.Scheme); err != nil {
		return r.failWAFAccessLog(ctx, engine, fmt.Errorf("set access-log EnvoyFilter owner reference: %w", err))
	}

	var existing unstructured.Unstructured
	existing.SetGroupVersionKind(envoyFilterGVK)
	err = r.Get(ctx, types.NamespacedName{Namespace: engine.Namespace, Name: envoyFilter.GetName()}, &existing)
	switch {
	case err == nil && !metav1.IsControlledBy(&existing, engine):
		message := fmt.Sprintf("EnvoyFilter %q is not controlled by this Engine and will not be modified", envoyFilter.GetName())
		conditionErr := r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "AccessLogNameConflict", message)
		return errors.Join(fmt.Errorf("refuse to manage foreign access-log EnvoyFilter %q", envoyFilter.GetName()), conditionErr)
	case err == nil && envoyFilterMatches(&existing, envoyFilter):
		return r.setObservabilityReady(ctx, engine, metav1.ConditionTrue, "AccessLogReady",
			"WAF access-log EnvoyFilter is applied; proxy acknowledgement and collector health are not checked")
	case err == nil:
	case !apierrors.IsNotFound(err):
		return r.failWAFAccessLog(ctx, engine, fmt.Errorf("get access-log EnvoyFilter: %w", err))
	}

	if err := serverSideApply(ctx, r.Client, envoyFilter); err != nil {
		return r.failWAFAccessLog(ctx, engine, fmt.Errorf("apply access-log EnvoyFilter: %w", err))
	}
	return r.setObservabilityReady(ctx, engine, metav1.ConditionTrue, "AccessLogReady",
		"WAF access-log EnvoyFilter is applied; proxy acknowledgement and collector health are not checked")
}

func (r *EngineReconciler) failWAFAccessLog(
	ctx context.Context,
	engine *wafv1alpha1.Engine,
	err error,
) error {
	conditionErr := r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "AccessLogProvisioningFailed",
		"Failed to provision WAF access-log EnvoyFilter: "+err.Error())
	return errors.Join(err, conditionErr)
}

// conditionPatchBase returns the freshest same-object, same-generation copy of
// engine. The cached object can lag the status write this reconcile just made.
func (r *EngineReconciler) conditionPatchBase(ctx context.Context, engine *wafv1alpha1.Engine) *wafv1alpha1.Engine {
	if r.APIReader == nil {
		return engine
	}
	var latest wafv1alpha1.Engine
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(engine), &latest); err != nil ||
		latest.UID != engine.UID || latest.Generation != engine.Generation || latest.DeletionTimestamp != nil {
		return engine
	}
	return &latest
}

func hasObservabilityCondition(engine *wafv1alpha1.Engine) bool {
	return engine.Status != nil && apimeta.FindStatusCondition(engine.Status.Conditions, conditionObservabilityReady) != nil
}

func observabilityConditionCurrent(
	engine *wafv1alpha1.Engine,
	generation int64,
	status metav1.ConditionStatus,
	reason, message string,
) bool {
	if engine.Status == nil {
		return false
	}
	current := apimeta.FindStatusCondition(engine.Status.Conditions, conditionObservabilityReady)
	return current != nil && current.Status == status && current.Reason == reason &&
		current.Message == message && current.ObservedGeneration == generation
}

func (r *EngineReconciler) setObservabilityReady(
	ctx context.Context,
	engine *wafv1alpha1.Engine,
	status metav1.ConditionStatus,
	reason, message string,
) error {
	message = truncateMessage(message, maxConditionMessageBytes)
	if observabilityConditionCurrent(engine, engine.Generation, status, reason, message) {
		return nil
	}
	// The cached Engine lags the status write this reconcile already made.
	// Patching that stale baseline either conflicts under the optimistic lock
	// or, without it, drops the conditions written in between.
	base := r.conditionPatchBase(ctx, engine)
	if observabilityConditionCurrent(base, engine.Generation, status, reason, message) {
		engine.Status = base.Status
		engine.ResourceVersion = base.ResourceVersion
		return nil
	}

	original := base.DeepCopy()
	updated := base.DeepCopy()
	if updated.Status == nil {
		updated.Status = &wafv1alpha1.EngineStatus{}
	}
	var conditions []metav1.Condition
	if base.Status != nil {
		conditions = base.Status.Conditions
	}
	before := snapshotConditions(conditions)
	if status == metav1.ConditionTrue {
		setCondition(&updated.Status.Conditions, engine.Generation, conditionObservabilityReady, metav1.ConditionTrue, reason, message)
	} else {
		setCondition(&updated.Status.Conditions, engine.Generation, conditionObservabilityReady, metav1.ConditionFalse, reason, message)
	}
	if err := r.Status().Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch ObservabilityReady condition: %w", err)
	}
	engine.Status = updated.Status
	engine.ResourceVersion = updated.ResourceVersion
	logConditionTransitions(logf.FromContext(ctx), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: engine.Namespace, Name: engine.Name},
	}, "Engine", before, updated.Status.Conditions)
	if r.Recorder != nil && reason != "WAFNotProvisioned" {
		eventType := "Normal"
		if status == metav1.ConditionFalse {
			eventType = "Warning"
		}
		r.Recorder.Eventf(updated, nil, eventType, reason, "AccessLog", truncateEventNote(message))
	}
	return nil
}

func (r *EngineReconciler) clearObservabilityReady(ctx context.Context, engine *wafv1alpha1.Engine) error {
	if !hasObservabilityCondition(engine) {
		return nil
	}
	base := r.conditionPatchBase(ctx, engine)
	if !hasObservabilityCondition(base) {
		engine.Status = base.Status
		engine.ResourceVersion = base.ResourceVersion
		return nil
	}

	original := base.DeepCopy()
	updated := base.DeepCopy()
	before := snapshotConditions(base.Status.Conditions)
	apimeta.RemoveStatusCondition(&updated.Status.Conditions, conditionObservabilityReady)
	if err := r.Status().Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("clear ObservabilityReady condition: %w", err)
	}
	engine.Status = updated.Status
	engine.ResourceVersion = updated.ResourceVersion
	logConditionTransitions(logf.FromContext(ctx), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: engine.Namespace, Name: engine.Name},
	}, "Engine", before, updated.Status.Conditions)
	return nil
}

func (r *EngineReconciler) deleteWAFAccessLog(ctx context.Context, engine *wafv1alpha1.Engine) error {
	var envoyFilter unstructured.Unstructured
	envoyFilter.SetGroupVersionKind(envoyFilterGVK)
	envoyFilter.SetNamespace(engine.Namespace)
	envoyFilter.SetName(wafAccessLogEnvoyFilterName(engine.Name))

	if err := r.Get(ctx, client.ObjectKeyFromObject(&envoyFilter), &envoyFilter); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get access-log EnvoyFilter for cleanup: %w", err)
	}
	if !metav1.IsControlledBy(&envoyFilter, engine) {
		return nil
	}
	uid := envoyFilter.GetUID()
	if err := r.Delete(ctx, &envoyFilter, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete access-log EnvoyFilter: %w", err)
	}
	return nil
}

func accessLogRetryResult(result ctrl.Result, err error) ctrl.Result {
	if err != nil {
		// Logger-only failures use a fixed retry instead of controller error backoff.
		result = earlierRequeue(result, accessLogRetryAfter)
	}
	return result
}

func earlierRequeue(result ctrl.Result, after time.Duration) ctrl.Result {
	if result.RequeueAfter == 0 || after < result.RequeueAfter {
		result.RequeueAfter = after
	}
	return result
}
