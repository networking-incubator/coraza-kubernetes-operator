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
	"crypto/x509"
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/networking-incubator/coraza-kubernetes-operator/internal/xds"
)

func selfSignedBaseConfig() config {
	return config{
		operatorName:     "coraza-operator",
		xdsPort:          18080,
		xdsCertDir:       "/etc/coraza-tls",
		xdsCertName:      "tls.crt",
		xdsKeyName:       "tls.key",
		xdsCAPath:        "/etc/coraza-tls/ca.crt",
		crdCheckInterval: 10 * time.Second,
		xdsLimits:        xds.DefaultLimits(),
	}
}

// The feature must stay opt-in: a cluster that already issues the certificate
// some other way must not have the operator mint a second one.
func TestSelfSignedCertDefaultsOff(t *testing.T) {
	cfg := config{}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addSelfSignedFlags(fs, &cfg)
	require.NoError(t, fs.Parse(nil))

	assert.False(t, cfg.xdsSelfSignedCert)
	assert.Equal(t, "false", fs.Lookup("xds-self-signed-cert").DefValue)
	assert.Empty(t, cfg.xdsSelfSignedDNSNames)

	material, err := buildSelfSignedCert(selfSignedBaseConfig(), "coraza-system")
	require.NoError(t, err)
	assert.Nil(t, material.TLSCertificate(), "no certificate may be minted while the flag is off")
	assert.Empty(t, material.CAPEM)
}

func TestSelfSignedCertFlagsParse(t *testing.T) {
	cfg := config{}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addSelfSignedFlags(fs, &cfg)
	require.NoError(t, fs.Parse([]string{
		"--xds-self-signed-cert=true",
		"--xds-self-signed-dns-names=a.example.com,b.example.com",
	}))

	assert.True(t, cfg.xdsSelfSignedCert)
	assert.Equal(t, "a.example.com,b.example.com", cfg.xdsSelfSignedDNSNames)
}

// No Secret is involved any more, so there is no Secret-name flag to register.
// Re-adding one would mean the operator needs Secret access again, which the
// maintainers have ruled out for this feature.
func TestSelfSignedCertHasNoSecretFlag(t *testing.T) {
	cfg := config{}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addSelfSignedFlags(fs, &cfg)

	assert.Nil(t, fs.Lookup("xds-self-signed-secret"))
}

func TestSelfSignedNamesCoverTheServiceForms(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.operatorServiceName = "coraza-operator"

	dnsNames, _, err := cfg.selfSignedNames("coraza-system")
	require.NoError(t, err)

	assert.Contains(t, dnsNames, "coraza-operator.coraza-system.svc.cluster.local")
	assert.Contains(t, dnsNames, "coraza-operator.coraza-system.svc")
	assert.Contains(t, dnsNames, "coraza-operator.coraza-system")
	assert.Contains(t, dnsNames, "coraza-operator")
}

// The certificate has to cover the address the EnvoyFilter actually dials,
// which is not derived from the Service name when it is set explicitly.
func TestSelfSignedNamesCoverAnExplicitAdvertiseAddress(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsAdvertiseAddress = "waf.example.com:9443"

	dnsNames, _, err := cfg.selfSignedNames("coraza-system")
	require.NoError(t, err)
	assert.Contains(t, dnsNames, "waf.example.com")
}

// An advertise address given as an IP literal has to become an IP SAN: a
// verifier matches anything that parses as an address against IP SANs only.
func TestSelfSignedNamesTurnAnAdvertiseIPIntoAnIPSAN(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsAdvertiseAddress = "10.0.0.7:18080"

	dnsNames, ips, err := cfg.selfSignedNames("coraza-system")
	require.NoError(t, err)
	assert.NotContains(t, dnsNames, "10.0.0.7")
	require.Condition(t, func() bool {
		for _, ip := range ips {
			if ip.String() == "10.0.0.7" {
				return true
			}
		}
		return false
	}, "10.0.0.7 is missing from the IP SANs: %v", ips)
}

func TestSelfSignedNamesAddExtraDNSNames(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsSelfSignedDNSNames = "alias.example.com, , second.example.com"

	dnsNames, _, err := cfg.selfSignedNames("coraza-system")
	require.NoError(t, err)
	assert.Contains(t, dnsNames, "alias.example.com")
	assert.Contains(t, dnsNames, "second.example.com")
	assert.NotContains(t, dnsNames, "")
}

// A configuration that cannot yield an advertise address must stop the
// operator at startup, not at the first handshake.
func TestSelfSignedStartupValidation(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	require.NoError(t, cfg.validateStartup("coraza-system"))

	noService := cfg
	noService.operatorName = ""
	assert.Error(t, noService.validateStartup("coraza-system"))

	// The same configuration is fine once the address is given outright.
	named := noService
	named.xdsAdvertiseAddress = "waf.example.com:18080"
	assert.NoError(t, named.validateStartup("coraza-system"))
}

// The minted material has to be usable by the listener as-is: a chain the
// published CA verifies, covering the advertise address.
func TestBuildSelfSignedCertMintsAUsableChain(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsAdvertiseAddress = "waf.example.com:18080"

	material, err := buildSelfSignedCert(cfg, "coraza-system")
	require.NoError(t, err)
	require.NotNil(t, material.TLSCertificate())
	require.NotEmpty(t, material.CAPEM)

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(material.CAPEM))
	leaf := material.Certificate.Leaf
	require.NotNil(t, leaf)
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:     pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.NoError(t, err)
	require.NoError(t, leaf.VerifyHostname("waf.example.com"))
	require.NoError(t, leaf.VerifyHostname("coraza-operator.coraza-system.svc"))
}
