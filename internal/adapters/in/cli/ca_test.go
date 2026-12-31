package cli

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/dto"
	"github.com/bnema/gordon/internal/adapters/in/cli/mocks"
	pkiadapter "github.com/bnema/gordon/internal/adapters/out/pki"
)

// The trust store of the machine running the tests must never change: every
// test starts from stubs that fail.
func init() {
	refuse := func(*x509.Certificate) error { return errors.New("trust store access in a test") }
	caInstallRoot, caUninstallRoot = refuse, refuse
}

// testSelfSigned returns a self-signed certificate for key as PEM.
func testSelfSigned(t *testing.T, key crypto.Signer, cn string, isCA bool, notAfter time.Time) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: notAfter,
		IsCA: isCA, BasicConstraintsValid: true,
	}
	if isCA {
		tmpl.KeyUsage, tmpl.MaxPathLen = x509.KeyUsageCertSign, 1
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func testP256Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

func testFingerprint(t *testing.T, certPEM []byte) string {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return pkiadapter.CertFingerprint(cert)
}

func testCertPEM(t *testing.T, isCA bool) (pemStr, fingerprint string) {
	t.Helper()
	certPEM := testSelfSigned(t, testP256Key(t), "Remote Root", isCA, time.Now().Add(time.Hour))
	return string(certPEM), testFingerprint(t, certPEM)
}

func testRootPEM(t *testing.T) string {
	t.Helper()
	p, _ := testCertPEM(t, true)
	return p
}

// stubCARemote swaps the package-level caResolveRemote. Tests using it must
// not run in parallel.
func stubCARemote(t *testing.T, cp ControlPlane) {
	t.Helper()
	prev := caResolveRemote
	caResolveRemote = func() (ControlPlane, error) { return cp, nil }
	t.Cleanup(func() { caResolveRemote = prev })
}

func TestCAExportRemoteUsesControlPlane(t *testing.T) {
	rootPEM := testRootPEM(t)
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: rootPEM, RootCN: "Remote Root"}, nil).Once()
	stubCARemote(t, cp)

	cmd := newCAExportCmd()
	var buf, errBuf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&errBuf)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))

	assert.Equal(t, rootPEM, buf.String(), "stdout carries only the PEM")
	assert.Contains(t, errBuf.String(), "fingerprint", "stderr asks to verify the fingerprint out of band")
	assert.Contains(t, errBuf.String(), "gordon ca info")
}

func TestCAExportRemoteWritesFile(t *testing.T) {
	rootPEM := testRootPEM(t)
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: rootPEM}, nil).Once()
	stubCARemote(t, cp)

	outPath := filepath.Join(t.TempDir(), "sub", "ca.pem")
	cmd := newCAExportCmd()
	require.NoError(t, cmd.Flags().Set("out", outPath))
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))

	data, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, rootPEM, string(data))
}

func TestCAInfoRemoteUsesControlPlane(t *testing.T) {
	expiry := time.Now().Add(48 * time.Hour).UTC()
	rootPEM, fp := testCertPEM(t, true)
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{
		RootPEM: rootPEM, RootCN: "ignored", Fingerprint: fp, IntermediateExpiry: expiry,
	}, nil).Once()
	stubCARemote(t, cp)

	cmd := newCAInfoCmd()
	require.NoError(t, cmd.Flags().Set("json", "true"))
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))

	assert.Contains(t, buf.String(), `"root_cn": "Remote Root"`)
	assert.Contains(t, buf.String(), `"key_algorithm": "ECDSA P-256"`)
	assert.Contains(t, buf.String(), `"fingerprint": "SHA256:`+fp+`"`)
}

func TestCAInfoRemoteText(t *testing.T) {
	rootPEM, fp := testCertPEM(t, true)
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{
		RootPEM: rootPEM, Fingerprint: fp, IntermediateExpiry: time.Now().Add(time.Hour),
	}, nil).Once()
	stubCARemote(t, cp)

	cmd := newCAInfoCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))

	assert.Contains(t, buf.String(), "Remote Root")
	assert.Contains(t, buf.String(), "Key algorithm: ECDSA P-256")
	assert.Contains(t, buf.String(), "SHA256:"+fp)
}

func TestCARemoteErrorIsWrapped(t *testing.T) {
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(nil, errors.New("internal TLS is disabled on this server")).Once()
	stubCARemote(t, cp)

	cmd := newCAInfoCmd()
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get CA from remote")
	assert.Contains(t, err.Error(), "internal TLS is disabled on this server")
}

func TestCAInstallRejectsRemote(t *testing.T) {
	// No GetCA expectation: the mock fails the test if the remote is contacted.
	stubCARemote(t, mocks.NewMockControlPlane(t))

	for _, uninstall := range []bool{false, true} {
		cmd := newCAInstallCmd()
		if uninstall {
			require.NoError(t, cmd.Flags().Set("uninstall", "true"))
		}
		cmd.SetContext(context.Background())
		err := cmd.RunE(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ca install only works on the Gordon host")
		assert.Contains(t, err.Error(), "gordon ca export --remote <name> --out gordon-ca.pem")
	}
}

// Go's PEM decoder skips blocks other TLS libraries accept. The exported file
// must hold only the certificate whose fingerprint the user verifies.
func TestCARemoteNeverExportsUnparsedPEM(t *testing.T) {
	goodPEM, fp := testCertPEM(t, true)
	second := testRootPEM(t)
	dashed := strings.Replace(second, "-----END", "-\n-----END", 1)
	firstLine := strings.Index(second, "\n") + 65
	verticalTab := second[:firstLine] + "\v" + second[firstLine:]
	for name, extra := range map[string]string{"dash line": dashed, "vertical tab": verticalTab, "text": "trailing text\n"} {
		t.Run(name, func(t *testing.T) {
			cp := mocks.NewMockControlPlane(t)
			cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: goodPEM + extra, Fingerprint: fp}, nil).Once()
			_, err := fetchRemoteCADetails(context.Background(), cp)
			require.ErrorContains(t, err, "unexpected data")
		})
		t.Run(name+" before", func(t *testing.T) {
			cp := mocks.NewMockControlPlane(t)
			cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: extra + goodPEM, Fingerprint: fp}, nil).Once()
			_, err := fetchRemoteCADetails(context.Background(), cp)
			require.ErrorContains(t, err, "unexpected data")
		})
	}
}

func TestCARemoteRejectsInvalidRoot(t *testing.T) {
	nonCAPEM, nonCAFP := testCertPEM(t, false)
	goodPEM, _ := testCertPEM(t, true)
	twoPEM := goodPEM + goodPEM

	tests := []struct {
		name    string
		resp    dto.CAResponse
		wantErr string
	}{
		{name: "invalid pem", resp: dto.CAResponse{RootPEM: "not a pem"}, wantErr: "no CERTIFICATE PEM block"},
		{name: "garbage der", resp: dto.CAResponse{RootPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}))}, wantErr: "parse certificate"},
		{name: "wrong block type", resp: dto.CAResponse{RootPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}))}, wantErr: "no CERTIFICATE PEM block"},
		{name: "multiple certs", resp: dto.CAResponse{RootPEM: twoPEM}, wantErr: "exactly one certificate"},
		{name: "not a CA", resp: dto.CAResponse{RootPEM: nonCAPEM, Fingerprint: nonCAFP}, wantErr: "not a CA"},
		{name: "fingerprint mismatch", resp: dto.CAResponse{RootPEM: goodPEM, Fingerprint: "AA:BB"}, wantErr: "does not match"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := tt.resp
			cp := mocks.NewMockControlPlane(t)
			cp.EXPECT().GetCA(context.Background()).Return(&resp, nil).Once()

			_, err := fetchRemoteCADetails(context.Background(), cp)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid root CA")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCARemoteRejectsNotSelfSigned(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Issuer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	// Subject claims CA, but it is signed by a different key than its own.
	subTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Sub"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, subTmpl, caTmpl, &otherKey.PublicKey, caKey)
	require.NoError(t, err)

	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{
		RootPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}, nil).Once()

	_, err = fetchRemoteCADetails(context.Background(), cp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not validly self-signed")
}

func TestCARemoteComputesFingerprintAndCNLocally(t *testing.T) {
	rootPEM, fp := testCertPEM(t, true)
	cp := mocks.NewMockControlPlane(t)
	// Server omits fingerprint and CN; both are derived from the certificate.
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: rootPEM}, nil).Once()

	details, err := fetchRemoteCADetails(context.Background(), cp)
	require.NoError(t, err)
	assert.Equal(t, "Remote Root", details.rootCN)
	assert.Equal(t, fp, details.fingerprint)
}

func TestCALocalErrorMentionsConfigAndRemote(t *testing.T) {
	stubCARemote(t, nil)

	cfg := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(cfg, []byte("[server]\nport = 8088\n"), 0600))
	// cliConfigPath is a package var: this test must not run in parallel.
	prev := cliConfigPath
	cliConfigPath = cfg
	t.Cleanup(func() { cliConfigPath = prev })

	cmd := newCAExportCmd()
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "internal TLS is disabled")
	assert.Contains(t, err.Error(), cfg)
	assert.Contains(t, err.Error(), "--remote")
}

func TestErrLocalInternalTLSDisabledWithoutConfigFile(t *testing.T) {
	err := errLocalInternalTLSDisabled("", true)
	assert.Contains(t, err.Error(), "no local server config file was found")
	assert.Contains(t, err.Error(), "--remote")

	// install is local-only, so it must not suggest --remote.
	assert.NotContains(t, errLocalInternalTLSDisabled("", false).Error(), "--remote")
}

// localConfig configures a local Gordon with internal TLS and returns its data
// directory, which is not created. It swaps package vars: no t.Parallel.
func localConfig(t *testing.T) string {
	t.Helper()
	stubCARemote(t, nil)
	t.Setenv("GORDON_SERVER_DATA_DIR", "")

	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf(
		"[server]\ndata_dir = %q\n\n[entrypoints.edge]\nprotocol = \"smart_tcp\"\n", dataDir)), 0600))
	prev := cliConfigPath
	cliConfigPath = cfg
	t.Cleanup(func() { cliConfigPath = prev })
	return dataDir
}

// writeP256Root stores a P-256 root CA in dataDir and returns its certificate.
func writeP256Root(t *testing.T, dataDir string) []byte {
	t.Helper()
	pkiPath := filepath.Join(dataDir, "pki")
	require.NoError(t, os.MkdirAll(pkiPath, 0700))

	key := testP256Key(t)
	certPEM := testSelfSigned(t, key, "Old Root", true, time.Now().Add(24*time.Hour))
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pkiPath, "root.crt"), certPEM, 0644))
	require.NoError(t, os.WriteFile(filepath.Join(pkiPath, "root.key"),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	return certPEM
}

// localCA configures a local Gordon whose data dir holds a P-256 root.
func localCA(t *testing.T) string {
	t.Helper()
	dataDir := localConfig(t)
	writeP256Root(t, dataDir)
	return dataDir
}

// runCA executes `gordon ca <args>` with "y" waiting on a non-terminal stdin.
func runCA(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newCACmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err = cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func pkiSnapshot(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "pki"))
	require.NoError(t, err)
	files := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() {
			files[entry.Name()] = "dir"
			continue
		}
		data, err := os.ReadFile(filepath.Join(dataDir, "pki", entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = string(data)
	}
	return files
}

func TestCARotateRejectsRemote(t *testing.T) {
	dataDir := localCA(t)
	before := pkiSnapshot(t, dataDir)
	stubCARemote(t, mocks.NewMockControlPlane(t))

	_, _, err := runCA(t, "rotate", "--yes")
	require.ErrorIs(t, err, errCARotateRemote)
	assert.Equal(t, before, pkiSnapshot(t, dataDir))
}

func TestCARotateRejectsArguments(t *testing.T) {
	dataDir := localCA(t)
	before := pkiSnapshot(t, dataDir)

	_, _, err := runCA(t, "rotate", "extra", "--yes")
	require.ErrorContains(t, err, "unknown command")
	assert.Equal(t, before, pkiSnapshot(t, dataDir))
}

func TestCARotateWithoutConfirmationChangesNothing(t *testing.T) {
	dataDir := localCA(t)
	before := pkiSnapshot(t, dataDir)

	// Piped input is not a terminal, so its "y" must not confirm.
	_, stderr, err := runCA(t, "rotate")
	require.ErrorContains(t, err, "rerun with --yes")
	assert.Contains(t, stderr, "Data directory: "+dataDir+"\n")
	assert.Contains(t, stderr, `sudo env HOME="$HOME" "$(command -v gordon)" ca install --uninstall`+"\n")
	for _, line := range strings.Split(stderr, "\n") {
		assert.Equal(t, strings.TrimRight(line, " "), line, "no trailing padding")
	}

	stdout, stderr, err := runCA(t, "rotate", "--json")
	require.ErrorContains(t, err, "rerun with --yes")
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)

	assert.Equal(t, before, pkiSnapshot(t, dataDir))
}

func TestCARotatePreflightPrecedesConfirmation(t *testing.T) {
	dataDir := localCA(t)
	require.NoError(t, os.Remove(filepath.Join(dataDir, "pki", "root.key")))
	before := pkiSnapshot(t, dataDir)

	stdout, stderr, err := runCA(t, "rotate")
	require.ErrorContains(t, err, "incomplete root CA")
	assert.Empty(t, stdout)
	assert.Empty(t, stderr, "no warning or prompt before a refusal")
	assert.Equal(t, before, pkiSnapshot(t, dataDir))
}

func TestConfirmCARotateInteractive(t *testing.T) {
	opts := caRotateOptions{Interactive: true}
	var errOut bytes.Buffer

	require.NoError(t, confirmCARotate(context.Background(), strings.NewReader("y\n"), &errOut, "/data", opts))
	assert.Contains(t, errOut.String(), "TLS 1.3")
	assert.Contains(t, errOut.String(), "Continue? [y/N] ")
	for _, answer := range []string{"n\n", "\n", ""} {
		err := confirmCARotate(context.Background(), strings.NewReader(answer), &errOut, "/data", opts)
		require.ErrorContains(t, err, "rotation cancelled")
	}
}

func TestCARotate(t *testing.T) {
	dataDir := localCA(t)
	info, _, err := runCA(t, "info")
	require.NoError(t, err)
	assert.Contains(t, info, "Key algorithm: ECDSA P-256")
	old, err := loadLocalCADetails(dataDir)
	require.NoError(t, err)

	stdout, _, err := runCA(t, "rotate", "--yes")
	require.NoError(t, err)

	rotated, err := loadLocalCADetails(dataDir)
	require.NoError(t, err)
	assert.NotEqual(t, old.fingerprint, rotated.fingerprint)
	backups, err := filepath.Glob(filepath.Join(dataDir, "pki", "backup-*"))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	assert.Contains(t, stdout, rotated.rootCN)
	assert.Contains(t, stdout, "Key algorithm: ML-DSA-65")
	assert.Contains(t, stdout, "SHA256:"+rotated.fingerprint)
	assert.Contains(t, stdout, backups[0])

	info, _, err = runCA(t, "info", "--json")
	require.NoError(t, err)
	assert.Contains(t, info, `"key_algorithm": "ML-DSA-65"`)
}

func TestCARotateJSON(t *testing.T) {
	dataDir := localCA(t)

	stdout, _, err := runCA(t, "rotate", "--yes", "--json")
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	rotated, err := loadLocalCADetails(dataDir)
	require.NoError(t, err)
	backups, err := filepath.Glob(filepath.Join(dataDir, "pki", "backup-*"))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	assert.Equal(t, map[string]any{
		"root_cn":          rotated.rootCN,
		"key_algorithm":    "ML-DSA-65",
		"fingerprint":      "SHA256:" + rotated.fingerprint,
		"backup_dir":       backups[0],
		"restart_required": true,
	}, got)
}

func TestCAHonoursDataDirEnv(t *testing.T) {
	configured := localCA(t)
	before := pkiSnapshot(t, configured)
	override := t.TempDir()
	fp := testFingerprint(t, writeP256Root(t, override))
	t.Setenv("GORDON_SERVER_DATA_DIR", override)

	info, _, err := runCA(t, "info")
	require.NoError(t, err)
	assert.Contains(t, info, fp)

	stdout, _, err := runCA(t, "rotate", "--yes")
	require.NoError(t, err)
	assert.Contains(t, stdout, filepath.Join(override, "pki", "backup-"))
	assert.Equal(t, before, pkiSnapshot(t, configured))
}

// stubTrustStore records the certificates passed to the trust store.
func stubTrustStore(t *testing.T) (installed, uninstalled *[]string) {
	t.Helper()
	installed, uninstalled = new([]string), new([]string)
	prevInstall, prevUninstall := caInstallRoot, caUninstallRoot
	record := func(calls *[]string) func(*x509.Certificate) error {
		return func(cert *x509.Certificate) error {
			*calls = append(*calls, pkiadapter.CertFingerprint(cert))
			return nil
		}
	}
	caInstallRoot, caUninstallRoot = record(installed), record(uninstalled)
	t.Cleanup(func() { caInstallRoot, caUninstallRoot = prevInstall, prevUninstall })
	return installed, uninstalled
}

func TestCAReadCommandsWriteNothing(t *testing.T) {
	tests := []struct {
		name         string
		intermediate func(t *testing.T) []byte // nil: no intermediate
		wantText     string
		wantExpiry   bool
	}{
		{name: "missing intermediate", wantText: "expiry unavailable"},
		{name: "expired intermediate", wantText: "expired on ", wantExpiry: true,
			intermediate: func(t *testing.T) []byte {
				return testSelfSigned(t, testP256Key(t), "Inter", true, time.Now().Add(-time.Hour))
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := localConfig(t)
			fp := testFingerprint(t, writeP256Root(t, dataDir))
			if tt.intermediate != nil {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "pki", "intermediate.crt"), tt.intermediate(t), 0644))
			}
			installed, uninstalled := stubTrustStore(t)
			before := pkiSnapshot(t, dataDir)

			text, _, err := runCA(t, "info")
			require.NoError(t, err)
			assert.Contains(t, text, tt.wantText)

			raw, _, err := runCA(t, "info", "--json")
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &got))
			require.Contains(t, got, "intermediate_expiry")
			require.Contains(t, got, "intermediate_ttl")
			assert.Equal(t, tt.wantExpiry, got["intermediate_expiry"] != "")
			assert.Equal(t, tt.wantExpiry, got["intermediate_ttl"] != "")

			exported, _, err := runCA(t, "export")
			require.NoError(t, err)
			assert.Equal(t, before["root.crt"], exported)
			_, _, err = runCA(t, "export", "--out", filepath.Join(t.TempDir(), "ca.pem"))
			require.NoError(t, err)

			_, _, err = runCA(t, "install")
			require.NoError(t, err)
			_, _, err = runCA(t, "install", "--uninstall")
			require.NoError(t, err)
			assert.Equal(t, []string{fp}, *installed)
			assert.Equal(t, []string{fp}, *uninstalled)

			assert.Equal(t, before, pkiSnapshot(t, dataDir))
		})
	}
}

func TestCAReadCommandsWithoutCA(t *testing.T) {
	dataDir := localConfig(t)
	installed, uninstalled := stubTrustStore(t)

	for _, args := range [][]string{{"info"}, {"export"}, {"install"}, {"install", "--uninstall"}} {
		_, _, err := runCA(t, args...)
		require.ErrorContains(t, err, "start Gordon first", args)
	}
	assert.Empty(t, *installed)
	assert.Empty(t, *uninstalled)
	assert.NoDirExists(t, dataDir)
}

func TestCARemoteMLDSARoot(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	rootPEM := testSelfSigned(t, key, "PQ Root", true, time.Now().Add(time.Hour))
	fp := testFingerprint(t, rootPEM)
	cp := mocks.NewMockControlPlane(t)
	cp.EXPECT().GetCA(context.Background()).Return(&dto.CAResponse{RootPEM: string(rootPEM), Fingerprint: fp}, nil).Twice()
	stubCARemote(t, cp)

	info, _, err := runCA(t, "info")
	require.NoError(t, err)
	assert.Contains(t, info, "Key algorithm: ML-DSA-65")
	assert.Contains(t, info, "SHA256:"+fp)
	assert.Contains(t, info, "expiry unavailable")

	exported, _, err := runCA(t, "export")
	require.NoError(t, err)
	assert.Equal(t, string(rootPEM), exported)
}
