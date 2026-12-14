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

package xds

import (
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics is the bounded serving-plane metric set. Labels never carry hashes,
// nonces, tokens, proxy IDs, rule bodies, or RuleData.
type Metrics struct {
	streamsActive           prometheus.Gauge
	streamReconnects        prometheus.Counter
	streamLimitRejections   prometheus.Counter
	acks                    prometheus.Counter
	nacks                   *prometheus.CounterVec
	authFailures            *prometheus.CounterVec
	authSuccesses           prometheus.Counter
	authThrottled           prometheus.Counter
	refusals                *prometheus.CounterVec
	publicationLag          prometheus.GaugeFunc
	lagMu                   sync.RWMutex
	lagSource               func() float64
	hashMismatch            prometheus.Counter
	coldReconstruction      prometheus.Counter
	snapshotVersionInfo     *prometheus.GaugeVec
	wasmAssetRequests       *prometheus.CounterVec
	bundledManifestVerified prometheus.Gauge
	servingCertNotAfter     prometheus.Gauge
	caNotAfter              prometheus.Gauge
	servingCertVerified     prometheus.Gauge

	maxStreams          prometheus.Gauge
	streamsAdmitted     prometheus.GaugeFunc
	admittedSource      atomic.Pointer[func() float64]
	responses           prometheus.Counter
	streamCloses        *prometheus.CounterVec
	tokenReviewDuration *prometheus.HistogramVec
}

// NewMetrics registers the serving-plane metrics with reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		streamsActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_xds_streams_active",
			Help: "Number of active ECDS streams served by this replica.",
		}),
		streamReconnects: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_stream_reconnects_total",
			Help: "Total ECDS streams registered, including reconnects.",
		}),
		streamLimitRejections: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_stream_limit_rejections_total",
			Help: "Total ECDS streams rejected because a concurrency limit was exceeded.",
		}),
		acks: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_acks_total",
			Help: "Total ECDS responses acknowledged by the client.",
		}),
		nacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coraza_xds_nacks_total",
			Help: "Total ECDS responses rejected by the client, by bounded reason.",
		}, []string{"reason"}),
		authFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coraza_xds_auth_failures_total",
			Help: "Total ECDS authentication and authorization failures, by bounded result.",
		}, []string{"result"}),
		authSuccesses: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_auth_successes_total",
			Help: "Total ECDS streams successfully authenticated by this replica.",
		}),
		authThrottled: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_auth_throttled_total",
			Help: "Total ECDS authentication attempts rejected by the per-peer failure rate limit.",
		}),
		refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coraza_xds_refusals_total",
			Help: "Total ECDS requests and streams refused or reset by the listener, by bounded reason.",
		}, []string{"reason"}),
		hashMismatch: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_hash_mismatch_total",
			Help: "Total accepted configurations whose local reconstruction did not match.",
		}),
		coldReconstruction: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_cold_reconstruction_failures_total",
			Help: "Total accepted configurations a cold replica could not reconstruct at startup.",
		}),
		snapshotVersionInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "coraza_xds_snapshot_version_info",
			Help: "Information about the snapshot served for an Engine. Value is always 1.",
		}, []string{"namespace", "engine"}),
		wasmAssetRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coraza_wasm_asset_requests_total",
			Help: "Total WASM asset HTTP requests, by response status code.",
		}, []string{"code"}),
		bundledManifestVerified: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_bundled_manifest_verified",
			Help: "Whether every bundled WASM manifest entry exists and matches its digest (1=yes, 0=no).",
		}),
		servingCertNotAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_xds_serving_cert_not_after_seconds",
			Help: "Unix time at which the loaded xDS serving certificate expires (0 until one is loaded).",
		}),
		caNotAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_xds_ca_not_after_seconds",
			Help: "Unix time at which the CA chain that verifies the xDS serving certificate expires (0 until both are loaded).",
		}),
		servingCertVerified: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_xds_serving_cert_verified",
			Help: "Whether the xDS CA bundle this pod cached verifies its loaded serving certificate (1=yes, 0=no or not loaded yet; pair with coraza_xds_ca_not_after_seconds > 0).",
		}),

		maxStreams: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "coraza_xds_max_streams",
			Help: "Configured limit of concurrent ECDS streams served by this replica.",
		}),
		responses: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "coraza_xds_responses_total",
			Help: "Total ECDS discovery responses handed to a stream for sending.",
		}),
		streamCloses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coraza_xds_stream_closes_total",
			Help: "Total registered ECDS streams that ended, by bounded cause.",
		}, []string{"cause"}),
		tokenReviewDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "coraza_xds_token_review_duration_seconds",
			Help:    "Duration of each TokenReview API call attempt, by result.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"result"}),
	}

	// The gauge must age between reconciles: a stuck Engine returns without a
	// requeue, so the value is computed at scrape time from the source.
	m.publicationLag = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "coraza_xds_publication_lag_seconds",
		Help: "Seconds since this replica first observed an accepted configuration it could not publish.",
	}, m.publicationLagSeconds)

	// Read at scrape time from the counter the stream limit is enforced on,
	// so it cannot drift from it.
	m.streamsAdmitted = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "coraza_xds_streams_admitted",
		Help: "ECDS streams admitted against --xds-max-streams on this replica, including authenticated streams not yet registered by an authorized subscription.",
	}, m.streamsAdmittedCount)
	// Close causes and TokenReview results are exported at 0 from the start,
	// so rate() and absent() see 0 rather than no data.
	for _, cause := range streamCloseCauses {
		m.streamCloses.WithLabelValues(cause)
	}
	for _, result := range []string{TokenReviewSuccess, TokenReviewError} {
		m.tokenReviewDuration.WithLabelValues(result)
	}

	for _, collector := range []prometheus.Collector{
		m.streamsActive, m.streamReconnects, m.streamLimitRejections, m.acks,
		m.nacks, m.authFailures, m.authSuccesses,
		m.authThrottled, m.refusals,
		m.publicationLag, m.hashMismatch, m.coldReconstruction,
		m.snapshotVersionInfo, m.wasmAssetRequests, m.bundledManifestVerified,
		m.servingCertNotAfter, m.caNotAfter, m.servingCertVerified,
		m.maxStreams, m.streamsAdmitted, m.responses, m.streamCloses, m.tokenReviewDuration,
	} {
		if err := reg.Register(collector); err != nil {
			return nil, err
		}
	}

	return m, nil
}

// StreamOpened records a registered stream.
func (m *Metrics) StreamOpened() {
	if m == nil {
		return
	}
	m.streamsActive.Inc()
	m.streamReconnects.Inc()
}

// StreamClosed records a closed stream.
func (m *Metrics) StreamClosed() {
	if m == nil {
		return
	}
	m.streamsActive.Dec()
}

// StreamLimitRejected records a stream rejected by a concurrency limit.
func (m *Metrics) StreamLimitRejected() {
	if m == nil {
		return
	}
	m.streamLimitRejections.Inc()
}

// Ack records an acknowledged response.
func (m *Metrics) Ack() {
	if m == nil {
		return
	}
	m.acks.Inc()
}

// NACK reasons. The set is fixed so the label stays bounded.
const (
	// NackRejected is a NACK the server answers with a retry after a back-off.
	NackRejected = "rejected"
	// NackIgnored is a stale or repeated NACK the server does not act on.
	NackIgnored = "ignored"
)

// Nack records a rejected response. reason must be one of the Nack constants.
func (m *Metrics) Nack(reason string) {
	if m == nil {
		return
	}
	m.nacks.WithLabelValues(reason).Inc()
}

// Authentication failure results. The set is fixed so the label stays bounded.
const (
	// AuthFailureUnauthorized is an identity not authorized for the resource.
	AuthFailureUnauthorized = "unauthorized"
	// AuthFailureError is a failed or rejected authentication.
	AuthFailureError = "error"
)

// AuthFailure records an authentication or authorization failure. result must
// be one of the AuthFailure constants.
func (m *Metrics) AuthFailure(result string) {
	if m == nil {
		return
	}
	m.authFailures.WithLabelValues(result).Inc()
}

// AuthSuccess records a successful stream authentication. Successes are kept
// off the failures counter so its rate stays alertable.
func (m *Metrics) AuthSuccess() {
	if m == nil {
		return
	}
	m.authSuccesses.Inc()
}

// AuthThrottled records an authentication attempt rejected by the failure limiter.
func (m *Metrics) AuthThrottled() {
	if m == nil {
		return
	}
	m.authThrottled.Inc()
}

// Refusal reasons. The set is fixed so the label stays bounded.
const (
	// RefusalMethod is a gRPC method other than the ECDS stream.
	RefusalMethod = "method"
	// RefusalRequestSize is a request message above the request-size limit.
	RefusalRequestSize = "request_size"
	// RefusalSlowRequest is a request message that did not arrive in time.
	RefusalSlowRequest = "slow_request"
	// RefusalWriteTimeout is a peer that stopped reading responses.
	RefusalWriteTimeout = "write_timeout"
	// RefusalInvalidRequest is a discovery request no Envoy sends: another
	// type URL, a malformed subscription or an oversized field.
	RefusalInvalidRequest = "invalid_request"
	// RefusalResponseBudget is an identity asking for full responses faster
	// than its budget allows.
	RefusalResponseBudget = "response_budget"
	// RefusalConnectionEvicted is a connection without an admitted ECDS
	// stream closed to make room for a newer one.
	RefusalConnectionEvicted = "connection_evicted"
	// RefusalAuthenticationQueue is a stream that waited too long for an
	// authentication slot and a review permit.
	RefusalAuthenticationQueue = "authentication_queue"
	// RefusalUnauthorized is a stream whose identity no Engine grants.
	RefusalUnauthorized = "unauthorized"
)

// Refused records a refused request or a reset stream. reason must be one of
// the Refusal constants.
func (m *Metrics) Refused(reason string) {
	if m == nil {
		return
	}
	m.refusals.WithLabelValues(reason).Inc()
}

// SetPublicationLagSource installs the function that reports the age of the
// oldest unpublished accepted configuration. It runs on every scrape.
func (m *Metrics) SetPublicationLagSource(source func() float64) {
	if m == nil {
		return
	}
	m.lagMu.Lock()
	m.lagSource = source
	m.lagMu.Unlock()
}

func (m *Metrics) publicationLagSeconds() float64 {
	m.lagMu.RLock()
	source := m.lagSource
	m.lagMu.RUnlock()
	if source == nil {
		return 0
	}
	return source()
}

// HashMismatch records a reconstruction mismatch.
func (m *Metrics) HashMismatch() {
	if m == nil {
		return
	}
	m.hashMismatch.Inc()
}

// ColdReconstructionFailure records a cold-start reconstruction failure.
func (m *Metrics) ColdReconstructionFailure() {
	if m == nil {
		return
	}
	m.coldReconstruction.Inc()
}

// SetSnapshotVersion records that a snapshot is served for an Engine.
func (m *Metrics) SetSnapshotVersion(namespace, engine string) {
	if m == nil {
		return
	}
	m.snapshotVersionInfo.WithLabelValues(namespace, engine).Set(1)
}

// ForgetSnapshot removes the snapshot info series for an Engine.
func (m *Metrics) ForgetSnapshot(namespace, engine string) {
	if m == nil {
		return
	}
	m.snapshotVersionInfo.DeleteLabelValues(namespace, engine)
}

// AssetRequest records one WASM asset request by response code.
func (m *Metrics) AssetRequest(code int) {
	if m == nil {
		return
	}
	m.wasmAssetRequests.WithLabelValues(strconv.Itoa(code)).Inc()
}

// SetManifestVerified records the bundled manifest verification result.
func (m *Metrics) SetManifestVerified(verified bool) {
	if m == nil {
		return
	}
	value := 0.0
	if verified {
		value = 1
	}
	m.bundledManifestVerified.Set(value)
}

// SetServingCertNotAfter records when the loaded serving certificate expires.
func (m *Metrics) SetServingCertNotAfter(notAfter time.Time) {
	if m == nil {
		return
	}
	m.servingCertNotAfter.Set(float64(notAfter.Unix()))
}

// SetCANotAfter records when the CA chain of the serving certificate expires.
func (m *Metrics) SetCANotAfter(notAfter time.Time) {
	if m == nil {
		return
	}
	m.caNotAfter.Set(float64(notAfter.Unix()))
}

// SetServingCertVerified records whether the cached CA bundle verifies the
// loaded serving certificate.
func (m *Metrics) SetServingCertVerified(verified bool) {
	if m == nil {
		return
	}
	value := 0.0
	if verified {
		value = 1
	}
	m.servingCertVerified.Set(value)
}

// SetMaxStreams records the configured concurrent ECDS stream limit.
func (m *Metrics) SetMaxStreams(limit int) {
	if m == nil {
		return
	}
	m.maxStreams.Set(float64(limit))
}

// SetStreamsAdmittedSource installs the function that reports how many
// streams hold a slot against the stream limit. It runs on every scrape.
func (m *Metrics) SetStreamsAdmittedSource(source func() float64) {
	if m == nil {
		return
	}
	m.admittedSource.Store(&source)
}

func (m *Metrics) streamsAdmittedCount() float64 {
	if source := m.admittedSource.Load(); source != nil && *source != nil {
		return (*source)()
	}
	return 0
}

// Response records one ECDS discovery response handed to a stream.
func (m *Metrics) Response() {
	if m == nil {
		return
	}
	m.responses.Inc()
}

// Stream close causes. The set is fixed so the label stays bounded.
const (
	// StreamCloseLifetimeExpired is a stream closed at its maximum lifetime.
	StreamCloseLifetimeExpired = "lifetime_expired"
	// StreamCloseRevoked is a stream whose authorization was revoked.
	StreamCloseRevoked = "revoked"
	// StreamCloseRevalidateFailed is a stream whose token failed revalidation.
	StreamCloseRevalidateFailed = "revalidate_failed"
	// StreamCloseResubscribe is a stream closed so its client resubscribes.
	StreamCloseResubscribe = "resubscribe"
	// StreamCloseOther is a stream that ended without a lifecycle
	// cancellation: the peer closed it, or the handler returned, including
	// with a server error such as a refusal counted in coraza_xds_refusals_total.
	// Shutdown closes land here too: the listener closes connections while
	// the registry cancels streams, so neither cause wins reliably.
	StreamCloseOther = "other"
)

// streamCloseCauses is every cause label, derived from lifecycleCloses.
var streamCloseCauses = func() []string {
	causes := []string{StreamCloseOther}
	for _, entry := range lifecycleCloses {
		if !slices.Contains(causes, entry.label) {
			causes = append(causes, entry.label)
		}
	}
	return causes
}()

// streamCloseCause maps a stream context cause to its bounded label.
func streamCloseCause(cause error) string {
	for _, entry := range lifecycleCloses {
		if cause == entry.err {
			return entry.label
		}
	}
	return StreamCloseOther
}

// StreamEnded records why a registered stream ended. cause is the stream
// context's cause, nil when the context is still live.
func (m *Metrics) StreamEnded(cause error) {
	if m == nil {
		return
	}
	m.streamCloses.WithLabelValues(streamCloseCause(cause)).Inc()
}

// TokenReview results. The set is fixed so the label stays bounded.
const (
	// TokenReviewSuccess is an attempt the API server answered, whether or
	// not it authenticated the token.
	TokenReviewSuccess = "success"
	// TokenReviewError is an attempt that failed, timed out or panicked.
	TokenReviewError = "error"
)

// TokenReviewObserved records the duration of one TokenReview attempt.
func (m *Metrics) TokenReviewObserved(err error, duration time.Duration) {
	if m == nil {
		return
	}
	result := TokenReviewSuccess
	if err != nil {
		result = TokenReviewError
	}
	m.tokenReviewDuration.WithLabelValues(result).Observe(duration.Seconds())
}
