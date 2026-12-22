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

package certs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNamespace  = "coraza-system"
	testSecretName = "coraza-xds-cert"
)

type fixture struct {
	provisioner *Provisioner
	client      *k8sfake.Clientset
	dir         string
	clock       *time.Time
}

func newFixture(t *testing.T, objects ...runtime.Object) *fixture {
	t.Helper()
	dir := t.TempDir()
	client := k8sfake.NewSimpleClientset(objects...)
	clock := testNow()

	provisioner, err := NewProvisioner(ProvisionerConfig{
		Client:     client,
		Namespace:  testNamespace,
		SecretName: testSecretName,
		DNSNames:   testNames,
		IPs:        testIPs,
		CertPath:   filepath.Join(dir, "tls.crt"),
		KeyPath:    filepath.Join(dir, "tls.key"),
		CAPath:     filepath.Join(dir, "ca.crt"),
		now:        func() time.Time { return clock },
	})
	require.NoError(t, err)
	return &fixture{provisioner: provisioner, client: client, dir: dir, clock: &clock}
}

func (f *fixture) secret(t *testing.T) *corev1.Secret {
	t.Helper()
	secret, err := f.client.CoreV1().Secrets(testNamespace).Get(context.Background(), testSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	return secret
}

// writes counts the updates recorded since the last reset. The fake client
// does not track resourceVersions, so the recorded actions are the only way
// to tell a no-op pass from a rewrite.
func (f *fixture) writes() int {
	count := 0
	for _, action := range f.client.Actions() {
		if action.Matches("update", "secrets") {
			count++
		}
	}
	return count
}

func (f *fixture) onDisk(t *testing.T) Material {
	t.Helper()
	read := func(name string) []byte {
		content, err := os.ReadFile(filepath.Join(f.dir, name))
		require.NoError(t, err)
		return content
	}
	return Material{CACert: read("ca.crt"), TLSCert: read("tls.crt"), TLSKey: read("tls.key")}
}

func TestNewProvisionerRejectsAnIncompleteConfig(t *testing.T) {
	complete := ProvisionerConfig{
		Client:     k8sfake.NewSimpleClientset(),
		Namespace:  testNamespace,
		SecretName: testSecretName,
		DNSNames:   testNames,
		CertPath:   "/tls/tls.crt",
		KeyPath:    "/tls/tls.key",
		CAPath:     "/tls/ca.crt",
	}
	tests := []struct {
		name    string
		mutate  func(*ProvisionerConfig)
		wantErr string
	}{
		{"no client", func(c *ProvisionerConfig) { c.Client = nil }, "Kubernetes client is required"},
		{"no namespace", func(c *ProvisionerConfig) { c.Namespace = "" }, "namespace is required"},
		{"no secret name", func(c *ProvisionerConfig) { c.SecretName = "" }, "Secret name is required"},
		{"no names", func(c *ProvisionerConfig) { c.DNSNames = nil; c.IPs = nil }, "subject alternative name is required"},
		{"no cert path", func(c *ProvisionerConfig) { c.CertPath = "" }, "paths are required"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := complete
			test.mutate(&config)
			_, err := NewProvisioner(config)
			require.ErrorContains(t, err, test.wantErr)
		})
	}

	provisioner, err := NewProvisioner(complete)
	require.NoError(t, err)
	require.False(t, provisioner.NeedLeaderElection())
}

func TestEnsureCreatesTheSecretAndTheFiles(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	secret := f.secret(t)
	require.Equal(t, corev1.SecretTypeTLS, secret.Type)
	require.Equal(t, organization, secret.Labels[managedByLabel])
	stored := materialFrom(secret)
	require.NoError(t, stored.Check(testNames, testIPs, *f.clock))

	// The CA private key has to be kept, or the serving certificate could
	// never be renewed without replacing the bundle every Gateway holds.
	require.NotEmpty(t, secret.Data[SecretCAKeyKey])

	onDisk := f.onDisk(t)
	require.Equal(t, stored.CACert, onDisk.CACert)
	require.Equal(t, stored.TLSCert, onDisk.TLSCert)
	require.Equal(t, stored.TLSKey, onDisk.TLSKey)

	info, err := os.Stat(filepath.Join(f.dir, "tls.key"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the private key must not be world readable")
}

func TestEnsureIsIdempotent(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	first := f.secret(t)
	firstStat, err := os.Stat(filepath.Join(f.dir, "tls.crt"))
	require.NoError(t, err)

	// Far enough on to be a realistic second pass, but outside the renewal
	// window.
	*f.clock = f.clock.Add(24 * time.Hour)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	second := f.secret(t)
	require.Equal(t, first.Data, second.Data)
	require.Zero(t, f.writes(), "an unchanged certificate must not be written back")

	// Rewriting identical bytes would wake the listener's certificate watcher
	// for nothing.
	secondStat, err := os.Stat(filepath.Join(f.dir, "tls.crt"))
	require.NoError(t, err)
	require.Equal(t, firstStat.ModTime(), secondStat.ModTime())
}

func TestEnsureRenewsInsideTheRenewalWindow(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	*f.clock = f.clock.Add(leafValidity - RenewBefore + time.Hour)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	after := f.secret(t)
	require.NotEqual(t, before.Data[SecretTLSCertKey], after.Data[SecretTLSCertKey])
	// Renewal reuses the CA, so Gateways holding the old bundle keep working.
	require.Equal(t, before.Data[SecretCACertKey], after.Data[SecretCACertKey])
	require.Equal(t, after.Data[SecretTLSCertKey], f.onDisk(t).TLSCert)
}

func TestEnsureReplacesMaterialThatDoesNotCoverTheNames(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	f.provisioner.config.DNSNames = append([]string{"added.example.com"}, testNames...)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	after := materialFrom(f.secret(t))
	require.NoError(t, after.Check(f.provisioner.config.DNSNames, testIPs, *f.clock))
	require.Equal(t, before.Data[SecretCACertKey], after.CACert)
}

func TestEnsureRegeneratesWhenTheStoredMaterialIsGarbage(t *testing.T) {
	f := newFixture(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			SecretCACertKey:  []byte("junk"),
			SecretCAKeyKey:   []byte("junk"),
			SecretTLSCertKey: []byte("junk"),
			SecretTLSKeyKey:  []byte("junk"),
		},
	})
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.NoError(t, materialFrom(f.secret(t)).Check(testNames, testIPs, *f.clock))
}

// Renewal must be a compare-and-swap. Without the resourceVersion the write
// is a blind overwrite, and two replicas renewing at once could each install
// a CA the other's Gateways do not trust.
func TestEnsureRenewsWithACompareAndSwap(t *testing.T) {
	stale, err := Generate(testNames, testIPs, testNow().Add(-leafValidity))
	require.NoError(t, err)
	f := newFixture(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace, ResourceVersion: "7"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			SecretCACertKey:  stale.CACert,
			SecretCAKeyKey:   stale.CAKey,
			SecretTLSCertKey: stale.TLSCert,
			SecretTLSKeyKey:  stale.TLSKey,
		},
	})

	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.Equal(t, 1, f.writes())

	var written *corev1.Secret
	for _, action := range f.client.Actions() {
		if update, ok := action.(k8stesting.UpdateAction); ok && action.Matches("update", "secrets") {
			written = update.GetObject().(*corev1.Secret)
		}
	}
	require.NotNil(t, written)
	require.Equal(t, "7", written.ResourceVersion)
}

// A CA too close to its own expiry cannot sign a full-length leaf, so the
// whole pair is replaced rather than renewed.
func TestEnsureReplacesTheCANearItsExpiry(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	*f.clock = f.clock.Add(caValidity - time.Hour)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	after := f.secret(t)
	require.NotEqual(t, before.Data[SecretCACertKey], after.Data[SecretCACertKey])
	require.NoError(t, materialFrom(after).Check(testNames, testIPs, *f.clock))
}

// Two replicas start together. The one that loses the create must serve the
// winner's certificate: a second CA would not verify against the bundle the
// Engine reconciler publishes.
func TestEnsureAdoptsAPeersSecretOnACreateRace(t *testing.T) {
	f := newFixture(t)
	peer, err := Generate(testNames, testIPs, *f.clock)
	require.NoError(t, err)

	f.client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		// Seed the peer's Secret and report the create as lost, exactly as the
		// API server would.
		f.client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace, ResourceVersion: "99"},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					SecretCACertKey:  peer.CACert,
					SecretCAKeyKey:   peer.CAKey,
					SecretTLSCertKey: peer.TLSCert,
					SecretTLSKeyKey:  peer.TLSKey,
				},
			}, nil
		})
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, testSecretName)
	})

	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.Equal(t, peer.TLSCert, f.onDisk(t).TLSCert)
	require.Equal(t, peer.CACert, f.onDisk(t).CACert)
}

// The same rule applies to renewal: a replica that loses the update takes the
// winner's material instead of retrying its own.
func TestEnsureAdoptsAPeersSecretOnAnUpdateConflict(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	*f.clock = f.clock.Add(leafValidity - RenewBefore + time.Hour)
	peer, err := materialFrom(f.secret(t)).Renew(testNames, testIPs, *f.clock)
	require.NoError(t, err)

	f.client.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		f.client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace, ResourceVersion: "99"},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					SecretCACertKey:  peer.CACert,
					SecretCAKeyKey:   peer.CAKey,
					SecretTLSCertKey: peer.TLSCert,
					SecretTLSKeyKey:  peer.TLSKey,
				},
			}, nil
		})
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, testSecretName, nil)
	})

	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.Equal(t, peer.TLSCert, f.onDisk(t).TLSCert)
}

// A peer can win the update with material that does not cover this replica's
// names, for example mid-rollout when the SAN list is growing. Installing it
// unchecked would leave this replica serving a certificate nothing it is
// reachable by can verify, until the next tick 12 hours later.
func TestEnsureRevalidatesAConflictWinner(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	grown := append([]string{"added.example.com"}, testNames...)
	f.provisioner.config.DNSNames = grown

	// The peer renews without the new name, then stops interfering.
	peerWon := false
	peer, err := materialFrom(f.secret(t)).Renew(testNames, testIPs, *f.clock)
	require.NoError(t, err)
	f.client.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if peerWon {
			return false, nil, nil
		}
		peerWon = true
		require.NoError(t, f.client.Tracker().Update(
			schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					SecretCACertKey:  peer.CACert,
					SecretCAKeyKey:   peer.CAKey,
					SecretTLSCertKey: peer.TLSCert,
					SecretTLSKeyKey:  peer.TLSKey,
				},
			}, testNamespace))
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, testSecretName, nil)
	})

	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.True(t, peerWon)
	// The retry must have noticed the winner lacked the new name and renewed
	// again, rather than installing it.
	final := f.secret(t)
	require.NoError(t, materialFrom(final).Check(grown, testIPs, *f.clock))
	require.NotEqual(t, peer.TLSCert, final.Data[SecretTLSCertKey], "the winner's narrower certificate must not stand")
	require.Equal(t, final.Data[SecretTLSCertKey], f.onDisk(t).TLSCert)
}

func TestEnsureGivesUpWhenTheSecretKeepsChanging(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))

	f.provisioner.config.DNSNames = append([]string{"added.example.com"}, testNames...)
	f.client.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, testSecretName, nil)
	})

	require.ErrorContains(t, f.provisioner.Ensure(context.Background()), "changed under us")
}

// Minting a CA on a running operator would serve a chain that the CA already
// handed to Gateways cannot verify, and nothing retracts it: the listener
// caches the bundle it read at startup and the EnvoyFilters carry a copy.
// Only a restart may mint one.
func TestStartNeverMintsANewCA(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	// Past the point where the stored CA could sign a full-length leaf.
	*f.clock = f.clock.Add(caValidity - time.Hour)
	err := f.provisioner.ensure(context.Background(), false)

	require.ErrorContains(t, err, "restart the operator replicas")
	require.Equal(t, before.Data[SecretCACertKey], f.secret(t).Data[SecretCACertKey], "the CA must be untouched")
	// Startup is allowed to do what the running operator refused.
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.NotEqual(t, before.Data[SecretCACertKey], f.secret(t).Data[SecretCACertKey])
}

func TestRunningOperatorWillNotRecreateADeletedSecret(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.NoError(t, f.client.CoreV1().Secrets(testNamespace).Delete(
		context.Background(), testSecretName, metav1.DeleteOptions{}))

	err := f.provisioner.ensure(context.Background(), false)
	require.ErrorContains(t, err, "no longer exists")
	require.ErrorContains(t, err, "Restart the operator replicas")

	// A restart recreates it.
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.NoError(t, materialFrom(f.secret(t)).Check(testNames, testIPs, *f.clock))
}

// A peer that restarts near CA expiry replaces the shared material. Adopting
// it here would serve a leaf the bundle already in this replica's
// EnvoyFilters cannot verify, and CASource holds that bundle for the life of
// the process.
func TestRunningOperatorRefusesAPeersReplacementCA(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	ours := f.onDisk(t)

	peer, err := Generate(testNames, testIPs, *f.clock)
	require.NoError(t, err)
	require.NoError(t, f.client.Tracker().Update(
		schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace},
			Type:       corev1.SecretTypeTLS,
			Data: map[string][]byte{
				SecretCACertKey:  peer.CACert,
				SecretCAKeyKey:   peer.CAKey,
				SecretTLSCertKey: peer.TLSCert,
				SecretTLSKeyKey:  peer.TLSKey,
			},
		}, testNamespace))

	// The peer's material is perfectly valid on its own, so only the CA
	// comparison can catch this.
	require.NoError(t, peer.Check(testNames, testIPs, *f.clock))

	err = f.provisioner.ensure(context.Background(), false)
	require.ErrorContains(t, err, "another replica replaced the xDS CA")
	require.ErrorContains(t, err, "Restart the operator replicas")
	require.Equal(t, ours.TLSCert, f.onDisk(t).TLSCert, "the old leaf must keep being served")

	// A restart adopts it: the listener reloads the CA at the same time.
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.Equal(t, peer.TLSCert, f.onDisk(t).TLSCert)
}

// In the last year of the CA's life the leaf must still renew under it.
// Refusing would strand the replica with an expiring leaf, and the next
// routine restart would silently replace the CA Gateways already trust.
func TestStartRenewsInTheLastYearOfTheCA(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	*f.clock = f.clock.Add(caValidity - 180*24*time.Hour)
	require.NoError(t, f.provisioner.ensure(context.Background(), false))

	after := f.secret(t)
	require.Equal(t, before.Data[SecretCACertKey], after.Data[SecretCACertKey], "the CA must be kept")
	require.NotEqual(t, before.Data[SecretTLSCertKey], after.Data[SecretTLSCertKey])
	require.NoError(t, materialFrom(after).Check(testNames, testIPs, *f.clock))

	// The leaf is clamped to the CA, never outliving it.
	caCert, _, err := materialFrom(after).parseCA()
	require.NoError(t, err)
	require.True(t, leafOf(t, materialFrom(after)).NotAfter.Equal(caCert.NotAfter))
}

// A leaf renewal is still allowed while running: it keeps the CA, so nothing
// Gateways hold changes.
func TestStartRenewsTheLeafUnderTheStoredCA(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	*f.clock = f.clock.Add(leafValidity - RenewBefore + time.Hour)
	require.NoError(t, f.provisioner.ensure(context.Background(), false))

	after := f.secret(t)
	require.Equal(t, before.Data[SecretCACertKey], after.Data[SecretCACertKey])
	require.NotEqual(t, before.Data[SecretTLSCertKey], after.Data[SecretTLSCertKey])
}

// An address written as a fully qualified name must land as an IP SAN. As a
// DNS SAN it could never verify, and the provisioner would renew on every
// pass forever.
func TestEnsureSettlesForAFullyQualifiedAddress(t *testing.T) {
	f := newFixture(t)
	f.provisioner.config.DNSNames, f.provisioner.config.IPs =
		ServingNames("coraza", testNamespace, "10.0.0.7.", nil)

	require.NoError(t, f.provisioner.Ensure(context.Background()))
	writesAfterCreate := f.writes()
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	require.Equal(t, writesAfterCreate, f.writes(), "the certificate must satisfy its own name list")
}

func TestEnsureReportsAReadFailure(t *testing.T) {
	f := newFixture(t)
	f.client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, testSecretName, nil)
	})
	require.ErrorContains(t, f.provisioner.Ensure(context.Background()), "read Secret")
}

// Start renews on its own schedule, so an operator that stays up past the
// renewal window keeps serving a valid certificate.
func TestStartRenewsOnItsInterval(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.provisioner.Ensure(context.Background()))
	before := f.secret(t)

	f.provisioner.config.interval = time.Millisecond
	*f.clock = f.clock.Add(leafValidity - RenewBefore + time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.provisioner.Start(ctx) }()

	require.Eventually(t, func() bool {
		secret, err := f.client.CoreV1().Secrets(testNamespace).Get(ctx, testSecretName, metav1.GetOptions{})
		return err == nil && string(secret.Data[SecretTLSCertKey]) != string(before.Data[SecretTLSCertKey])
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}
