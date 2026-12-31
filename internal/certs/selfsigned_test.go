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
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var (
	testNames = []string{"coraza.coraza-system.svc", "localhost"}
	testIPs   = []net.IP{net.IPv4(127, 0, 0, 1)}
)

func testNow() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

// caPool is the trust bundle a peer would build from the published CA.
func caPool(t *testing.T, material Material) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(material.CAPEM), "CAPEM holds no certificate")
	return pool
}

func TestGenerateProducesAUsableChain(t *testing.T) {
	now := testNow()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	leaf := material.Certificate.Leaf
	require.NotNil(t, leaf, "Leaf is parsed once so handshakes do not re-parse the DER")

	// The chain a peer verifies: the leaf has to chain to the published CA
	// for server authentication. This is the whole contract with Envoy.
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:       caPool(t, material),
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.NoError(t, err)

	require.Equal(t, testNames, leaf.DNSNames)
	require.Len(t, leaf.IPAddresses, 1)
	require.True(t, leaf.IPAddresses[0].Equal(testIPs[0]))
	require.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, leaf.ExtKeyUsage)
	require.False(t, leaf.IsCA)
	// Backdated so a peer with a slightly slow clock still accepts it.
	require.Equal(t, now.Add(-backdate), leaf.NotBefore)
}

// The key pair has to be the one a TLS server can actually serve: a private
// key that does not match the certificate fails only at handshake time.
func TestGenerateReturnsAServableKeyPair(t *testing.T) {
	material, err := Generate(testNames, testIPs, testNow())
	require.NoError(t, err)

	require.Len(t, material.Certificate.Certificate, 1)
	key, ok := material.Certificate.PrivateKey.(*ecdsa.PrivateKey)
	require.True(t, ok, "PrivateKey is %T, want an ECDSA key", material.Certificate.PrivateKey)

	public, ok := material.Certificate.Leaf.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	require.True(t, public.Equal(key.Public()), "private key does not match the certificate")

	// What crypto/tls itself would do when the pair is handed to a server.
	config := &tls.Config{Certificates: []tls.Certificate{material.Certificate}, MinVersion: tls.VersionTLS13}
	_, err = config.Certificates[0].Leaf.Verify(x509.VerifyOptions{
		Roots:       caPool(t, material),
		CurrentTime: testNow(),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.NoError(t, err)
}

// Nothing renews this certificate, so it has to outlive any pod that serves
// it. A short leaf would strand a long-running operator with an expired
// certificate and no way to replace it.
func TestGenerateCertificateOutlivesThePod(t *testing.T) {
	now := testNow()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	require.False(t, material.Certificate.Leaf.NotAfter.Before(now.Add(validity)),
		"serving certificate expires at %s, before %s", material.Certificate.Leaf.NotAfter, now.Add(validity))
}

// The leaf must never outlive the CA that signed it: a peer verifying the
// chain checks both, so an over-long leaf would simply stop working.
func TestGenerateLeafDoesNotOutliveTheCA(t *testing.T) {
	now := testNow()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	caCert := parseCAForTest(t, material)
	require.True(t, caCert.IsCA)
	require.True(t, caCert.MaxPathLenZero, "the CA must not be able to sign another CA")
	require.False(t, material.Certificate.Leaf.NotAfter.After(caCert.NotAfter),
		"leaf expires at %s, after the CA at %s", material.Certificate.Leaf.NotAfter, caCert.NotAfter)
}

// Every call mints fresh material. Two replicas therefore serve chains that
// verify only against their own CA, which is why this mode is single-replica.
func TestGenerateIsUniquePerCall(t *testing.T) {
	first, err := Generate(testNames, testIPs, testNow())
	require.NoError(t, err)
	second, err := Generate(testNames, testIPs, testNow())
	require.NoError(t, err)

	require.NotEqual(t, first.CAPEM, second.CAPEM)
	require.NotEqual(t, first.Certificate.Leaf.SerialNumber, second.Certificate.Leaf.SerialNumber)

	_, err = second.Certificate.Leaf.Verify(x509.VerifyOptions{
		Roots:       caPool(t, first),
		CurrentTime: testNow(),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.Error(t, err, "a leaf must not verify against another call's CA")
}

// The zero Material is how "the flag is off" reaches the listener, and the
// listener keys on a nil certificate to read its files instead.
func TestTLSCertificateIsNilWhenUnset(t *testing.T) {
	require.Nil(t, Material{}.TLSCertificate())

	material, err := Generate(testNames, testIPs, testNow())
	require.NoError(t, err)
	require.NotNil(t, material.TLSCertificate())
	require.Equal(t, material.Certificate.Certificate, material.TLSCertificate().Certificate)
}

func TestGenerateWithoutNames(t *testing.T) {
	material, err := Generate(nil, nil, testNow())
	require.NoError(t, err)
	require.Empty(t, material.Certificate.Leaf.DNSNames)
	require.Empty(t, material.Certificate.Leaf.IPAddresses)
}

func parseCAForTest(t *testing.T, material Material) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(material.CAPEM)
	require.NotNil(t, block)
	require.Equal(t, "CERTIFICATE", block.Type)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}
