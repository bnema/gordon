package pki

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"

	"github.com/smallstep/truststore"
)

// checkTrustRoot accepts only a self-signed CA whose common name is safe in a
// file name: the trust store library builds a path from it and acts on that
// path as root.
func checkTrustRoot(cert *x509.Certificate) error {
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return errors.New("certificate is not a CA")
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return fmt.Errorf("certificate is not validly self-signed: %w", err)
	}
	if name := cert.Subject.CommonName; name == "" || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("unsafe common name %q", name)
	}
	return nil
}

// InstallRoot installs the root CA certificate into the system trust store.
func InstallRoot(cert *x509.Certificate) error {
	if err := checkTrustRoot(cert); err != nil {
		return fmt.Errorf("install root certificate: %w", err)
	}
	if err := truststore.Install(cert,
		truststore.WithFirefox(),
		truststore.WithJava(),
	); err != nil {
		return fmt.Errorf("install root certificate: %w", err)
	}
	return nil
}

// UninstallRoot removes the root CA certificate from the system trust store.
func UninstallRoot(cert *x509.Certificate) error {
	if err := checkTrustRoot(cert); err != nil {
		return fmt.Errorf("uninstall root certificate: %w", err)
	}
	if err := truststore.Uninstall(cert,
		truststore.WithFirefox(),
		truststore.WithJava(),
	); err != nil {
		return fmt.Errorf("uninstall root certificate: %w", err)
	}
	return nil
}
