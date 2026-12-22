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
	"crypto/tls"
	"crypto/x509"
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

func leafOf(t *testing.T, material Material) *x509.Certificate {
	t.Helper()
	pair, err := tls.X509KeyPair(material.TLSCert, material.TLSKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	return leaf
}

func TestGenerateProducesAUsableChain(t *testing.T) {
	now := testNow()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	require.NoError(t, material.Check(testNames, testIPs, now.Add(RenewBefore)))

	leaf := leafOf(t, material)
	require.Equal(t, testNames, leaf.DNSNames)
	require.Len(t, leaf.IPAddresses, 1)
	require.True(t, leaf.IPAddresses[0].Equal(testIPs[0]))
	require.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, leaf.ExtKeyUsage)
	require.False(t, leaf.IsCA)
	// Backdated so a peer with a slightly slow clock still accepts it.
	require.True(t, leaf.NotBefore.Before(now), "leaf NotBefore %s is not backdated", leaf.NotBefore)

	caCert, _, err := material.parseCA()
	require.NoError(t, err)
	require.True(t, caCert.IsCA)
	require.True(t, caCert.MaxPathLenZero, "the CA must not be allowed to sign another CA")
	require.True(t, caCert.NotAfter.Equal(now.Add(caValidity)), "CA NotAfter is %s", caCert.NotAfter)
}

func TestCheckRejectsUnusableMaterial(t *testing.T) {
	now := testNow()
	good, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)
	other, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	tests := []struct {
		name     string
		material Material
		names    []string
		ips      []net.IP
		deadline time.Time
		wantErr  string
	}{
		{
			name:     "empty",
			material: Material{},
			names:    testNames,
			deadline: now,
			wantErr:  "CA key pair is missing",
		},
		{
			name:     "no serving pair",
			material: Material{CACert: good.CACert, CAKey: good.CAKey},
			names:    testNames,
			deadline: now,
			wantErr:  "serving key pair is missing",
		},
		{
			name:     "key from another pair",
			material: Material{CACert: good.CACert, CAKey: good.CAKey, TLSCert: good.TLSCert, TLSKey: other.TLSKey},
			names:    testNames,
			deadline: now,
			wantErr:  "serving key pair is unusable",
		},
		{
			name:     "leaf signed by another CA",
			material: Material{CACert: other.CACert, CAKey: other.CAKey, TLSCert: good.TLSCert, TLSKey: good.TLSKey},
			names:    testNames,
			deadline: now,
			wantErr:  "not signed by the CA",
		},
		{
			name:     "name not covered",
			material: good,
			names:    append([]string{"renamed.coraza-system.svc"}, testNames...),
			deadline: now,
			wantErr:  `does not cover "renamed.coraza-system.svc"`,
		},
		{
			name:     "address not covered",
			material: good,
			names:    testNames,
			ips:      []net.IP{net.IPv4(10, 0, 0, 1)},
			deadline: now,
			wantErr:  "does not cover 10.0.0.1",
		},
		{
			name:     "inside the renewal window",
			material: good,
			names:    testNames,
			deadline: now.Add(leafValidity).Add(time.Hour),
			wantErr:  "serving certificate expires at",
		},
		{
			name:     "CA bundle is not a certificate",
			material: Material{CACert: []byte("not pem"), CAKey: good.CAKey, TLSCert: good.TLSCert, TLSKey: good.TLSKey},
			names:    testNames,
			deadline: now,
			wantErr:  "CA certificate is not PEM encoded",
		},
		{
			name:     "CA key belongs to another CA",
			material: Material{CACert: good.CACert, CAKey: other.CAKey, TLSCert: good.TLSCert, TLSKey: good.TLSKey},
			names:    testNames,
			deadline: now,
			wantErr:  "CA key does not match the CA certificate",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.material.Check(test.names, test.ips, test.deadline)
			require.Error(t, err)
			require.Contains(t, err.Error(), test.wantErr)
		})
	}
}

// VerifyHostname trims the root label before matching, so it cannot tell
// "waf.example.com." from "waf.example.com". Check has to demand the exact
// spelling, or a certificate predating the configuration change looks
// complete and is never renewed to carry it — while the asset cluster's
// anchored literal matcher keeps rejecting it.
func TestCheckDemandsTheExactRootDottedName(t *testing.T) {
	now := testNow()
	trimmedOnly, err := Generate([]string{"waf.example.com"}, nil, now)
	require.NoError(t, err)

	// Go itself accepts the dotted name against the trimmed SAN, which is
	// exactly why Check cannot lean on it.
	require.NoError(t, leafOf(t, trimmedOnly).VerifyHostname("waf.example.com."))

	require.ErrorContains(t,
		trimmedOnly.Check([]string{"waf.example.com."}, nil, now),
		`does not carry "waf.example.com." exactly`)

	// Carrying both spellings satisfies both.
	both, err := Generate([]string{"waf.example.com", "waf.example.com."}, nil, now)
	require.NoError(t, err)
	require.NoError(t, both.Check([]string{"waf.example.com", "waf.example.com."}, nil, now))
}

func TestRenewKeepsTheCAAndRefreshesTheLeaf(t *testing.T) {
	now := testNow()
	original, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	later := now.Add(leafValidity - RenewBefore)
	renewed, err := original.Renew(testNames, testIPs, later)
	require.NoError(t, err)

	// Gateways hold the CA, so renewal must not disturb it.
	require.Equal(t, original.CACert, renewed.CACert)
	require.Equal(t, original.CAKey, renewed.CAKey)
	require.NotEqual(t, original.TLSCert, renewed.TLSCert)
	require.NotEqual(t, original.TLSKey, renewed.TLSKey)

	require.NoError(t, renewed.Check(testNames, testIPs, later.Add(RenewBefore)))
	require.True(t, leafOf(t, renewed).NotAfter.Equal(later.Add(leafValidity)))
}

func TestRenewCoversNewNames(t *testing.T) {
	now := testNow()
	original, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	grown := append([]string{"extra.example.com"}, testNames...)
	require.Error(t, original.Check(grown, testIPs, now))

	renewed, err := original.Renew(grown, testIPs, now)
	require.NoError(t, err)
	require.NoError(t, renewed.Check(grown, testIPs, now.Add(RenewBefore)))
}

func TestRenewRefusesABrokenCA(t *testing.T) {
	good, err := Generate(testNames, testIPs, testNow())
	require.NoError(t, err)

	broken := Material{CACert: good.CACert, CAKey: []byte("not pem")}
	_, err = broken.Renew(testNames, testIPs, testNow())
	require.ErrorContains(t, err, "CA key is not PEM encoded")
}

// The leaf must never outlive the CA that signed it, which bounds renewals
// taken close to the end of the CA's life.
func TestLeafNeverOutlivesTheCA(t *testing.T) {
	now := testNow()
	original, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	nearEnd := now.Add(caValidity).Add(-time.Hour)
	renewed, err := original.Renew(testNames, testIPs, nearEnd)
	require.NoError(t, err)

	caCert, _, err := renewed.parseCA()
	require.NoError(t, err)
	require.True(t, leafOf(t, renewed).NotAfter.Equal(caCert.NotAfter))
}

func TestCheckCATracksTheSigningDeadline(t *testing.T) {
	now := testNow()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	require.NoError(t, material.CheckCA(now.Add(leafValidity)))
	require.ErrorContains(t, material.CheckCA(now.Add(caValidity).Add(time.Hour)), "CA certificate expires at")
}

// The generated chain has to satisfy a real TLS verifier, not just our own
// checks: this is what Envoy does with the published CA bundle.
func TestGeneratedChainVerifiesAsATLSServer(t *testing.T) {
	now := time.Now()
	material, err := Generate(testNames, testIPs, now)
	require.NoError(t, err)

	pair, err := tls.X509KeyPair(material.TLSCert, material.TLSKey)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(material.CACert))

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
	})
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			_ = conn.(*tls.Conn).Handshake()
			_ = conn.Close()
		}
	}()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	client, err := tls.Dial("tcp", net.JoinHostPort("localhost", port), &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    pool,
		ServerName: "coraza.coraza-system.svc",
	})
	require.NoError(t, err)
	require.NoError(t, client.Close())
}
