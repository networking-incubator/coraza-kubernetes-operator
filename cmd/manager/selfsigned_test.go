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
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8sfake "k8s.io/client-go/kubernetes/fake"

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
	assert.Empty(t, cfg.xdsSelfSignedSecret)
	assert.Empty(t, cfg.xdsSelfSignedDNSNames)

	provisioner, err := buildCertProvisioner(selfSignedBaseConfig(), "coraza-system", k8sfake.NewSimpleClientset())
	require.NoError(t, err)
	assert.Nil(t, provisioner, "no provisioner may be built while the flag is off")
}

func TestSelfSignedCertFlagsParse(t *testing.T) {
	cfg := config{}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addSelfSignedFlags(fs, &cfg)
	require.NoError(t, fs.Parse([]string{
		"--xds-self-signed-cert=true",
		"--xds-self-signed-secret=coraza-xds-cert",
		"--xds-self-signed-dns-names=a.example.com,b.example.com",
	}))

	assert.True(t, cfg.xdsSelfSignedCert)
	assert.Equal(t, "coraza-xds-cert", cfg.xdsSelfSignedSecret)
	assert.Equal(t, "a.example.com,b.example.com", cfg.xdsSelfSignedDNSNames)
}

func TestSelfSignedConfigDerivesSecretAndNames(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.operatorServiceName = "coraza-operator"

	provisionerConfig, err := cfg.selfSignedConfig("coraza-system")
	require.NoError(t, err)

	assert.Equal(t, "coraza-operator-xds-cert", provisionerConfig.SecretName)
	assert.Equal(t, "coraza-system", provisionerConfig.Namespace)
	assert.Equal(t, "/etc/coraza-tls/tls.crt", provisionerConfig.CertPath)
	assert.Equal(t, "/etc/coraza-tls/tls.key", provisionerConfig.KeyPath)
	assert.Equal(t, "/etc/coraza-tls/ca.crt", provisionerConfig.CAPath)
	assert.Contains(t, provisionerConfig.DNSNames, "coraza-operator.coraza-system.svc.cluster.local")
	assert.Contains(t, provisionerConfig.DNSNames, "coraza-operator.coraza-system.svc")
}

// The certificate has to cover the address the EnvoyFilter actually dials,
// which is not derived from the Service name when it is set explicitly.
func TestSelfSignedConfigCoversAnExplicitAdvertiseAddress(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsAdvertiseAddress = "waf.example.com:9443"

	provisionerConfig, err := cfg.selfSignedConfig("coraza-system")
	require.NoError(t, err)
	assert.Contains(t, provisionerConfig.DNSNames, "waf.example.com")
}

func TestSelfSignedConfigAddsExtraDNSNames(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsSelfSignedDNSNames = "alias.example.com, , second.example.com"

	provisionerConfig, err := cfg.selfSignedConfig("coraza-system")
	require.NoError(t, err)
	assert.Contains(t, provisionerConfig.DNSNames, "alias.example.com")
	assert.Contains(t, provisionerConfig.DNSNames, "second.example.com")
	assert.NotContains(t, provisionerConfig.DNSNames, "")
}

func TestSelfSignedConfigHonoursAnExplicitSecretName(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	cfg.xdsSelfSignedSecret = "my-own-secret"

	provisionerConfig, err := cfg.selfSignedConfig("coraza-system")
	require.NoError(t, err)
	assert.Equal(t, "my-own-secret", provisionerConfig.SecretName)
}

// A bad name must stop the operator at startup, not when it first tries to
// write and finds the API server rejecting it.
func TestSelfSignedStartupValidation(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true
	require.NoError(t, cfg.validateStartup("coraza-system"))

	badName := cfg
	badName.xdsSelfSignedSecret = "Not_A_Valid_Name"
	assert.ErrorContains(t, badName.validateStartup("coraza-system"), "is not a valid Secret name")

	noService := cfg
	noService.operatorName = ""
	noService.xdsAdvertiseAddress = "waf.example.com:18080"
	assert.ErrorContains(t, noService.validateStartup("coraza-system"), "needs a Secret name")

	// The same configuration is fine once the Secret is named outright.
	named := noService
	named.xdsSelfSignedSecret = "coraza-xds-cert"
	assert.NoError(t, named.validateStartup("coraza-system"))
}

func TestBuildCertProvisionerWiresTheClient(t *testing.T) {
	cfg := selfSignedBaseConfig()
	cfg.xdsSelfSignedCert = true

	provisioner, err := buildCertProvisioner(cfg, "coraza-system", k8sfake.NewSimpleClientset())
	require.NoError(t, err)
	require.NotNil(t, provisioner)
	// Every replica writes the material to its own disk, so this must not be
	// gated on leader election.
	assert.False(t, provisioner.NeedLeaderElection())
}
