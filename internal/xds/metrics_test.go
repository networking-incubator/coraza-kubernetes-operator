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
	"context"
	"errors"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	authv1 "k8s.io/api/authentication/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// streamClosesTotal sums coraza_xds_stream_closes_total over every cause.
func streamClosesTotal(metrics *Metrics) float64 {
	var total float64
	for _, cause := range streamCloseCauses {
		total += testutil.ToFloat64(metrics.streamCloses.WithLabelValues(cause))
	}
	return total
}

// histogramSamples returns how many observations vec holds for result.
func histogramSamples(t *testing.T, vec *prometheus.HistogramVec, result string) uint64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(vec))
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "result" && label.GetValue() == result {
					return metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

func TestNewDependenciesSetsMaxStreams(t *testing.T) {
	tests := []struct {
		name   string
		limits Limits
		want   float64
	}{
		{name: "default", want: DefaultMaxStreams},
		{name: "configured", limits: Limits{MaxStreams: 64}, want: 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, err := NewDependencies(Config{
				KubeClient:  k8sfake.NewSimpleClientset(),
				BindAddress: "127.0.0.1:0",
				CertDir:     t.TempDir(),
				Limits:      tt.limits,
				Registry:    prometheus.NewRegistry(),
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, testutil.ToFloat64(deps.Metrics.maxStreams))
			require.Same(t, deps.Metrics, deps.Auth.Metrics, "TokenReview attempts must be recorded")
		})
	}
}

func TestStreamCountsEachResponseSent(t *testing.T) {
	fixture := newStreamFixture(t)
	require.NoError(t, fixture.store.Replace(fixture.snapshot(t, "v1")))

	stream := fixture.open(t, validToken, fixture.resourceName)
	first := recv(t, stream)
	require.Equal(t, float64(1), testutil.ToFloat64(fixture.metrics.responses))

	send(t, stream, &discoveryv3.DiscoveryRequest{
		Node:          &corev3.Node{Id: fixture.proxyID},
		ResourceNames: []string{fixture.resourceName},
		VersionInfo:   first.GetVersionInfo(),
		ResponseNonce: first.GetNonce(),
	})
	require.NoError(t, fixture.store.Replace(fixture.snapshot(t, "v2")))
	_ = recv(t, stream)
	require.Equal(t, float64(2), testutil.ToFloat64(fixture.metrics.responses))
}

// Closes track registrations: a stream refused before it registers is in
// neither count.
func TestStreamClosesTrackRegisteredStreams(t *testing.T) {
	fixture := newStreamFixture(t)
	require.NoError(t, fixture.store.Replace(fixture.snapshot(t, "v1")))

	refused := fixture.open(t, otherToken, fixture.resourceName)
	require.Equal(t, codes.Unauthenticated, recvCode(t, refused))

	stream := fixture.open(t, validToken, fixture.resourceName)
	_ = recv(t, stream)
	fixture.awaitWritten(t)
	fixture.authz.RevokeAndNotify(fixture.resourceName)
	require.Equal(t, codes.PermissionDenied, recvCode(t, stream))

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(fixture.metrics.streamsActive) == 0
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, float64(1), testutil.ToFloat64(fixture.metrics.streamReconnects))
	require.Equal(t, float64(1), testutil.ToFloat64(fixture.metrics.streamCloses.WithLabelValues(StreamCloseRevoked)))
	require.Equal(t, float64(1), streamClosesTotal(fixture.metrics))
}

// Each TokenReview attempt is observed, retries included. A review that
// rejects the token is an answered call, so it is a success.
func TestTokenReviewDurationIsObservedPerAttempt(t *testing.T) {
	attempts := 0
	client, _ := reviewServer(t, func(request *authv1.TokenReview) (*authv1.TokenReview, error) {
		attempts++
		switch {
		case attempts <= 2:
			return nil, errors.New("transient")
		case request.Spec.Token == "rejected":
			return rejectedReview(), nil
		}
		return authenticatedReview("system:serviceaccount:shop:gateway")(request)
	})
	metrics, err := NewMetrics(prometheus.NewRegistry())
	require.NoError(t, err)
	auth := NewAuthenticator(client.AuthenticationV1().TokenReviews(), "", time.Minute, time.Minute, time.Second, 2)
	auth.Metrics = metrics

	_, err = auth.Authenticate(context.Background(), testToken)
	require.NoError(t, err)
	require.Equal(t, uint64(2), histogramSamples(t, metrics.tokenReviewDuration, TokenReviewError))
	require.Equal(t, uint64(1), histogramSamples(t, metrics.tokenReviewDuration, TokenReviewSuccess))

	_, err = auth.Authenticate(context.Background(), "rejected")
	require.ErrorIs(t, err, ErrUnauthenticated)
	require.Equal(t, uint64(2), histogramSamples(t, metrics.tokenReviewDuration, TokenReviewSuccess))
}

// Admitted streams are what --xds-max-streams bounds: an admitted stream
// counts before it is authorized, while the active gauge counts it only once
// it registers.
func TestStreamsAdmittedTracksStreamLimitSlots(t *testing.T) {
	fixture := newStreamFixture(t)
	require.NoError(t, fixture.store.Replace(fixture.snapshot(t, "v1")))

	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+validToken))
	defer cancel()
	stream, err := fixture.client.StreamExtensionConfigs(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(fixture.metrics.streamsAdmitted) == 1
	}, 5*time.Second, 10*time.Millisecond, "an admitted stream holds a slot before it is authorized")
	require.Zero(t, testutil.ToFloat64(fixture.metrics.streamsActive))

	send(t, stream, &discoveryv3.DiscoveryRequest{Node: &corev3.Node{Id: fixture.proxyID}, ResourceNames: []string{fixture.resourceName}})
	_ = recv(t, stream)
	require.Equal(t, float64(1), testutil.ToFloat64(fixture.metrics.streamsActive))
	require.Equal(t, float64(1), testutil.ToFloat64(fixture.metrics.streamsAdmitted))

	cancel()
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(fixture.metrics.streamsAdmitted) == 0
	}, 5*time.Second, 10*time.Millisecond)
	// A peer close is not lifecycle-owned, so it is counted as "other".
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(fixture.metrics.streamCloses.WithLabelValues(StreamCloseOther)) == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, float64(1), streamClosesTotal(fixture.metrics))
}

// lifecycleStatus keeps the statuses it returned before the table, and every
// row of the table drives both the status and the close cause.
func TestLifecycleClosesDriveStatusAndCause(t *testing.T) {
	statuses := map[error]*status.Status{
		ErrRevoked:          status.New(codes.PermissionDenied, "resource is not authorized"),
		ErrRevalidateFailed: status.New(codes.Unauthenticated, "authentication failed"),
		ErrLifetimeExpired:  status.New(codes.Unavailable, "stream must be re-established"),
		ErrServerShutdown:   status.New(codes.Unavailable, "stream must be re-established"),
		ErrResubscribe:      status.New(codes.Unavailable, "stream must be re-established"),
	}
	require.Len(t, lifecycleCloses, len(statuses))
	for _, entry := range lifecycleCloses {
		t.Run(entry.err.Error(), func(t *testing.T) {
			want, ok := statuses[entry.err]
			require.True(t, ok, "a new lifecycle sentinel needs its expected status here")
			got, ok := status.FromError(lifecycleStatus(entry.err))
			require.True(t, ok)
			require.Equal(t, want.Code(), got.Code())
			require.Equal(t, want.Message(), got.Message())

			require.Equal(t, entry.label, streamCloseCause(entry.err))
			require.Contains(t, streamCloseCauses, entry.label)
			// Shutdown alone shares "other"; any other sentinel needs its own label.
			require.Equal(t, entry.err == ErrServerShutdown, entry.label == StreamCloseOther)
		})
	}
	for _, cause := range []error{nil, context.Canceled, errors.New("stream lifetime expired")} {
		require.Nil(t, lifecycleStatus(cause), "only the sentinels themselves are lifecycle-owned")
		require.Equal(t, StreamCloseOther, streamCloseCause(cause))
	}
	require.Equal(t, []string{
		StreamCloseOther, StreamCloseRevoked, StreamCloseRevalidateFailed,
		StreamCloseLifetimeExpired, StreamCloseResubscribe,
	}, streamCloseCauses)
}

// Bounded label values are exported at 0 before their first event.
func TestBoundedLabelsArePreinitialized(t *testing.T) {
	metrics, err := NewMetrics(prometheus.NewRegistry())
	require.NoError(t, err)

	require.Equal(t, len(streamCloseCauses), testutil.CollectAndCount(metrics.streamCloses))
	for _, cause := range streamCloseCauses {
		require.Zero(t, testutil.ToFloat64(metrics.streamCloses.WithLabelValues(cause)), cause)
	}
	require.Equal(t, 2, testutil.CollectAndCount(metrics.tokenReviewDuration))
	for _, result := range []string{TokenReviewSuccess, TokenReviewError} {
		require.Zero(t, histogramSamples(t, metrics.tokenReviewDuration, result), result)
	}
}
