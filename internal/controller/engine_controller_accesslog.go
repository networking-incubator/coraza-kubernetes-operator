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
	if problems := validation.IsDNS1123Subdomain(strings.Join(parts[3:], ".")); len(problems) > 0 {
		cfg.err = fmt.Errorf("invalid cluster domain %q: %s", strings.Join(parts[3:], "."), strings.Join(problems, "; "))
		return cfg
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
	return fmt.Sprintf("%s-%x", value[:maxLength-nameHashLength-1], hash[:nameHashLength/2])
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
			GrpcService: &corev3.GrpcService{
				TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
					EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
						// shortcut: missing-Service cluster behavior is unverified; run the KIND spike before shipping.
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
	return stringLogAttribute(key, "%FILTER_STATE(wasm.io.coraza.waf."+state+":PLAIN)%")
}

func (r *EngineReconciler) reconcileWAFAccessLogConfig(ctx context.Context, engine *wafv1alpha1.Engine) error {
	if observabilityEnabled(engine) && r.wafLogCollector.address != "" && r.wafLogCollector.err == nil {
		return nil
	}

	var errs []error
	if err := r.deleteWAFAccessLog(ctx, engine); err != nil {
		errs = append(errs, err)
	}

	switch {
	case !observabilityEnabled(engine):
		if err := r.clearObservabilityReady(ctx, engine); err != nil {
			errs = append(errs, err)
		}
	case r.wafLogCollector.address == "":
		err := r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "CollectorNotConfigured",
			"Set --waf-log-collector-address to an Istio-visible Service FQDN and port")
		if err != nil {
			errs = append(errs, err)
		}
	case r.wafLogCollector.err != nil:
		err := r.setObservabilityReady(ctx, engine, metav1.ConditionFalse, "InvalidCollectorAddress",
			"Invalid --waf-log-collector-address: "+r.wafLogCollector.err.Error())
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (r *EngineReconciler) reconcileWAFAccessLog(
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
		"Failed to apply WAF access-log EnvoyFilter: "+err.Error())
	return errors.Join(err, conditionErr)
}

func (r *EngineReconciler) setObservabilityReady(
	ctx context.Context,
	engine *wafv1alpha1.Engine,
	status metav1.ConditionStatus,
	reason, message string,
) error {
	if engine.Status == nil {
		engine.Status = &wafv1alpha1.EngineStatus{}
	}
	message = truncateMessage(message, maxConditionMessageBytes)
	current := apimeta.FindStatusCondition(engine.Status.Conditions, conditionObservabilityReady)
	if current != nil && current.Status == status && current.Reason == reason &&
		current.Message == message && current.ObservedGeneration == engine.Generation {
		return nil
	}

	patch := client.MergeFrom(engine.DeepCopy())
	before := snapshotConditions(engine.Status.Conditions)
	if status == metav1.ConditionTrue {
		setConditionTrue(&engine.Status.Conditions, engine.Generation, conditionObservabilityReady, reason, message)
	} else {
		setConditionFalse(&engine.Status.Conditions, engine.Generation, conditionObservabilityReady, reason, message)
	}
	if err := r.Status().Patch(ctx, engine, patch); err != nil {
		return fmt.Errorf("patch ObservabilityReady condition: %w", err)
	}
	logConditionTransitions(logf.FromContext(ctx), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: engine.Namespace, Name: engine.Name},
	}, "Engine", before, engine.Status.Conditions)
	if r.Recorder != nil {
		eventType := "Normal"
		if status == metav1.ConditionFalse {
			eventType = "Warning"
		}
		r.Recorder.Eventf(engine, nil, eventType, reason, "AccessLog", truncateEventNote(message))
	}
	return nil
}

func (r *EngineReconciler) clearObservabilityReady(ctx context.Context, engine *wafv1alpha1.Engine) error {
	if engine.Status == nil || apimeta.FindStatusCondition(engine.Status.Conditions, conditionObservabilityReady) == nil {
		return nil
	}

	patch := client.MergeFrom(engine.DeepCopy())
	before := snapshotConditions(engine.Status.Conditions)
	apimeta.RemoveStatusCondition(&engine.Status.Conditions, conditionObservabilityReady)
	if err := r.Status().Patch(ctx, engine, patch); err != nil {
		return fmt.Errorf("clear ObservabilityReady condition: %w", err)
	}
	logConditionTransitions(logf.FromContext(ctx), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: engine.Namespace, Name: engine.Name},
	}, "Engine", before, engine.Status.Conditions)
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
	if err := r.Delete(ctx, &envoyFilter); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete access-log EnvoyFilter: %w", err)
	}
	return nil
}

func accessLogRetryResult(result ctrl.Result, err error) ctrl.Result {
	if err != nil && (result.RequeueAfter == 0 || result.RequeueAfter > accessLogRetryAfter) {
		result.RequeueAfter = accessLogRetryAfter
	}
	return result
}
