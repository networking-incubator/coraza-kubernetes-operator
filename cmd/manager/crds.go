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

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	wafv1alpha1 "github.com/networking-incubator/coraza-kubernetes-operator/api/v1alpha1"
)

const (
	defaultCRDCheckInterval = 10 * time.Second
	minCRDCheckInterval     = time.Second
	crdDiscoveryCallTimeout = 10 * time.Second
	crdWaitLogInterval      = 30 * time.Second
	crdProbeShutdownTimeout = 5 * time.Second
	// crdProbeIOTimeout bounds every read, write and idle wait on the temporary
	// probe server so a stalled client cannot hold a connection during startup.
	crdProbeIOTimeout = 5 * time.Second
)

type groupVersionDiscovery interface {
	ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

type requiredGroupResources struct {
	groupVersion string
	resources    []string
}

var requiredCRDs = []requiredGroupResources{
	{
		groupVersion: wafv1alpha1.GroupVersion.String(),
		resources:    []string{"engines", "ruledata", "rulesets", "rulesources"},
	},
	{
		groupVersion: gatewayv1.GroupVersion.String(),
		resources:    []string{"gatewayclasses", "gateways"},
	},
	{
		groupVersion: "networking.istio.io/v1alpha3",
		resources:    []string{"envoyfilters"},
	},
	{
		groupVersion: "telemetry.istio.io/v1",
		resources:    []string{"telemetries"},
	},
}

// waitForRequiredCRDs blocks until API discovery serves every CRD watched by
// the operator, or ctx is cancelled. When all CRDs are already served on the
// initial check it returns immediately without binding a probe server. While
// waiting, it serves /healthz=200 and /readyz=500 on probeAddr (unless disabled
// with "" or "0") and shuts that server down before returning so ctrl.NewManager
// can bind the same probe address cleanly before registering controllers.
func waitForRequiredCRDs(
	ctx context.Context,
	disc groupVersionDiscovery,
	probeAddr string,
	interval time.Duration,
	logger logr.Logger,
) error {
	if interval <= 0 {
		interval = defaultCRDCheckInterval
	}

	missing, discoveryFailed, discoveryErr := checkRequiredCRDs(ctx, disc)
	if ctx.Err() != nil {
		return nil
	}
	if len(missing) == 0 && len(discoveryFailed) == 0 {
		return nil
	}

	state := &crdWaitStatus{
		missing:         missing,
		discoveryFailed: discoveryFailed,
	}

	stopProbes, probeErrCh, err := startCRDWaitProbeServer(probeAddr, state)
	if err != nil {
		return err
	}
	defer stopProbes()

	var (
		timer               = time.NewTimer(interval)
		lastLoggedMissing   []string
		lastLoggedDiscovery []string
		lastLoggedAt        time.Time
	)
	defer timer.Stop()

	logCRDWaitState(logger, missing, discoveryFailed, discoveryErr, interval, true)
	lastLoggedMissing = slices.Clone(missing)
	lastLoggedDiscovery = slices.Clone(discoveryFailed)
	lastLoggedAt = time.Now()

	for {
		select {
		case <-ctx.Done():
			return nil
		case srvErr := <-probeErrCh:
			return fmt.Errorf("serve CRD wait health probes: %w", srvErr)
		case <-timer.C:
		}

		missing, discoveryFailed, discoveryErr = checkRequiredCRDs(ctx, disc)
		if ctx.Err() != nil {
			return nil
		}
		if len(missing) == 0 && len(discoveryFailed) == 0 {
			logger.Info("All required CRDs are available")
			return nil
		}

		state.update(missing, discoveryFailed)

		changed := !slices.Equal(missing, lastLoggedMissing) || !slices.Equal(discoveryFailed, lastLoggedDiscovery)
		now := time.Now()
		forceInfo := changed || now.Sub(lastLoggedAt) >= crdWaitLogInterval
		logCRDWaitState(logger, missing, discoveryFailed, discoveryErr, interval, forceInfo)
		if forceInfo {
			lastLoggedMissing = slices.Clone(missing)
			lastLoggedDiscovery = slices.Clone(discoveryFailed)
			lastLoggedAt = now
		}

		timer.Reset(interval)
	}
}

func logCRDWaitState(
	logger logr.Logger,
	missing, discoveryFailed []string,
	discoveryErr error,
	interval time.Duration,
	info bool,
) {
	kvs := []any{"missing", missing, "retryIn", interval.String()}
	if len(discoveryFailed) > 0 {
		kvs = append(kvs, "discoveryFailed", discoveryFailed)
		if discoveryErr != nil {
			kvs = append(kvs, "discoveryError", discoveryErr.Error())
		}
	}
	if info {
		logger.Info("Waiting for required CRDs", kvs...)
		return
	}
	logger.V(1).Info("Waiting for required CRDs", kvs...)
}

func checkRequiredCRDs(ctx context.Context, disc groupVersionDiscovery) (missing, discoveryFailed []string, firstDiscoveryErr error) {
	// Bound the whole four-group discovery pass with a single timeout so a slow
	// API server cannot stretch one check into 4 x crdDiscoveryCallTimeout.
	callCtx, cancel := context.WithTimeout(ctx, crdDiscoveryCallTimeout)
	defer cancel()

	for _, group := range requiredCRDs {
		if ctx.Err() != nil {
			return nil, nil, nil
		}
		list, err := disc.ServerResourcesForGroupVersionWithContext(callCtx, group.groupVersion)

		if err != nil && !apierrors.IsNotFound(err) {
			discoveryFailed = append(discoveryFailed, group.groupVersion)
			if firstDiscoveryErr == nil {
				firstDiscoveryErr = err
			}
			continue
		}

		served := make(map[string]struct{})
		if err == nil && list != nil {
			for i := range list.APIResources {
				name := list.APIResources[i].Name
				if !strings.Contains(name, "/") {
					served[name] = struct{}{}
				}
			}
		}

		for _, res := range group.resources {
			if _, ok := served[res]; !ok {
				missing = append(missing, fmt.Sprintf("%s.%s", res, group.groupVersion))
			}
		}
	}
	sort.Strings(missing)
	sort.Strings(discoveryFailed)
	return missing, discoveryFailed, firstDiscoveryErr
}

type crdWaitStatus struct {
	mu              sync.RWMutex
	missing         []string
	discoveryFailed []string
}

func (s *crdWaitStatus) update(missing, discoveryFailed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missing = slices.Clone(missing)
	s.discoveryFailed = slices.Clone(discoveryFailed)
}

func (s *crdWaitStatus) message() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var parts []string
	if len(s.missing) > 0 {
		parts = append(parts, "waiting for required CRDs: "+strings.Join(s.missing, ", "))
	}
	if len(s.discoveryFailed) > 0 {
		parts = append(parts, "API discovery failed for: "+strings.Join(s.discoveryFailed, ", "))
	}
	return strings.Join(parts, "; ")
}

func startCRDWaitProbeServer(probeAddr string, state *crdWaitStatus) (func(), <-chan error, error) {
	errCh := make(chan error, 1)
	if probeAddr == "" || probeAddr == "0" {
		return func() {}, errCh, nil
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", probeAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on probe address %q while waiting for CRDs: %w", probeAddr, err)
	}

	mux := http.NewServeMux()
	healthHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	readyHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, state.message(), http.StatusInternalServerError)
	})
	mux.Handle("/healthz", healthHandler)
	mux.Handle("/healthz/", healthHandler)
	mux.Handle("/readyz", readyHandler)
	mux.Handle("/readyz/", readyHandler)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: crdProbeIOTimeout,
		ReadTimeout:       crdProbeIOTimeout,
		WriteTimeout:      crdProbeIOTimeout,
		IdleTimeout:       crdProbeIOTimeout,
	}
	// Disable keep-alives so Shutdown releases probeAddr immediately before
	// ctrl.NewManager binds the permanent probe listener on the same address.
	srv.SetKeepAlivesEnabled(false)

	done := make(chan struct{})
	go func() {
		defer close(done)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), crdProbeShutdownTimeout)
			defer cancel()
			if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
				// A stalled client keeps Shutdown waiting; Close drops its
				// connection instead of leaking the goroutine and descriptor.
				_ = srv.Close()
			}
			<-done
		})
	}
	return stop, errCh, nil
}
