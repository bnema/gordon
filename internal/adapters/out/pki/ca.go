// Package pki implements the certificate authority adapter for internal PKI operations.
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"bnema.dev/zerowrap"

	out "github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/pkg/validation"
)

// Compile-time check: *CA satisfies the CertificateAuthority boundary.
var _ out.CertificateAuthority = (*CA)(nil)

// Certificate lifetimes balance security and operational convenience:
//   - Root: long-lived to minimise key ceremony frequency; stored offline after bootstrap.
//   - Intermediate: short-lived to limit blast radius if compromised; auto-renewed.
//   - Leaf: very short-lived to reduce exposure; issued on-demand and cached in memory.
const (
	rootLifetime         = 10 * 365 * 24 * time.Hour // ~10 years
	intermediateLifetime = 7 * 24 * time.Hour        // 7 days
	leafLifetime         = 12 * time.Hour            // 12 hours

	pkiDir = "pki"

	algorithmMLDSA65   = "ML-DSA-65"
	algorithmECDSAP256 = "ECDSA P-256"

	pemTypePKCS8 = "PRIVATE KEY"
	pemTypeSEC1  = "EC PRIVATE KEY"
)

// pemPair holds a PEM encoded certificate and its private key.
type pemPair struct {
	cert []byte
	key  []byte
}

// CA implements the CertificateAuthority boundary interface.
type CA struct {
	dataDir string
	log     zerowrap.Logger

	rootCert *x509.Certificate
	rootKey  crypto.Signer
	rootPEM  []byte

	// mu guards interCert/interKey for concurrent reads during cert issuance.
	// renewMu serialises intermediate CA renewal.
	// Lock ordering: renewMu → mu (never acquire mu before renewMu).
	mu        sync.RWMutex
	interCert *x509.Certificate
	interKey  crypto.Signer

	renewMu sync.Mutex
}

// NewCA loads or generates the root and intermediate CA certificates.
func NewCA(dataDir string, log zerowrap.Logger) (*CA, error) {
	ca := &CA{
		dataDir: dataDir,
		log:     log,
	}

	dir := filepath.Join(dataDir, pkiDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create pki dir: %w", err)
	}

	if err := ca.loadOrGenerateRoot(); err != nil {
		return nil, fmt.Errorf("root CA: %w", err)
	}

	if err := ca.loadOrGenerateIntermediate(); err != nil {
		return nil, fmt.Errorf("intermediate CA: %w", err)
	}

	return ca, nil
}

// RootKeyAlgorithm returns the key algorithm of the root CA,
// either "ML-DSA-65" or "ECDSA P-256".
func (ca *CA) RootKeyAlgorithm() string {
	return CertKeyAlgorithm(ca.rootCert)
}

// CertKeyAlgorithm names the key algorithm of cert for display.
func CertKeyAlgorithm(cert *x509.Certificate) string {
	algorithm, err := keyAlgorithm(cert.PublicKey)
	if err != nil {
		return cert.PublicKeyAlgorithm.String()
	}
	return algorithm
}

// RootCertificate returns the root CA certificate in PEM format.
func (ca *CA) RootCertificate() []byte { return ca.rootPEM }

// RootCertificateDER returns the root CA certificate in DER format.
func (ca *CA) RootCertificateDER() []byte { return ca.rootCert.Raw }

// RootFingerprint returns the SHA-256 fingerprint of the root CA cert
// formatted as colon-separated hex.
func (ca *CA) RootFingerprint() string {
	return CertFingerprint(ca.rootCert)
}

// CertFingerprint returns the SHA-256 fingerprint of cert formatted as
// colon-separated uppercase hex (the format used by RootFingerprint).
func CertFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	parts := make([]string, 0, sha256.Size)
	for _, b := range sum {
		parts = append(parts, fmt.Sprintf("%02X", b))
	}
	return strings.Join(parts, ":")
}

// RootCommonName returns the CN of the root CA certificate.
func (ca *CA) RootCommonName() string {
	return ca.rootCert.Subject.CommonName
}

// IntermediateExpiresAt returns the intermediate CA certificate expiry.
func (ca *CA) IntermediateExpiresAt() time.Time {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	return ca.interCert.NotAfter
}

// RenewIntermediate regenerates the intermediate CA certificate,
// signed by the root CA. Existing leaf certs remain valid.
func (ca *CA) RenewIntermediate() error {
	ca.renewMu.Lock()
	defer ca.renewMu.Unlock()

	cert, key, err := ca.generateIntermediate()
	if err != nil {
		return err
	}
	if err := ca.storeIntermediate(cert, key); err != nil {
		return err
	}
	ca.mu.Lock()
	ca.interCert = cert
	ca.interKey = key
	ca.mu.Unlock()
	ca.log.Info().Time("expires", cert.NotAfter).Msg("intermediate CA renewed")
	return nil
}

func (ca *CA) loadOrGenerateRoot() error {
	certPath := filepath.Join(ca.dataDir, pkiDir, "root.crt")
	keyPath := filepath.Join(ca.dataDir, pkiDir, "root.key")

	certPEM, certErr := os.ReadFile(certPath)
	keyPEM, keyErr := os.ReadFile(keyPath)

	certMissing := certErr != nil && errors.Is(certErr, os.ErrNotExist)
	keyMissing := keyErr != nil && errors.Is(keyErr, os.ErrNotExist)

	switch {
	case certErr == nil && keyErr == nil:
		cert, key, err := parseCertAndKey(certPEM, keyPEM)
		if err != nil {
			return fmt.Errorf("corrupt root CA files: %w", err)
		}
		if err := verifyKeyPair(cert, key); err != nil {
			return fmt.Errorf("root CA cert/key mismatch: %w", err)
		}
		if _, err := keyAlgorithm(cert.PublicKey); err != nil {
			return fmt.Errorf("root CA: %w", err)
		}
		ca.rootCert = cert
		ca.rootKey = key
		ca.rootPEM = certPEM
		ca.log.Info().Str("cn", cert.Subject.CommonName).Msg("loaded existing root CA")
		return nil

	case certMissing && keyMissing:
		return ca.bootstrapRoot()

	case certMissing || keyMissing:
		return fmt.Errorf("incomplete root CA: cert missing=%v, key missing=%v", certMissing, keyMissing)

	default:
		if certErr != nil {
			return fmt.Errorf("read root cert: %w", certErr)
		}
		return fmt.Errorf("read root key: %w", keyErr)
	}
}

func (ca *CA) bootstrapRoot() error {
	cert, key, err := generateRoot()
	if err != nil {
		return err
	}
	pair, err := encodePair(cert, key)
	if err != nil {
		return fmt.Errorf("encode root CA: %w", err)
	}
	defer clear(pair.key)

	if err := writePair(filepath.Join(ca.dataDir, pkiDir), "root", pair); err != nil {
		return err
	}

	ca.rootCert = cert
	ca.rootKey = key
	ca.rootPEM = pair.cert
	ca.log.Info().Str("cn", cert.Subject.CommonName).Msg("generated new root CA")
	return nil
}

// generateRoot creates a self-signed ML-DSA-65 root CA.
func generateRoot() (*x509.Certificate, crypto.Signer, error) {
	key, err := generateKey(algorithmMLDSA65)
	if err != nil {
		return nil, nil, fmt.Errorf("generate root key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   fmt.Sprintf("Gordon Internal CA - %d ML-DSA Root", now.Year()),
			Organization: []string{"Gordon"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(rootLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, nil, fmt.Errorf("create root cert: %w", err)
	}

	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parse root cert: %w", err)
	}
	return cert, key, nil
}

// generateHierarchy creates a new root and intermediate in memory.
func generateHierarchy(log zerowrap.Logger) (root, inter pemPair, err error) {
	rootCert, rootKey, err := generateRoot()
	if err != nil {
		return root, inter, err
	}
	issuer := &CA{log: log, rootCert: rootCert, rootKey: rootKey}
	interCert, interKey, err := issuer.generateIntermediate()
	if err != nil {
		return root, inter, err
	}
	if root, err = encodePair(rootCert, rootKey); err != nil {
		return root, inter, err
	}
	inter, err = encodePair(interCert, interKey)
	return root, inter, err
}

// validateLoadedIntermediate parses, verifies, and checks the expiry of a loaded
// intermediate CA cert/key pair. Returns (cert, key, true) on success, or
// (nil, nil, false) if the pair should be regenerated (parse error, key mismatch,
// wrong signer, or expired). Logging is done inside this function.
func (ca *CA) validateLoadedIntermediate(certPEM, keyPEM []byte) (*x509.Certificate, crypto.Signer, bool) {
	cert, key, err := parseCertAndKey(certPEM, keyPEM)
	if err != nil {
		ca.log.Warn().Err(err).Msg("failed to parse intermediate CA, regenerating")
		return nil, nil, false
	}
	if err := verifyKeyPair(cert, key); err != nil {
		ca.log.Warn().Err(err).Msg("intermediate CA cert/key mismatch, regenerating")
		return nil, nil, false
	}
	if err := cert.CheckSignatureFrom(ca.rootCert); err != nil {
		ca.log.Warn().Err(err).Msg("intermediate CA not signed by current root, regenerating")
		return nil, nil, false
	}
	if algorithm, err := keyAlgorithm(cert.PublicKey); err != nil || algorithm != ca.RootKeyAlgorithm() {
		ca.log.Warn().Err(err).Msg("intermediate CA key algorithm differs from root, regenerating")
		return nil, nil, false
	}
	if !time.Now().Before(cert.NotAfter) {
		ca.log.Warn().Msg("intermediate CA expired, regenerating")
		return nil, nil, false
	}
	return cert, key, true
}

func (ca *CA) loadOrGenerateIntermediate() error {
	certPath := filepath.Join(ca.dataDir, pkiDir, "intermediate.crt")
	keyPath := filepath.Join(ca.dataDir, pkiDir, "intermediate.key")

	certPEM, certErr := os.ReadFile(certPath)
	keyPEM, keyErr := os.ReadFile(keyPath)

	certMissing := certErr != nil && errors.Is(certErr, os.ErrNotExist)
	keyMissing := keyErr != nil && errors.Is(keyErr, os.ErrNotExist)

	switch {
	case certErr == nil && keyErr == nil:
		if cert, key, ok := ca.validateLoadedIntermediate(certPEM, keyPEM); ok {
			ca.interCert = cert
			ca.interKey = key
			ca.log.Info().
				Str("cn", cert.Subject.CommonName).
				Time("expires", cert.NotAfter).
				Msg("loaded existing intermediate CA")
			return nil
		}

	case certMissing && keyMissing:
		// Both files absent — generate fresh intermediate below.

	case certMissing || keyMissing:
		ca.log.Warn().
			Bool("cert_missing", certMissing).
			Bool("key_missing", keyMissing).
			Msg("intermediate CA files incomplete, regenerating")

	default:
		// At least one ReadFile returned a non-NotExist error (e.g. EPERM, EIO).
		if certErr != nil {
			return fmt.Errorf("read intermediate cert: %w", certErr)
		}
		return fmt.Errorf("read intermediate key: %w", keyErr)
	}

	cert, key, err := ca.generateIntermediate()
	if err != nil {
		return err
	}
	if err := ca.storeIntermediate(cert, key); err != nil {
		return err
	}
	ca.interCert = cert
	ca.interKey = key
	return nil
}

func (ca *CA) generateIntermediate() (*x509.Certificate, crypto.Signer, error) {
	algorithm := ca.RootKeyAlgorithm()
	key, err := generateKey(algorithm)
	if err != nil {
		return nil, nil, fmt.Errorf("generate intermediate key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}

	label := "ML-DSA"
	if algorithm == algorithmECDSAP256 {
		label = "ECC"
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Gordon Internal CA - " + label + " Intermediate",
			Organization: []string{"Gordon"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(intermediateLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, ca.rootCert, key.Public(), ca.rootKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create intermediate cert: %w", err)
	}

	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parse intermediate cert: %w", err)
	}

	ca.log.Info().
		Str("cn", cert.Subject.CommonName).
		Time("expires", cert.NotAfter).
		Msg("generated new intermediate CA")
	return cert, key, nil
}

func (ca *CA) storeIntermediate(cert *x509.Certificate, key crypto.Signer) error {
	pair, err := encodePair(cert, key)
	if err != nil {
		return fmt.Errorf("encode intermediate CA: %w", err)
	}
	defer clear(pair.key)
	return writePair(filepath.Join(ca.dataDir, pkiDir), "intermediate", pair)
}

// IssueCertificate generates a leaf cert for the given domain,
// signed by the current intermediate CA.
func (ca *CA) IssueCertificate(domain string) (*tls.Certificate, error) {
	if err := validateDomain(domain); err != nil {
		return nil, fmt.Errorf("invalid domain: %w", err)
	}

	ca.mu.RLock()
	interCert := ca.interCert
	interKey := ca.interKey
	ca.mu.RUnlock()

	algorithm := ca.RootKeyAlgorithm()
	key, err := generateKey(algorithm)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	expiry := now.Add(leafLifetime)
	if expiry.After(interCert.NotAfter) {
		expiry = interCert.NotAfter.Add(-1 * time.Minute)
		if !expiry.After(now) {
			return nil, fmt.Errorf("intermediate CA too close to expiry; renewal required")
		}
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: domain,
		},
		DNSNames:    []string{domain},
		NotBefore:   now.Add(-5 * time.Minute),
		NotAfter:    expiry,
		KeyUsage:    leafKeyUsage(algorithm),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, interCert, key.Public(), interKey)
	if err != nil {
		return nil, fmt.Errorf("create leaf cert: %w", err)
	}

	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("parse leaf cert: %w", err)
	}

	return &tls.Certificate{
		Certificate: [][]byte{certDER, interCert.Raw},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}

// LeafLifetime returns the configured leaf certificate lifetime.
func (ca *CA) LeafLifetime() time.Duration {
	return leafLifetime
}

// IntermediateLifetime returns the configured intermediate CA lifetime.
func (ca *CA) IntermediateLifetime() time.Duration {
	return intermediateLifetime
}

// InstallRoot installs the root CA certificate into the system trust store.
func (ca *CA) InstallRoot(cert *x509.Certificate) error {
	return InstallRoot(cert)
}

// UninstallRoot removes the root CA certificate from the system trust store.
func (ca *CA) UninstallRoot(cert *x509.Certificate) error {
	return UninstallRoot(cert)
}

func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate serial: %w", err)
	}
	return serial, nil
}

func parseCertAndKey(certPEM, keyPEM []byte) (*x509.Certificate, crypto.Signer, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, nil, err
	}

	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode key PEM")
	}
	key, err := parseKeyPEM(keyBlock)
	if err != nil {
		return nil, nil, err
	}

	return cert, key, nil
}

func parseCertPEM(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, fmt.Errorf("failed to decode certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	return cert, nil
}

// leafKeyUsage returns the key usage of a leaf cert. ML-DSA keys can only sign.
func leafKeyUsage(algorithm string) x509.KeyUsage {
	if algorithm == algorithmMLDSA65 {
		return x509.KeyUsageDigitalSignature
	}
	return x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
}

// keyAlgorithm names the algorithm of a public key, rejecting unsupported ones.
func keyAlgorithm(pub crypto.PublicKey) (string, error) {
	switch key := pub.(type) {
	case *mldsa.PublicKey:
		if key.Parameters() == mldsa.MLDSA65() {
			return algorithmMLDSA65, nil
		}
	case *ecdsa.PublicKey:
		if key.Curve == elliptic.P256() {
			return algorithmECDSAP256, nil
		}
	}
	return "", fmt.Errorf("unsupported key type %T (only %s and %s are supported)", pub, algorithmMLDSA65, algorithmECDSAP256)
}

func generateKey(algorithm string) (crypto.Signer, error) {
	switch algorithm {
	case algorithmMLDSA65:
		return mldsa.GenerateKey(mldsa.MLDSA65())
	case algorithmECDSAP256:
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		return nil, fmt.Errorf("unsupported key algorithm %q", algorithm)
	}
}

// marshalKeyPEM encodes a private key as PKCS#8 PEM.
func marshalKeyPEM(key crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	defer clear(der)
	return pem.EncodeToMemory(&pem.Block{Type: pemTypePKCS8, Bytes: der}), nil
}

// parseKeyPEM decodes a PKCS#8 or SEC1 private key block.
func parseKeyPEM(block *pem.Block) (crypto.Signer, error) {
	var (
		key any
		err error
	)
	switch block.Type {
	case pemTypePKCS8:
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case pemTypeSEC1:
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("unsupported private key PEM type %q (only %s and %s are supported)",
			block.Type, algorithmMLDSA65, algorithmECDSAP256)
	}
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("private key type %T cannot sign", key)
	}
	return signer, nil
}

func encodePair(cert *x509.Certificate, key crypto.Signer) (pemPair, error) {
	keyPEM, err := marshalKeyPEM(key)
	if err != nil {
		return pemPair{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	return pemPair{cert: certPEM, key: keyPEM}, nil
}

// writePair writes {name}.key and then {name}.crt, each atomically. The pair as
// a whole is not atomic.
func writePair(dir, name string, pair pemPair) error {
	if err := writeSecure(filepath.Join(dir, name+".key"), pair.key, 0600); err != nil {
		return err
	}
	return writeSecure(filepath.Join(dir, name+".crt"), pair.cert, 0644)
}

// validateDomain performs defense-in-depth validation of a domain name
// before issuing a certificate.
func validateDomain(domain string) error {
	if err := validation.ValidateDomainParam(domain); err != nil {
		return err
	}
	if len(domain) > 253 {
		return fmt.Errorf("domain too long (%d chars), limit is 253", len(domain))
	}
	if strings.HasPrefix(domain, "*") {
		return fmt.Errorf("wildcard domains not allowed")
	}
	if net.ParseIP(domain) != nil {
		return fmt.Errorf("IP addresses not allowed, must be a domain name")
	}
	return nil
}

// writeSecure atomically and durably replaces path with data.
func writeSecure(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create dir for %s: %w", path, err)
	}
	file, err := stageFile(path, data, perm)
	if err != nil {
		return err
	}
	defer discardFiles([]stagedFile{file})
	return commitFiles([]stagedFile{file})
}

// stagedFile is a synced temporary file waiting to be renamed to path.
type stagedFile struct {
	tmp  string
	path string
}

// stageFile writes data to a temporary file next to path and syncs it, so that
// write errors surface before path is touched.
func stageFile(path string, data []byte, perm os.FileMode) (_ stagedFile, retErr error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return stagedFile{}, fmt.Errorf("create temp file for %s: %w", path, err)
	}
	defer func() {
		if retErr != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	// Chmod before writing to avoid TOCTOU on permissions.
	if err := tmp.Chmod(perm); err != nil {
		return stagedFile{}, fmt.Errorf("chmod temp file for %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return stagedFile{}, fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if err := syncFile(tmp); err != nil {
		return stagedFile{}, fmt.Errorf("sync temp file for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return stagedFile{}, fmt.Errorf("close temp file for %s: %w", path, err)
	}
	return stagedFile{tmp: tmp.Name(), path: path}, nil
}

// commitFiles renames staged files into place, in order, and syncs their directory.
func commitFiles(files []stagedFile) error {
	for _, file := range files {
		if err := os.Rename(file.tmp, file.path); err != nil {
			return fmt.Errorf("rename temp file to %s: %w", file.path, err)
		}
		if err := syncDir(filepath.Dir(file.path)); err != nil {
			return err
		}
	}
	return nil
}

// discardFiles removes the staged files that were not committed.
func discardFiles(files []stagedFile) {
	for _, file := range files {
		os.Remove(file.tmp)
	}
}

// syncFile is replaced by tests to simulate sync failures.
var syncFile = (*os.File).Sync

// syncDir makes the entries of dir durable, on filesystems that support it.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir %s: %w", dir, err)
	}
	defer f.Close()
	err = syncFile(f)
	if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return fmt.Errorf("sync dir %s: %w", dir, err)
	}
	return nil
}

// verifyKeyPair checks that a certificate's public key matches the private key.
func verifyKeyPair(cert *x509.Certificate, key crypto.Signer) error {
	pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(cert.PublicKey) {
		return fmt.Errorf("public keys do not match")
	}
	return nil
}
