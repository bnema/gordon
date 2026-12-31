package cli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	pkiadapter "github.com/bnema/gordon/internal/adapters/out/pki"
)

func newCACmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ca",
		Short: "Manage Gordon's internal Certificate Authority",
	}

	cmd.PersistentFlags().StringVarP(&cliConfigPath, "config", "c", cliConfigPath, "Path to the local server config file")

	cmd.AddCommand(newCAExportCmd())
	cmd.AddCommand(newCAInstallCmd())
	cmd.AddCommand(newCAInfoCmd())
	cmd.AddCommand(newCARotateCmd())

	return cmd
}

// caResolveRemote allows tests to override remote control-plane resolution.
// Tests that swap it must not run in parallel. It returns a nil ControlPlane when no remote is targeted.
var caResolveRemote = func() (ControlPlane, error) {
	client, isRemote, err := GetRemoteClient()
	if err != nil || !isRemote {
		return nil, err
	}
	return client, nil
}

// caInstallRoot and caUninstallRoot allow tests to replace the system trust
// store operations.
var (
	caInstallRoot   = pkiadapter.InstallRoot
	caUninstallRoot = pkiadapter.UninstallRoot
)

// caDetails is the CA data the ca commands operate on, whether it was read
// from the local data directory or fetched from a remote Gordon.
type caDetails struct {
	rootPEM            []byte
	rootCN             string
	keyAlgorithm       string
	fingerprint        string
	intermediateExpiry time.Time
	// remote is true when the CA was fetched over the network.
	remote bool
}

func newCAExportCmd() *cobra.Command {
	var outPath string

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export the root CA certificate",
		Long:  "Export Gordon's root CA certificate in PEM format for manual trust installation. When a remote is targeted (--remote, GORDON_REMOTE, or the active remote), the certificate is fetched from that Gordon.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			details, err := loadCADetails(cmd.Context())
			if err != nil {
				return err
			}
			if details.remote {
				// The checks prove a well-formed CA, not its origin: over an
				// insecure or plain-http remote the response can be swapped.
				if err := cliWriteLine(cmd.ErrOrStderr(), cliRenderWarning(fmt.Sprintf(
					"Before trusting this CA, check that fingerprint %s matches `gordon ca info` on the Gordon host", details.fingerprint))); err != nil {
					return err
				}
			}
			return runCAExport(cmd.OutOrStdout(), details, outPath)
		},
	}

	cmd.Flags().StringVar(&outPath, "out", "", "Write certificate to file instead of stdout")

	return cmd
}

func newCAInstallCmd() *cobra.Command {
	var (
		uninstall bool
		jsonOut   bool
	)

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install/uninstall the root CA in the system trust store",
		Long:  "Install Gordon's root CA certificate into the system, Firefox, and Java trust stores. Requires running as root on the Gordon host.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := rejectRemoteCA(errCAInstallRemote); err != nil {
				return err
			}
			dataDir, err := resolveCADataDir(false)
			if err != nil {
				return err
			}
			return runCAInstall(cmd.OutOrStdout(), cmd.ErrOrStderr(), dataDir, uninstall, jsonOut)
		},
	}

	cmd.Flags().BoolVar(&uninstall, "uninstall", false, "Remove from trust stores instead of installing")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")

	return cmd
}

// rejectRemoteCA returns refusal while a remote is targeted, for the commands
// that only work on the Gordon host. For install/uninstall, trusting a
// network-fetched root is unsafe (insecure or plain-http remotes), sudo drops
// the user's remotes config, and uninstall would depend on the remote still
// being reachable. Rotation rewrites the key files of this host.
func rejectRemoteCA(refusal error) error {
	cp, err := caResolveRemote()
	if err != nil {
		return err
	}
	if cp != nil {
		return refusal
	}
	return nil
}

var errCAInstallRemote = errors.New("ca install only works on the Gordon host; from another machine run " +
	"`gordon ca export --remote <name> --out gordon-ca.pem` and install that file with your OS trust tools")

var errCARotateRemote = errors.New("ca rotate only works on the Gordon host; " +
	"run it there without targeting a remote")

// caRotateOptions carries the `ca rotate` flags. Interactive reports whether
// stdin is a terminal that may answer the confirmation.
type caRotateOptions struct {
	Yes         bool
	JSON        bool
	Interactive bool
}

func newCARotateCmd() *cobra.Command {
	var opts caRotateOptions

	cmd := &cobra.Command{
		Use:   "rotate",
		Short: "Replace the root CA with a new ML-DSA-65 root",
		Long: `Replace Gordon's root and intermediate CA with new ML-DSA-65 certificates.
The current files are backed up first. Run it on the Gordon host, as the user
that owns the CA key files, then restart Gordon.

It asks for confirmation. Without a terminal, or with --json, it refuses unless
--yes is given.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := rejectRemoteCA(errCARotateRemote); err != nil {
				return err
			}
			dataDir, err := resolveCADataDir(false)
			if err != nil {
				return err
			}
			// Refuse before asking the user to confirm.
			if err := pkiadapter.CheckRotate(dataDir); err != nil {
				return fmt.Errorf("cannot rotate CA in %s: %w", dataDir, err)
			}
			opts.Interactive = readerIsTerminal(cmd.InOrStdin())
			if err := confirmCARotate(cmd.Context(), cmd.InOrStdin(), cmd.ErrOrStderr(), dataDir, opts); err != nil {
				return err
			}
			return runCARotate(cmd.OutOrStdout(), dataDir, opts.JSON)
		},
	}

	cmd.Flags().BoolVar(&opts.Yes, "yes", false, "Rotate without asking for confirmation")
	cmd.Flags().BoolVar(&opts.JSON, "json", false, "Output as JSON (requires --yes)")

	return cmd
}

const (
	caRotateWarning = "Rotating replaces the root CA of this Gordon host."
	caRotateDetails = `  Data directory: %s
  - Every device that trusts the current root must install the new one.
  - ML-DSA certificates need TLS 1.3 and clients that support ML-DSA.
  - If the current root was installed on this host with "gordon ca install",
    remove it from the trust stores BEFORE rotating, because afterwards that
    command only knows the new root:
      sudo env HOME="$HOME" "$(command -v gordon)" ca install --uninstall
`
)

// confirmCARotate returns nil only when the rotation is confirmed.
func confirmCARotate(ctx context.Context, in io.Reader, errOut io.Writer, dataDir string, opts caRotateOptions) error {
	if opts.Yes {
		return nil
	}
	if opts.JSON {
		return errors.New("rotation refused: --json never prompts, rerun with --yes to confirm")
	}
	if err := cliWriteLine(errOut, cliRenderWarning(caRotateWarning)); err != nil {
		return err
	}
	// Unstyled: styling a block pads its lines with trailing spaces.
	if err := cliWritef(errOut, caRotateDetails, dataDir); err != nil {
		return err
	}
	if !opts.Interactive {
		return errors.New("rotation refused: no terminal to confirm on, rerun with --yes")
	}
	confirmed, err := promptYesNo(ctx, in, errOut, "Continue? [y/N] ")
	if err != nil {
		return err
	}
	if !confirmed {
		return errors.New("rotation cancelled: the CA is unchanged")
	}
	return nil
}

func runCARotate(out io.Writer, dataDir string, jsonOut bool) error {
	ca, backupDir, err := pkiadapter.RotateRoot(dataDir, cliLogger())
	if err != nil {
		return fmt.Errorf("failed to rotate CA in %s: %w", dataDir, err)
	}
	fingerprint := "SHA256:" + ca.RootFingerprint()

	if jsonOut {
		return writeJSON(out, map[string]any{
			"root_cn":          ca.RootCommonName(),
			"key_algorithm":    ca.RootKeyAlgorithm(),
			"fingerprint":      fingerprint,
			"backup_dir":       backupDir,
			"restart_required": true,
		})
	}

	for _, line := range []string{
		cliRenderSuccess("Root CA rotated"),
		cliRenderMeta("Root CA:", ca.RootCommonName()),
		cliRenderMeta("Key algorithm:", ca.RootKeyAlgorithm()),
		cliRenderMeta("Fingerprint:", fingerprint),
		cliRenderMeta("Backup:", backupDir),
		"Next steps:",
		"  1. Restart Gordon: a running server keeps the old CA in memory.",
		"  2. Install the new root on each device (export it with `gordon ca export`).",
	} {
		if err := cliWriteLine(out, line); err != nil {
			return err
		}
	}
	return nil
}

func newCAInfoCmd() *cobra.Command {
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "info",
		Short: "Show CA status information",
		RunE: func(cmd *cobra.Command, _ []string) error {
			details, err := loadCADetails(cmd.Context())
			if err != nil {
				return err
			}
			return runCAInfo(cmd.OutOrStdout(), details, jsonOut)
		},
	}

	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")

	return cmd
}

// loadCADetails reads the CA from the remote Gordon when --remote targets one,
// otherwise from the local server config and data directory.
func loadCADetails(ctx context.Context) (*caDetails, error) {
	cp, err := caResolveRemote()
	if err != nil {
		return nil, err
	}
	if cp != nil {
		return fetchRemoteCADetails(ctx, cp)
	}

	dataDir, err := resolveCADataDir(true)
	if err != nil {
		return nil, err
	}
	return loadLocalCADetails(dataDir)
}

// fetchRemoteCADetails fetches the CA from the remote and verifies it locally:
// the PEM must hold exactly one self-signed CA certificate, and the CN and
// fingerprint are computed from it rather than trusted from the response.
func fetchRemoteCADetails(ctx context.Context, cp ControlPlane) (*caDetails, error) {
	resp, err := cp.GetCA(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get CA from remote: %w", err)
	}
	if resp == nil || resp.RootPEM == "" {
		return nil, fmt.Errorf("failed to get CA from remote: empty response")
	}
	cert, err := parseRemoteRootCA([]byte(resp.RootPEM))
	if err != nil {
		return nil, fmt.Errorf("remote returned an invalid root CA: %w", err)
	}
	fingerprint := pkiadapter.CertFingerprint(cert)
	if resp.Fingerprint != "" && !strings.EqualFold(resp.Fingerprint, fingerprint) {
		return nil, fmt.Errorf("remote returned an invalid root CA: reported fingerprint %s does not match certificate fingerprint %s",
			resp.Fingerprint, fingerprint)
	}
	return &caDetails{
		// Encoded from the verified certificate, never the received text.
		rootPEM:            pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}),
		rootCN:             cert.Subject.CommonName,
		keyAlgorithm:       pkiadapter.CertKeyAlgorithm(cert),
		fingerprint:        fingerprint,
		intermediateExpiry: resp.IntermediateExpiry,
		remote:             true,
	}, nil
}

func parseRemoteRootCA(rootPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(rootPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no CERTIFICATE PEM block found")
	}
	if extra, _ := pem.Decode(rest); extra != nil {
		return nil, errors.New("expected exactly one certificate, found more")
	}
	// pem.Decode skips malformed blocks that other TLS libraries accept, so
	// anything around the one block could be a certificate Gordon cannot see.
	if len(bytes.TrimSpace(rest)) > 0 || !bytes.HasPrefix(bytes.TrimSpace(rootPEM), []byte("-----BEGIN CERTIFICATE-----")) ||
		bytes.Count(rootPEM, []byte("-----BEGIN")) != 1 {
		return nil, errors.New("unexpected data around the certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, errors.New("certificate is not a CA")
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, fmt.Errorf("certificate is not validly self-signed: %w", err)
	}
	return cert, nil
}

// resolveCADataDir returns the local data directory. remoteHint adds the
// --remote suggestion for commands that support remotes.
func resolveCADataDir(remoteHint bool) (string, error) {
	local, err := GetLocalServices(cliConfigPath)
	if err != nil {
		return "", err
	}
	if !local.HasInternalTLS() {
		return "", errLocalInternalTLSDisabled(local.GetConfigFile(), remoteHint)
	}
	return local.GetDataDir(), nil
}

func errLocalInternalTLSDisabled(configFile string, remoteHint bool) error {
	source := "no local server config file was found (searched /etc/gordon and ~/.config/gordon; use --config for another location)"
	if configFile != "" {
		source = fmt.Sprintf("local server config %s was read", configFile)
	}
	hint := ""
	if remoteHint {
		hint = "; to use the CA of a remote Gordon, pass --remote <name|url>"
	}
	return fmt.Errorf("internal TLS is disabled: %s and it has no TLS-capable entrypoint (smart_tcp or tls_mux)%s", source, hint)
}

// loadLocalCADetails reads the public part of the local CA. It never writes:
// these commands may run under sudo, and keys created by root would be
// unreadable to the Gordon service user.
func loadLocalCADetails(dataDir string) (*caDetails, error) {
	root, err := pkiadapter.ReadRoot(dataDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA from %s: %w", dataDir, err)
	}
	return &caDetails{
		rootPEM:            root.PEM,
		rootCN:             root.Certificate.Subject.CommonName,
		keyAlgorithm:       pkiadapter.CertKeyAlgorithm(root.Certificate),
		fingerprint:        pkiadapter.CertFingerprint(root.Certificate),
		intermediateExpiry: root.IntermediateExpiresAt,
	}, nil
}

func runCAExport(out io.Writer, details *caDetails, outPath string) error {
	if outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0750); err != nil {
			return fmt.Errorf("create directory for %s: %w", outPath, err)
		}
		if err := os.WriteFile(outPath, details.rootPEM, 0600); err != nil {
			return fmt.Errorf("write certificate to %s: %w", outPath, err)
		}
		return cliWriteLine(out, cliRenderSuccess(fmt.Sprintf("Root CA certificate written to %s", outPath)))
	}

	_, err := out.Write(details.rootPEM)
	return err
}

func runCAInstall(out, errOut io.Writer, dataDir string, uninstall, jsonOut bool) error {
	root, err := pkiadapter.ReadRoot(dataDir)
	if err != nil {
		return fmt.Errorf("failed to read CA from %s: %w", dataDir, err)
	}
	// Shown before the change: this certificate becomes trusted host-wide.
	if err := cliWritef(errOut, "Root CA: %q\nData directory: %s\nFingerprint: SHA256:%s\n",
		root.Certificate.Subject.CommonName, dataDir, pkiadapter.CertFingerprint(root.Certificate)); err != nil {
		return err
	}

	if uninstall {
		if err := caUninstallRoot(root.Certificate); err != nil {
			return fmt.Errorf("failed to uninstall root CA: %w", err)
		}
		if jsonOut {
			return writeJSON(out, map[string]string{"status": "uninstalled"})
		}
		return cliWriteLine(out, cliRenderSuccess("Root CA removed from system trust stores"))
	}

	if err := caInstallRoot(root.Certificate); err != nil {
		return fmt.Errorf("failed to install root CA: %w", err)
	}
	if jsonOut {
		return writeJSON(out, map[string]string{"status": "installed"})
	}
	return cliWriteLine(out, cliRenderSuccess("Root CA installed in system trust stores (system, Firefox, Java)"))
}

func runCAInfo(out io.Writer, details *caDetails, jsonOut bool) error {
	var expiry, ttl string
	intermediate := "expiry unavailable"
	if !details.intermediateExpiry.IsZero() {
		remaining := time.Until(details.intermediateExpiry).Truncate(time.Minute)
		expiry = details.intermediateExpiry.Format(time.RFC3339)
		ttl = remaining.String()
		intermediate = fmt.Sprintf("expires in %s (auto-renews)", ttl)
		if time.Until(details.intermediateExpiry) <= 0 {
			intermediate = fmt.Sprintf("expired on %s (renewed when Gordon runs)", expiry)
		}
	}

	if jsonOut {
		return writeJSON(out, map[string]any{
			"root_cn":             details.rootCN,
			"key_algorithm":       details.keyAlgorithm,
			"fingerprint":         "SHA256:" + details.fingerprint,
			"intermediate_expiry": expiry,
			"intermediate_ttl":    ttl,
		})
	}

	for _, line := range []string{
		cliRenderMeta("Root CA:", sanitizeErrorText(details.rootCN)),
		cliRenderMeta("Key algorithm:", details.keyAlgorithm),
		cliRenderMeta("Fingerprint:", "SHA256:"+details.fingerprint),
		cliRenderMeta("Intermediate:", intermediate),
	} {
		if err := cliWriteLine(out, line); err != nil {
			return err
		}
	}
	return nil
}
