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
	"crypto/tls"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

// inMemoryConfig serves cert and caPEM from memory while still pointing the
// file paths at dir, so a test can prove the files are ignored.
func inMemoryConfig(dir string, cert *tls.Certificate, caPEM []byte) ListenerConfig {
	config := certDirConfig(dir)
	config.Certificate = cert
	config.CAPEM = caPEM
	return config
}

// The self-signed mode has to work with nothing on disk at all: the OLM
// bundle mounts no certificate volume, so a listener that still needed the
// files would never become ready.
func TestListenerServesAnInMemoryCertificate(t *testing.T) {
	ca, caKey, caPEM := newTestCA(t)
	leaf, certPEM, keyPEM := issueTestLeaf(t, ca, caKey, 1)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	// An empty directory: no tls.crt, no tls.key, no ca.crt.
	empty := t.TempDir()
	fixture := newListenerFixtureWithConfig(t, inMemoryConfig(empty, &pair, caPEM), DefaultLimits())

	require.NoError(t, fixture.listener.Ready())
	// The Engine reconciler reads this source to fill the EnvoyFilter trust
	// bundle; without it Gateways get no CA at all.
	require.Equal(t, caPEM, fixture.listener.CASource().PEM())

	connection, err := tls.Dial("tcp", fixture.listener.Addr().String(), &tls.Config{
		RootCAs:    fixture.pool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS13,
	})
	require.NoError(t, err)
	defer func() { _ = connection.Close() }()
	require.True(t, connection.ConnectionState().PeerCertificates[0].Equal(leaf))
}

// In-memory material wins over anything on disk. Reading the files instead
// would serve a chain the published CA cannot verify, and the mismatch would
// only show up at the first Gateway handshake.
func TestListenerInMemoryCertificateIgnoresTheFiles(t *testing.T) {
	diskCA, diskCAKey, diskCAPEM := newTestCA(t)
	diskLeaf, diskCertPEM, diskKeyPEM := issueTestLeaf(t, diskCA, diskCAKey, 1)
	dir := t.TempDir()
	writeCertFile(t, dir, "ca.crt", diskCAPEM)
	writeServingCert(t, dir, diskCertPEM, diskKeyPEM)

	memCA, memCAKey, memCAPEM := newTestCA(t)
	memLeaf, memCertPEM, memKeyPEM := issueTestLeaf(t, memCA, memCAKey, 2)
	pair, err := tls.X509KeyPair(memCertPEM, memKeyPEM)
	require.NoError(t, err)

	fixture := newListenerFixtureWithConfig(t, inMemoryConfig(dir, &pair, memCAPEM), DefaultLimits())

	require.Equal(t, memCAPEM, fixture.listener.CASource().PEM())
	require.NotEqual(t, diskCAPEM, fixture.listener.CASource().PEM())

	connection, err := tls.Dial("tcp", fixture.listener.Addr().String(), &tls.Config{
		RootCAs:    fixture.pool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS13,
	})
	require.NoError(t, err)
	defer func() { _ = connection.Close() }()
	served := connection.ConnectionState().PeerCertificates[0]
	require.True(t, served.Equal(memLeaf))
	require.False(t, served.Equal(diskLeaf), "the listener served the certificate from disk")
}

// Half a configuration must not silently switch modes: with only one of the
// two set the listener keeps reading its files, so a caller that forgot the
// CA gets the old behaviour rather than a listener with no trust bundle.
func TestListenerNeedsBothHalvesToServeFromMemory(t *testing.T) {
	ca, caKey, caPEM := newTestCA(t)
	_, certPEM, keyPEM := issueTestLeaf(t, ca, caKey, 1)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	dir := t.TempDir()
	writeCertFile(t, dir, "ca.crt", caPEM)
	writeServingCert(t, dir, certPEM, keyPEM)

	certOnly := certDirConfig(dir)
	certOnly.Certificate = &pair
	fixture := newListenerFixtureWithConfig(t, certOnly, DefaultLimits())
	require.NoError(t, fixture.listener.Ready())
	// Read from the file, which is what proves the file path still runs.
	require.Equal(t, caPEM, fixture.listener.CASource().PEM())
	require.Equal(t, filepath.Join(dir, "ca.crt"), fixture.listener.CASource().path)
}

// A static source never reads a file, so an unusable bundle stays unusable
// instead of being retried forever against a path that was never set.
func TestStaticCASourceRejectsAnUnusableBundle(t *testing.T) {
	source := NewStaticCASource([]byte("not a certificate"), logr.Discard())
	require.Nil(t, source.PEM())
	require.Error(t, source.Ready())

	_, _, caPEM := newTestCA(t)
	good := NewStaticCASource(caPEM, logr.Discard())
	require.Equal(t, caPEM, good.PEM())
	require.NoError(t, good.Ready())
}
