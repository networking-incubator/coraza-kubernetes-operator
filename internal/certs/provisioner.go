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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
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

	mu sync.Mutex
	// startupCA is the CA this replica published. The listener caches it and
	// the Engine reconciler copies it into every EnvoyFilter, so once it is
	// set, material signed by a different CA must not be served until a
	// restart reloads both.
	startupCA []byte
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
//
// Call it before the xDS listener is built. It is the only path allowed to
// mint a new CA, because the listener caches the CA bundle it reads at
// startup and hands that copy to the Engine reconciler.
func (p *Provisioner) Ensure(ctx context.Context) error {
	return p.ensure(ctx, true)
}

// Start renews the serving certificate on an interval until ctx ends, so a
// long-lived operator does not need a restart to stay valid. A failure is
// logged and retried on the next tick rather than taking the manager down:
// the certificate being served is still good for RenewBefore.
//
// It never mints a new CA. Doing so while running would leave this replica
// serving a chain that the CA already published to Gateways cannot verify,
// with no way to retract it: CASource caches the bundle it read at startup,
// and the EnvoyFilters carry a copy of it.
func (p *Provisioner) Start(ctx context.Context) error {
	ticker := time.NewTicker(p.config.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := p.ensure(ctx, false); err != nil {
				p.logger.Error(err, "Failed to refresh the self-signed xDS certificate")
			}
		}
	}
}

func (p *Provisioner) ensure(ctx context.Context, allowNewCA bool) error {
	material, err := p.ensureSecret(ctx, allowNewCA)
	if err != nil {
		return err
	}
	if err := p.writeFiles(material); err != nil {
		return err
	}
	if allowNewCA {
		// This is the CA the listener is about to read and the Engine
		// reconciler will publish. Later passes must not move off it.
		p.mu.Lock()
		p.startupCA = material.CACert
		p.mu.Unlock()
	}
	return nil
}

// checkPublishedCA refuses material signed by a CA other than the one this
// replica published. A peer that restarts near CA expiry replaces the shared
// material; adopting it here would serve a leaf that the bundle already in
// this replica's EnvoyFilters cannot verify, and CASource caches that bundle
// for the life of the process.
func (p *Provisioner) checkPublishedCA(stored Material, allowNewCA bool) error {
	if allowNewCA {
		return nil
	}
	p.mu.Lock()
	published := p.startupCA
	p.mu.Unlock()
	if len(published) == 0 || bytes.Equal(stored.CACert, published) {
		return nil
	}
	return fmt.Errorf("another replica replaced the xDS CA in Secret %s/%s; serving a certificate signed by "+
		"it would break Gateways still holding the CA this replica published. Restart the operator replicas "+
		"to load the new CA and republish it", p.config.Namespace, p.config.SecretName)
}

// NeedLeaderElection reports false: every replica needs the material on its
// own disk, and the writes are safe to race.
func (p *Provisioner) NeedLeaderElection() bool {
	return false
}

// ensureAttempts bounds the read-modify-write loop. Each extra pass means
// another replica wrote first; a handful is plenty, and looping forever would
// hide a Secret something else keeps rewriting.
const ensureAttempts = 3

// ensureSecret returns material good until the renewal deadline, creating or
// updating the Secret when what is stored falls short.
//
// Losing a race is not an error: whatever the winner stored is the material
// the CA bundle is published from, so this re-reads and validates it rather
// than overwriting it. Two replicas serving chains from different CAs would
// break every Gateway that received the other one's bundle.
func (p *Provisioner) ensureSecret(ctx context.Context, allowNewCA bool) (Material, error) {
	secrets := p.config.Client.CoreV1().Secrets(p.config.Namespace)

	for attempt := 1; attempt <= ensureAttempts; attempt++ {
		existing, err := secrets.Get(ctx, p.config.SecretName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			created, createErr := p.create(ctx, secrets, allowNewCA)
			if createErr == nil {
				return created, nil
			}
			if !apierrors.IsAlreadyExists(createErr) {
				return Material{}, createErr
			}
			// A peer created it first; the next pass reads and validates it.
			continue

		case err != nil:
			return Material{}, fmt.Errorf("read Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, err)
		}

		stored := materialFrom(existing)
		// Before anything else: a CA swapped out from under this replica is
		// not something a renewal can repair.
		if err := p.checkPublishedCA(stored, allowNewCA); err != nil {
			return Material{}, err
		}
		checkErr := stored.Check(p.config.DNSNames, p.config.IPs, p.now().Add(RenewBefore))
		if checkErr == nil {
			return stored, nil
		}
		p.logger.Info("Replacing the self-signed xDS certificate", "reason", checkErr.Error(),
			"secret", p.config.SecretName, "namespace", p.config.Namespace, "attempt", attempt)

		replacement, replaceErr := p.replace(stored, allowNewCA)
		if replaceErr != nil {
			return Material{}, replaceErr
		}
		updated, updateErr := secrets.Update(ctx, p.secret(replacement, existing.ResourceVersion), metav1.UpdateOptions{})
		if updateErr == nil {
			return materialFrom(updated), nil
		}
		if !apierrors.IsConflict(updateErr) {
			return Material{}, fmt.Errorf("update Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, updateErr)
		}
		// A peer renewed first. Loop: the next pass validates what it wrote,
		// so a winner whose material does not cover this replica's names is
		// not silently installed.
	}
	return Material{}, fmt.Errorf("the Secret %s/%s changed under us on %d attempts running",
		p.config.Namespace, p.config.SecretName, ensureAttempts)
}

// create mints and stores the first material. A missing Secret on a running
// operator is not something this can fix: see Start.
func (p *Provisioner) create(ctx context.Context, secrets typedcorev1.SecretInterface, allowNewCA bool) (Material, error) {
	if !allowNewCA {
		return Material{}, fmt.Errorf("the Secret %s/%s no longer exists; minting a new CA now would serve a chain "+
			"Gateways cannot verify. Restart the operator replicas to mint one and republish it",
			p.config.Namespace, p.config.SecretName)
	}
	material, err := Generate(p.config.DNSNames, p.config.IPs, p.now())
	if err != nil {
		return Material{}, err
	}
	created, err := secrets.Create(ctx, p.secret(material, ""), metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return Material{}, err
		}
		return Material{}, fmt.Errorf("create Secret %s/%s: %w", p.config.Namespace, p.config.SecretName, err)
	}
	p.logger.Info("Generated a self-signed xDS certificate",
		"secret", p.config.SecretName, "namespace", p.config.Namespace, "dnsNames", p.config.DNSNames)
	return materialFrom(created), nil
}

// replace renews the serving certificate under the stored CA, which is what
// makes renewal invisible to Gateways. A whole new pair is minted only when
// the stored CA cannot sign one and the caller allows it.
func (p *Provisioner) replace(stored Material, allowNewCA bool) (Material, error) {
	now := p.now()
	// The CA only has to outlive the renewal deadline, not a full leaf
	// lifetime: sign truncates the leaf to the CA's own NotAfter, and Check
	// asks for no more headroom than this, so a truncated leaf settles
	// instead of looping. Demanding a full lifetime would strand a replica
	// in the last year of the CA's life, refusing to renew the leaf it is
	// still serving while a routine restart silently replaced the CA that
	// Gateways already trust.
	reason := stored.CheckCA(now.Add(RenewBefore))
	if reason == nil {
		renewed, renewErr := stored.Renew(p.config.DNSNames, p.config.IPs, now)
		if renewErr == nil {
			return renewed, nil
		}
		reason = renewErr
	}
	if !allowNewCA {
		return Material{}, fmt.Errorf("the stored xDS CA can no longer sign a serving certificate (%w); "+
			"restart the operator replicas to mint a new CA and republish it to Gateways", reason)
	}
	p.logger.Info("Generating a new xDS CA", "reason", reason.Error())
	return Generate(p.config.DNSNames, p.config.IPs, now)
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
