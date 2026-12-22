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
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Secret data keys. tls.crt and tls.key match the names a kubernetes.io/tls
// Secret uses, so an operator-managed Secret can be swapped for a
// cert-manager one without touching the mount or the flags.
const (
	SecretCACertKey  = "ca.crt"
	SecretCAKeyKey   = "ca.key"
	SecretTLSCertKey = corev1.TLSCertKey
	SecretTLSKeyKey  = corev1.TLSPrivateKeyKey
)

// checkInterval is how often a running operator re-examines the stored
// material. It is far shorter than RenewBefore, so a renewal is never missed
// and never urgent.
const checkInterval = 12 * time.Hour

// managedByLabel marks the Secret as operator-owned, so an administrator can
// tell it apart from one they supplied themselves.
const managedByLabel = "app.kubernetes.io/managed-by"

// ProvisionerConfig is the input to NewProvisioner.
type ProvisionerConfig struct {
	// Client talks to the API server directly. The provisioner runs before
	// the manager cache has started, so it cannot use a cached reader.
	Client     kubernetes.Interface
	Namespace  string
	SecretName string
	// DNSNames and IPs are the subject alternative names the serving
	// certificate must carry; see ServingNames.
	DNSNames []string
	IPs      []net.IP
	// CertPath, KeyPath and CAPath are where the material is written for the
	// listener to read. They must be on a writable volume.
	CertPath string
	KeyPath  string
	CAPath   string
	// OperatorName labels the Secret. It is cosmetic.
	OperatorName string
	Logger       logr.Logger

	// now and interval exist for tests.
	now      func() time.Time
	interval time.Duration
}

// The Secret lives in the operator's own namespace, so the grant is a Role
// rather than a ClusterRole. list and watch are deliberately absent: the
// provisioner reads one Secret by name through a direct client.
// +kubebuilder:rbac:groups="",namespace=system,resources=secrets,verbs=get;create;update

// Provisioner keeps a self-signed CA and serving certificate in a Secret and
// mirrors them onto local disk for the xDS listener to serve.
//
// The Secret, not the local files, is the source of truth: every replica
// reads the same one, so each serves a certificate the single CA published to
// Gateways can verify. A replica that loses the race to create or renew takes
// the winner's material rather than overwriting it.
type Provisioner struct {
	config ProvisionerConfig
	logger logr.Logger
	now    func() time.Time
}

// NewProvisioner validates the configuration and returns a provisioner.
func NewProvisioner(config ProvisionerConfig) (*Provisioner, error) {
	switch {
	case config.Client == nil:
		return nil, errors.New("a Kubernetes client is required")
	case config.Namespace == "":
		return nil, errors.New("a namespace is required")
	case config.SecretName == "":
		return nil, errors.New("a Secret name is required")
	case len(config.DNSNames) == 0 && len(config.IPs) == 0:
		return nil, errors.New("at least one subject alternative name is required")
	case config.CertPath == "" || config.KeyPath == "" || config.CAPath == "":
		return nil, errors.New("certificate, key and CA paths are required")
	}
	logger := config.Logger
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	now := config.now
	if now == nil {
		now = time.Now
	}
	if config.interval <= 0 {
		config.interval = checkInterval
	}
	return &Provisioner{config: config, logger: logger, now: now}, nil
}

// Ensure makes the Secret hold usable material and writes it to disk. It is
// idempotent: when the stored certificate is still good it only reconciles
// the files.
func (p *Provisioner) Ensure(ctx context.Context) error {
	material, err := p.ensureSecret(ctx)
	if err != nil {
		return err
	}
	return p.writeFiles(material)
}

// Start runs Ensure on an interval until ctx ends, so a long-lived operator
// renews its serving certificate without a restart. A failure is logged and
// retried on the next tick rather than taking the manager down: the existing
// certificate is still being served and is good for RenewBefore yet.
func (p *Provisioner) Start(ctx context.Context) error {
	ticker := time.NewTicker(p.config.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := p.Ensure(ctx); err != nil {
				p.logger.Error(err, "Failed to refresh the self-signed xDS certificate")
			}
		}
	}
}

// NeedLeaderElection reports false: every replica needs the material on its
// own disk, and the writes are safe to race.
func (p *Provisioner) NeedLeaderElection() bool {
	return false
}

// ensureSecret returns material good until the renewal deadline, creating or
// updating the Secret when what is stored falls short.
func (p *Provisioner) ensureSecret(ctx context.Context) (Material, error) {
	secrets := p.config.Client.CoreV1().Secrets(p.config.Namespace)
	deadline := p.now().Add(RenewBefore)

	existing, err := secrets.Get(ctx, p.config.SecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		material, genErr := Generate(p.config.DNSNames, p.config.IPs, p.now())
		if genErr != nil {
			return Material{}, genErr
		}
		created, createErr := secrets.Create(ctx, p.secret(material, ""), metav1.CreateOptions{})
		if createErr == nil {
			p.logger.Info("Generated a self-signed xDS certificate",
				"secret", p.config.SecretName, "namespace", p.config.Namespace, "dnsNames", p.config.DNSNames)
			return materialFrom(created), nil
		}
		if !apierrors.IsAlreadyExists(createErr) {
			return Material{}, fmt.Errorf("create Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, createErr)
		}
		// Another replica created it first. Its material is as good as ours
		// and is the one the CA bundle will be published from.
		existing, err = secrets.Get(ctx, p.config.SecretName, metav1.GetOptions{})
	}
	if err != nil {
		return Material{}, fmt.Errorf("read Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, err)
	}

	stored := materialFrom(existing)
	checkErr := stored.Check(p.config.DNSNames, p.config.IPs, deadline)
	if checkErr == nil {
		return stored, nil
	}
	p.logger.Info("Replacing the self-signed xDS certificate", "reason", checkErr.Error(),
		"secret", p.config.SecretName, "namespace", p.config.Namespace)

	replacement, err := p.replace(stored)
	if err != nil {
		return Material{}, err
	}
	updated, err := secrets.Update(ctx, p.secret(replacement, existing.ResourceVersion), metav1.UpdateOptions{})
	if err != nil {
		if !apierrors.IsConflict(err) {
			return Material{}, fmt.Errorf("update Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, err)
		}
		// Another replica renewed first. Re-read and use what it wrote: two
		// replicas serving certificates from different CAs would break every
		// Gateway that got the other one's bundle.
		current, getErr := secrets.Get(ctx, p.config.SecretName, metav1.GetOptions{})
		if getErr != nil {
			return Material{}, fmt.Errorf("re-read Secret %s/%s after a conflict: %w",
				p.config.Namespace, p.config.SecretName, getErr)
		}
		return materialFrom(current), nil
	}
	return materialFrom(updated), nil
}

// replace renews the serving certificate under the stored CA when that CA is
// still sound, and mints a whole new pair when it is not. Keeping the CA is
// what makes renewal invisible to Gateways.
func (p *Provisioner) replace(stored Material) (Material, error) {
	now := p.now()
	// The CA must outlive the leaf it is about to sign, or the leaf would be
	// truncated to the CA's remaining life and need renewing again at once.
	caErr := stored.CheckCA(now.Add(leafValidity))
	if caErr != nil {
		p.logger.Info("Generating a new xDS CA", "reason", caErr.Error())
		return Generate(p.config.DNSNames, p.config.IPs, now)
	}
	renewed, renewErr := stored.Renew(p.config.DNSNames, p.config.IPs, now)
	if renewErr != nil {
		p.logger.Error(renewErr, "Failed to renew under the stored CA; generating a new CA")
		return Generate(p.config.DNSNames, p.config.IPs, now)
	}
	return renewed, nil
}

// secret renders the Secret object. A non-empty resourceVersion makes the
// write a compare-and-swap, so a concurrent renewal is detected rather than
// clobbered.
func (p *Provisioner) secret(material Material, resourceVersion string) *corev1.Secret {
	name := p.config.OperatorName
	if name == "" {
		name = organization
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            p.config.SecretName,
			Namespace:       p.config.Namespace,
			ResourceVersion: resourceVersion,
			Labels: map[string]string{
				"app.kubernetes.io/name": name,
				managedByLabel:           organization,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			SecretCACertKey:  material.CACert,
			SecretCAKeyKey:   material.CAKey,
			SecretTLSCertKey: material.TLSCert,
			SecretTLSKeyKey:  material.TLSKey,
		},
	}
}

func materialFrom(secret *corev1.Secret) Material {
	if secret == nil {
		return Material{}
	}
	return Material{
		CACert:  secret.Data[SecretCACertKey],
		CAKey:   secret.Data[SecretCAKeyKey],
		TLSCert: secret.Data[SecretTLSCertKey],
		TLSKey:  secret.Data[SecretTLSKeyKey],
	}
}

// writeFiles mirrors the material onto disk for the listener's certificate
// watcher and CA source to read.
//
// The key is written before the certificate so a watcher that wakes on the
// certificate finds a key that already matches it. Each file lands by rename,
// so a reader never sees a partial one; a watcher that wakes between the two
// renames reads a mismatched pair once, logs it, and recovers on the next
// event.
func (p *Provisioner) writeFiles(material Material) error {
	files := []struct {
		path    string
		content []byte
		mode    os.FileMode
	}{
		{p.config.KeyPath, material.TLSKey, 0o600},
		{p.config.CertPath, material.TLSCert, 0o644},
		{p.config.CAPath, material.CACert, 0o644},
	}
	for _, file := range files {
		if len(file.content) == 0 {
			return fmt.Errorf("no content to write to %s", file.path)
		}
		if same, err := sameContent(file.path, file.content); err != nil {
			return err
		} else if same {
			// Rewriting identical bytes would wake the certificate watcher on
			// every interval for nothing.
			continue
		}
		if err := writeAtomic(file.path, file.content, file.mode); err != nil {
			return err
		}
		p.logger.Info("Wrote the self-signed xDS material", "path", file.path)
	}
	return nil
}

func sameContent(path string, content []byte) (bool, error) {
	// The path comes from the operator's own flags, not from any API object a
	// tenant can write, and it is the same file the listener reads.
	current, err := os.ReadFile(path) // #nosec G304
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	return string(current) == string(content), nil
}

func writeAtomic(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	// Only the operator reads these files; the mount point normally exists
	// already, so this covers a bare directory in tests and local runs.
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	temp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("create a temporary file in %s: %w", dir, err)
	}
	name := temp.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return fmt.Errorf("chmod %s: %w", name, err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", name, path, err)
	}
	return nil
}
