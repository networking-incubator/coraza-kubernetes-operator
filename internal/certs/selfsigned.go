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

// Package certs mints a self-signed xDS serving certificate in memory, once,
// at startup.
//
// It exists only for installs that have neither cert-manager nor the OpenShift
// service CA and so have nothing to issue one: an OLM bundle on vanilla
// Kubernetes is the case it was written for, where the operator would
// otherwise wait forever for a Secret nothing creates. It is deliberately not
// a PKI: the key material never leaves the process, nothing is written to disk
// or to a Secret, there is no renewal and no rotation. The certificate lives
// and dies with the pod, and a restart mints a new one.
//
// That makes it suitable for trying the operator out, and unsuitable for
// production, where cert-manager or the OpenShift service CA should issue the
// certificate instead.
package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"time"
)

const (
	// validity outlives any pod. The certificate is never renewed, so it has
	// to stay valid for as long as the process runs; it is discarded on exit
	// either way.
	validity = 10 * 365 * 24 * time.Hour

	// backdate absorbs clock skew between the operator and the peers that
	// verify its certificate.
	backdate = time.Hour

	caCommonName   = "coraza-kubernetes-operator xDS CA"
	leafCommonName = "coraza-kubernetes-operator xDS"
	organization   = "coraza-kubernetes-operator"
)

// Material is the in-memory result of Generate.
type Material struct {
	// CAPEM is the PEM-encoded CA certificate. The Engine reconciler copies it
	// into every EnvoyFilter it renders so Gateways trust the xDS listener.
	CAPEM []byte
	// Certificate is the serving key pair, ready to hand to a TLS config.
	Certificate tls.Certificate
}

// TLSCertificate returns the serving key pair, or nil for the zero Material,
// which is what the caller gets when the self-signed mode is off.
func (m Material) TLSCertificate() *tls.Certificate {
	if len(m.CAPEM) == 0 {
		return nil
	}
	return &m.Certificate
}

// Generate mints a self-signed CA and a serving certificate covering dnsNames
// and ips. The CA private key is used here and then dropped: nothing can sign
// another certificate under this CA afterwards, which is the point.
func Generate(dnsNames []string, ips []net.IP, now time.Time) (Material, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Material{}, fmt.Errorf("generate CA key: %w", err)
	}
	serial, err := serialNumber()
	if err != nil {
		return Material{}, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: caCommonName, Organization: []string{organization}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		// The CA signs leaves only; it never signs another CA.
		MaxPathLen:     0,
		MaxPathLenZero: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return Material{}, fmt.Errorf("self-sign CA certificate: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return Material{}, fmt.Errorf("parse generated CA certificate: %w", err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Material{}, fmt.Errorf("generate serving key: %w", err)
	}
	serial, err = serialNumber()
	if err != nil {
		return Material{}, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: leafCommonName, Organization: []string{organization}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              caCert.NotAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &key.PublicKey, caKey)
	if err != nil {
		return Material{}, fmt.Errorf("sign serving certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return Material{}, fmt.Errorf("parse generated serving certificate: %w", err)
	}

	return Material{
		CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		Certificate: tls.Certificate{
			Certificate: [][]byte{leafDER},
			PrivateKey:  key,
			// Leaf spares every handshake a re-parse, and lets the listener
			// report the expiry it serves without decoding the DER again.
			Leaf: leaf,
		},
	}, nil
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
