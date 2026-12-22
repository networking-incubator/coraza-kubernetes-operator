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

// Package certs mints and maintains the xDS serving certificate when no
// cluster component issues one. It exists for installs that have neither Helm
// (which can mint a key pair at template time) nor the OpenShift service CA:
// an OLM bundle on vanilla Kubernetes has neither, and the operator would
// otherwise wait forever for a Secret nothing creates.
package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"
)

const (
	// caValidity is long on purpose. The CA certificate is copied into every
	// EnvoyFilter the Engine reconciler renders, so replacing it means every
	// Gateway has to pick up a new bundle. That is a migration, not a routine
	// rotation, and it must not fall due on its own.
	caValidity = 10 * 365 * 24 * time.Hour

	// leafValidity bounds the serving certificate. The provisioner renews it
	// under the same CA, which Gateways never have to notice.
	leafValidity = 365 * 24 * time.Hour

	// RenewBefore is how long ahead of expiry the serving certificate is
	// replaced. It is far wider than the provisioner's check interval, so a
	// replica that is down for a few days still renews in time.
	RenewBefore = 30 * 24 * time.Hour

	// backdate absorbs clock skew between the operator and the peers that
	// verify its certificate.
	backdate = time.Hour

	caCommonName   = "coraza-kubernetes-operator xDS CA"
	leafCommonName = "coraza-kubernetes-operator xDS"
	organization   = "coraza-kubernetes-operator"
)

// Material is a self-signed CA and the serving key pair it signed, all PEM
// encoded. The CA private key is kept so the serving certificate can be
// renewed under the same CA that Gateways already trust.
type Material struct {
	CACert  []byte
	CAKey   []byte
	TLSCert []byte
	TLSKey  []byte
}

// Generate mints a new CA and a serving certificate covering dnsNames and ips.
func Generate(dnsNames []string, ips []net.IP, now time.Time) (Material, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Material{}, fmt.Errorf("generate CA key: %w", err)
	}
	serial, err := serialNumber()
	if err != nil {
		return Material{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: caCommonName, Organization: []string{organization}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		// The CA signs leaves only; it never signs another CA.
		MaxPathLen:     0,
		MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
	if err != nil {
		return Material{}, fmt.Errorf("self-sign CA certificate: %w", err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		return Material{}, fmt.Errorf("parse generated CA certificate: %w", err)
	}
	caKeyPEM, err := encodeKey(caKey)
	if err != nil {
		return Material{}, err
	}

	material := Material{CACert: encodeCert(der), CAKey: caKeyPEM}
	return material.sign(caCert, caKey, dnsNames, ips, now)
}

// Renew signs a fresh serving certificate for dnsNames and ips with the CA
// already in m, leaving the CA itself untouched.
func (m Material) Renew(dnsNames []string, ips []net.IP, now time.Time) (Material, error) {
	caCert, caKey, err := m.parseCA()
	if err != nil {
		return Material{}, err
	}
	return Material{CACert: m.CACert, CAKey: m.CAKey}.sign(caCert, caKey, dnsNames, ips, now)
}

// sign issues the serving key pair and returns m with it attached.
func (m Material) sign(caCert *x509.Certificate, caKey *ecdsa.PrivateKey,
	dnsNames []string, ips []net.IP, now time.Time,
) (Material, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Material{}, fmt.Errorf("generate serving key: %w", err)
	}
	serial, err := serialNumber()
	if err != nil {
		return Material{}, err
	}
	// The leaf must not outlive the CA that signed it.
	notAfter := now.Add(leafValidity)
	if notAfter.After(caCert.NotAfter) {
		notAfter = caCert.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: leafCommonName, Organization: []string{organization}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	if err != nil {
		return Material{}, fmt.Errorf("sign serving certificate: %w", err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return Material{}, err
	}
	m.TLSCert = encodeCert(der)
	m.TLSKey = keyPEM
	return m, nil
}

// Check reports why m cannot keep serving dnsNames and ips until deadline. A
// nil return means the material is complete, internally consistent, and good
// for long enough that it does not need replacing yet.
func (m Material) Check(dnsNames []string, ips []net.IP, deadline time.Time) error {
	if err := m.CheckCA(deadline); err != nil {
		return err
	}
	if len(m.TLSCert) == 0 || len(m.TLSKey) == 0 {
		return errors.New("serving key pair is missing")
	}
	// X509KeyPair is what proves the private key matches the certificate.
	pair, err := tls.X509KeyPair(m.TLSCert, m.TLSKey)
	if err != nil {
		return fmt.Errorf("serving key pair is unusable: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse serving certificate: %w", err)
	}
	if deadline.After(leaf.NotAfter) {
		return fmt.Errorf("serving certificate expires at %s, before %s", leaf.NotAfter, deadline)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(m.CACert) {
		return errors.New("CA bundle holds no certificate")
	}
	// Verify at NotBefore+backdate rather than now: a certificate minted
	// moments ago is backdated, and one checked for renewal is not expired
	// yet, so the chain is valid at that instant in both cases.
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:       pool,
		CurrentTime: leaf.NotBefore.Add(backdate),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("serving certificate is not signed by the CA: %w", err)
	}

	for _, name := range dnsNames {
		if strings.HasSuffix(name, ".") {
			// VerifyHostname trims the root label before matching, so it
			// cannot tell this spelling from the trimmed one and a
			// certificate carrying only the trimmed name would look
			// complete. The asset cluster matches its host with an anchored
			// literal regex, so the exact spelling has to be present or that
			// channel fails until some unrelated renewal happens to add it.
			if !slices.Contains(leaf.DNSNames, name) {
				return fmt.Errorf("serving certificate does not carry %q exactly", name)
			}
			continue
		}
		if err := leaf.VerifyHostname(name); err != nil {
			return fmt.Errorf("serving certificate does not cover %q: %w", name, err)
		}
	}
	for _, ip := range ips {
		if err := leaf.VerifyHostname(ip.String()); err != nil {
			return fmt.Errorf("serving certificate does not cover %s: %w", ip, err)
		}
	}
	return nil
}

// CheckCA reports why the CA in m cannot sign a certificate that stays valid
// until deadline. The provisioner uses it to tell a routine leaf renewal from
// a full regeneration.
func (m Material) CheckCA(deadline time.Time) error {
	if len(m.CACert) == 0 || len(m.CAKey) == 0 {
		return errors.New("CA key pair is missing")
	}
	caCert, _, err := m.parseCA()
	if err != nil {
		return err
	}
	if !caCert.IsCA {
		return errors.New("CA certificate is not a CA")
	}
	if deadline.After(caCert.NotAfter) {
		return fmt.Errorf("CA certificate expires at %s, before %s", caCert.NotAfter, deadline)
	}
	return nil
}

// parseCA decodes the CA certificate and key and confirms they belong
// together, so a half-replaced Secret is never used to sign.
func (m Material) parseCA() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certBlock, _ := pem.Decode(m.CACert)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, nil, errors.New("CA certificate is not PEM encoded")
	}
	caCert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA certificate: %w", err)
	}
	keyBlock, _ := pem.Decode(m.CAKey)
	if keyBlock == nil {
		return nil, nil, errors.New("CA key is not PEM encoded")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA key: %w", err)
	}
	caKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("CA key is %T, want an ECDSA key", parsed)
	}
	pub, ok := caCert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(caKey.Public()) {
		return nil, nil, errors.New("CA key does not match the CA certificate")
	}
	return caCert, caKey, nil
}

func encodeCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func serialNumber() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 127)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	// Zero is not a legal serial number; the odds are negligible but the
	// branch is cheaper than reasoning about them.
	return serial.Add(serial, big.NewInt(1)), nil
}
