package pki_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/bnema/gordon/internal/adapters/out/pki"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLogger() zerowrap.Logger {
	return zerowrap.Default()
}

func TestNewCA_GeneratesRootAndIntermediate(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)

	// Root cert exists on disk
	rootPEM, err := os.ReadFile(filepath.Join(dir, "pki", "root.crt"))
	require.NoError(t, err)
	block, _ := pem.Decode(rootPEM)
	require.NotNil(t, block)
	rootCert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	assert.True(t, rootCert.IsCA)
	assert.Equal(t, rootCert.Issuer.CommonName, rootCert.Subject.CommonName) // self-signed

	// Intermediate cert exists on disk
	interPEM, err := os.ReadFile(filepath.Join(dir, "pki", "intermediate.crt"))
	require.NoError(t, err)
	block, _ = pem.Decode(interPEM)
	require.NotNil(t, block)
	interCert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	assert.True(t, interCert.IsCA)
	assert.NotEqual(t, interCert.Issuer.CommonName, interCert.Subject.CommonName) // signed by root

	// Interface methods work
	assert.NotEmpty(t, ca.RootCertificate())
	assert.NotEmpty(t, ca.RootCertificateDER())
	assert.NotEmpty(t, ca.RootFingerprint())
	assert.NotEmpty(t, ca.RootCommonName())
	assert.False(t, ca.IntermediateExpiresAt().IsZero())
}

func TestCA_IssueCertificate(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)

	cert, err := ca.IssueCertificate("test.example.com")
	require.NoError(t, err)
	require.NotNil(t, cert)

	// Parse the leaf cert
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	assert.Equal(t, "test.example.com", leaf.Subject.CommonName)
	assert.Contains(t, leaf.DNSNames, "test.example.com")
	assert.False(t, leaf.IsCA)

	// Verify chain: leaf -> intermediate -> root
	rootPool := x509.NewCertPool()
	rootPool.AppendCertsFromPEM(ca.RootCertificate())
	interPool := x509.NewCertPool()
	inter, err := x509.ParseCertificate(cert.Certificate[1])
	require.NoError(t, err)
	interPool.AddCert(inter)

	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:         rootPool,
		Intermediates: interPool,
	})
	assert.NoError(t, err, "leaf cert should verify against root CA")
}

func TestCA_RenewIntermediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, err := pki.NewCA(t.TempDir(), testLogger())
		require.NoError(t, err)

		oldExpiry := ca.IntermediateExpiresAt()

		// x509 timestamps have second precision.
		time.Sleep(time.Hour)

		require.NoError(t, ca.RenewIntermediate())
		assert.Equal(t, oldExpiry.Add(time.Hour), ca.IntermediateExpiresAt())

		// Leaf certs should still work after renewal
		cert, err := ca.IssueCertificate("after-renewal.example.com")
		require.NoError(t, err)
		require.NotNil(t, cert)
	})
}

func readCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// writeCA signs a CA certificate for key and stores the pair as {name}.crt/.key.
// A nil parent makes it self-signed. The key is SEC1 for ECDSA, PKCS#8 otherwise.
func writeCA(t *testing.T, dir, name string, key crypto.Signer, parent *x509.Certificate, parentKey crypto.Signer) *x509.Certificate {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "Test " + name},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	if parent == nil {
		template.MaxPathLen = 1
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), parentKey)
	require.NoError(t, err)

	keyType := "PRIVATE KEY"
	var keyDER []byte
	if ecKey, ok := key.(*ecdsa.PrivateKey); ok {
		keyType = "EC PRIVATE KEY"
		keyDER, err = x509.MarshalECPrivateKey(ecKey)
	} else {
		keyDER, err = x509.MarshalPKCS8PrivateKey(key)
	}
	require.NoError(t, err)

	pkiPath := filepath.Join(dir, "pki")
	require.NoError(t, os.MkdirAll(pkiPath, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(pkiPath, name+".key"),
		pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: keyDER}), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(pkiPath, name+".crt"),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644))

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func p256Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

func assertMLDSA65(t *testing.T, cert *x509.Certificate) {
	t.Helper()
	key, ok := cert.PublicKey.(*mldsa.PublicKey)
	require.True(t, ok, "expected ML-DSA key, got %T", cert.PublicKey)
	assert.Equal(t, mldsa.MLDSA65(), key.Parameters())
}

func assertP256(t *testing.T, cert *x509.Certificate) {
	t.Helper()
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok, "expected ECDSA key, got %T", cert.PublicKey)
	assert.Equal(t, elliptic.P256(), key.Curve)
}

// issueAndVerify issues a leaf and verifies it against the CA root.
func issueAndVerify(t *testing.T, ca *pki.CA) (leaf, inter *x509.Certificate) {
	t.Helper()
	cert, err := ca.IssueCertificate("test.example.com")
	require.NoError(t, err)
	leaf, err = x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	inter, err = x509.ParseCertificate(cert.Certificate[1])
	require.NoError(t, err)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca.RootCertificate()))
	inters := x509.NewCertPool()
	inters.AddCert(inter)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inters, DNSName: "test.example.com"})
	require.NoError(t, err)
	return leaf, inter
}

func assertMLDSAHierarchy(t *testing.T, dir string, ca *pki.CA) {
	t.Helper()
	root := readCert(t, filepath.Join(dir, "pki", "root.crt"))
	leaf, inter := issueAndVerify(t, ca)
	assertMLDSA65(t, root)
	assertMLDSA65(t, inter)
	assertMLDSA65(t, leaf)
	assert.Equal(t, "ML-DSA-65", ca.RootKeyAlgorithm())
	assert.Regexp(t, `^Gordon Internal CA - \d{4} ML-DSA Root$`, root.Subject.CommonName)
	assert.Equal(t, "Gordon Internal CA - ML-DSA Intermediate", inter.Subject.CommonName)
	assert.Equal(t, x509.KeyUsageDigitalSignature, leaf.KeyUsage)

	for _, name := range []string{"root.key", "intermediate.key"} {
		data, err := os.ReadFile(filepath.Join(dir, "pki", name))
		require.NoError(t, err)
		block, _ := pem.Decode(data)
		require.NotNil(t, block)
		assert.Equal(t, "PRIVATE KEY", block.Type)
	}
}

func TestNewCA_FreshInstallUsesMLDSA65(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	assertMLDSAHierarchy(t, dir, ca)

	reloaded, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	assert.Equal(t, ca.RootFingerprint(), reloaded.RootFingerprint())
	assertMLDSAHierarchy(t, dir, reloaded)
}

func TestNewCA_ExistingP256RootStaysP256(t *testing.T) {
	dir := t.TempDir()
	root := writeCA(t, dir, "root", p256Key(t), nil, nil)
	keyBefore, err := os.ReadFile(filepath.Join(dir, "pki", "root.key"))
	require.NoError(t, err)

	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	assert.Equal(t, pki.CertFingerprint(root), ca.RootFingerprint())
	assert.Equal(t, "ECDSA P-256", ca.RootKeyAlgorithm())

	leaf, inter := issueAndVerify(t, ca)
	assertP256(t, inter)
	assertP256(t, leaf)

	require.NoError(t, ca.RenewIntermediate())
	reloaded, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	leaf, inter = issueAndVerify(t, reloaded)
	assertP256(t, inter)
	assertP256(t, leaf)

	keyAfter, err := os.ReadFile(filepath.Join(dir, "pki", "root.key"))
	require.NoError(t, err)
	assert.Equal(t, keyBefore, keyAfter)
}

func TestRotateRoot_FromP256(t *testing.T) {
	dir := t.TempDir()
	writeCA(t, dir, "root", p256Key(t), nil, nil)
	old, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)

	names := []string{"root.crt", "root.key", "intermediate.crt", "intermediate.key"}
	before := map[string][]byte{}
	for _, name := range names {
		before[name], err = os.ReadFile(filepath.Join(dir, "pki", name))
		require.NoError(t, err)
	}

	rotated, backupDir, err := pki.RotateRoot(dir, testLogger())
	require.NoError(t, err)
	assert.NotEqual(t, old.RootFingerprint(), rotated.RootFingerprint())
	assertMLDSAHierarchy(t, dir, rotated)

	backups, err := filepath.Glob(filepath.Join(dir, "pki", "backup-*"))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	assert.Equal(t, backups[0], backupDir)
	info, err := os.Stat(backups[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
	for _, name := range names {
		path := filepath.Join(backups[0], name)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before[name], data, name)
		if filepath.Ext(name) == ".key" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), name)
		}
	}

	reloaded, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	assert.Equal(t, rotated.RootFingerprint(), reloaded.RootFingerprint())

	// A second rotation works from an ML-DSA root and keeps the first backup.
	again, _, err := pki.RotateRoot(dir, testLogger())
	require.NoError(t, err)
	assert.NotEqual(t, rotated.RootFingerprint(), again.RootFingerprint())
	backups, err = filepath.Glob(filepath.Join(dir, "pki", "backup-*"))
	require.NoError(t, err)
	assert.Len(t, backups, 2)
}

func TestRotateRoot_WithoutRoot(t *testing.T) {
	dir := t.TempDir()
	_, _, err := pki.RotateRoot(dir, testLogger())
	require.ErrorContains(t, err, "nothing to rotate")
	require.ErrorContains(t, pki.CheckRotate(dir), "nothing to rotate")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// snapshot returns the content of every entry of dir; directories map to "dir".
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	files := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() {
			files[entry.Name()] = "dir"
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = string(data)
	}
	return files
}

func TestRotateRoot_IncompleteRoot(t *testing.T) {
	for _, missing := range []string{"root.crt", "root.key"} {
		t.Run(missing, func(t *testing.T) {
			dir := t.TempDir()
			_, err := pki.NewCA(dir, testLogger())
			require.NoError(t, err)
			pkiPath := filepath.Join(dir, "pki")
			require.NoError(t, os.Remove(filepath.Join(pkiPath, missing)))
			before := snapshot(t, pkiPath)

			_, _, err = pki.RotateRoot(dir, testLogger())
			require.ErrorContains(t, err, "incomplete root CA")
			require.ErrorContains(t, err, missing)
			require.ErrorContains(t, pki.CheckRotate(dir), "incomplete root CA")
			assert.Equal(t, before, snapshot(t, pkiPath))
		})
	}
}

func TestRotateRoot_RefusesSymlinkedKey(t *testing.T) {
	dir := t.TempDir()
	_, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	pkiPath := filepath.Join(dir, "pki")
	target := filepath.Join(t.TempDir(), "root.key")
	require.NoError(t, os.Rename(filepath.Join(pkiPath, "root.key"), target))
	require.NoError(t, os.Symlink(target, filepath.Join(pkiPath, "root.key")))
	before := snapshot(t, pkiPath)

	_, _, err = pki.RotateRoot(dir, testLogger())
	require.ErrorContains(t, err, "not a regular file")
	require.ErrorContains(t, pki.CheckRotate(dir), "not a regular file")
	assert.Equal(t, before, snapshot(t, pkiPath))
}

func TestCheckRotate_WritesNothing(t *testing.T) {
	dir := t.TempDir()
	_, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	before := snapshot(t, filepath.Join(dir, "pki"))

	require.NoError(t, pki.CheckRotate(dir))
	assert.Equal(t, before, snapshot(t, filepath.Join(dir, "pki")))
}

func TestRotateRoot_BackupFailureLeavesFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	pkiPath := filepath.Join(dir, "pki")
	// A directory in place of a file makes the backup read fail.
	interPath := filepath.Join(pkiPath, "intermediate.crt")
	require.NoError(t, os.Remove(interPath))
	require.NoError(t, os.Mkdir(interPath, 0700))
	before := snapshot(t, pkiPath)

	_, _, err = pki.RotateRoot(dir, testLogger())
	require.ErrorContains(t, err, "back up current CA")

	after := snapshot(t, pkiPath)
	delete(after, ".lock")
	// Equality also proves that no backup directory is left.
	assert.Equal(t, before, after)
}

func TestReadRoot(t *testing.T) {
	dir := t.TempDir()
	_, err := pki.ReadRoot(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "start Gordon first")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)

	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	pkiPath := filepath.Join(dir, "pki")
	// No private key is needed.
	require.NoError(t, os.Remove(filepath.Join(pkiPath, "root.key")))
	require.NoError(t, os.Remove(filepath.Join(pkiPath, "intermediate.key")))
	before := snapshot(t, pkiPath)

	info, err := pki.ReadRoot(dir)
	require.NoError(t, err)
	assert.Equal(t, ca.RootCertificate(), info.PEM)
	assert.Equal(t, ca.RootCertificateDER(), info.Certificate.Raw)
	assert.True(t, ca.IntermediateExpiresAt().Equal(info.IntermediateExpiresAt))
	assert.Equal(t, before, snapshot(t, pkiPath))

	interPath := filepath.Join(pkiPath, "intermediate.crt")
	require.NoError(t, os.WriteFile(interPath, []byte("junk"), 0644))
	info, err = pki.ReadRoot(dir)
	require.NoError(t, err)
	assert.True(t, info.IntermediateExpiresAt.IsZero())

	require.NoError(t, os.Remove(interPath))
	info, err = pki.ReadRoot(dir)
	require.NoError(t, err)
	assert.True(t, info.IntermediateExpiresAt.IsZero())
	assert.NoFileExists(t, interPath)
}

func TestExistingP256Root_TLSHandshake(t *testing.T) {
	dir := t.TempDir()
	writeCA(t, dir, "root", p256Key(t), nil, nil)
	ca, err := pki.NewCA(dir, testLogger())
	require.NoError(t, err)
	cert, err := ca.IssueCertificate("test.example.com")
	require.NoError(t, err)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca.RootCertificate()))

	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{*cert},
			})
			require.NoError(t, err)
			defer ln.Close()

			served := make(chan error, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					served <- err
					return
				}
				defer conn.Close()
				served <- conn.(*tls.Conn).Handshake()
			}()

			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), &tls.Config{
				MinVersion: version,
				MaxVersion: version,
				RootCAs:    roots,
				ServerName: "test.example.com",
			})
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, <-served)
			assert.Equal(t, version, conn.ConnectionState().Version)
			assertP256(t, conn.ConnectionState().PeerCertificates[0])
		})
	}
}

func TestNewCA_RegeneratesMismatchedIntermediate(t *testing.T) {
	mldsaKey := func(t *testing.T) crypto.Signer {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		require.NoError(t, err)
		return key
	}
	tests := []struct {
		name string
		// plant overwrites the intermediate of a CA rooted at root/rootKey.
		plant func(t *testing.T, dir string, root *x509.Certificate, rootKey crypto.Signer)
	}{
		{"other algorithm, signed by root", func(t *testing.T, dir string, root *x509.Certificate, rootKey crypto.Signer) {
			writeCA(t, dir, "intermediate", p256Key(t), root, rootKey)
		}},
		{"same algorithm, other signer", func(t *testing.T, dir string, _ *x509.Certificate, _ crypto.Signer) {
			otherKey := mldsaKey(t)
			other := writeCA(t, t.TempDir(), "root", otherKey, nil, nil)
			writeCA(t, dir, "intermediate", mldsaKey(t), other, otherKey)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			rootKey := mldsaKey(t)
			root := writeCA(t, dir, "root", rootKey, nil, nil)
			tt.plant(t, dir, root, rootKey)
			planted := readCert(t, filepath.Join(dir, "pki", "intermediate.crt"))

			ca, err := pki.NewCA(dir, testLogger())
			require.NoError(t, err)
			_, inter := issueAndVerify(t, ca)
			assert.NotEqual(t, planted.Raw, inter.Raw)
			assertMLDSA65(t, inter)
		})
	}
}

func TestNewCA_RefusesUnsupportedRootKey(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	writeCA(t, dir, "root", key, nil, nil)

	_, err = pki.NewCA(dir, testLogger())
	require.ErrorContains(t, err, "unsupported key type")
}
