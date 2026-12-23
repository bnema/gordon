package pki

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RootInfo describes the root CA stored in a data directory.
type RootInfo struct {
	Certificate *x509.Certificate
	PEM         []byte
	// IntermediateExpiresAt is zero when intermediate.crt is missing or unreadable.
	IntermediateExpiresAt time.Time
}

// ReadRoot reads the public part of the CA in dataDir. It never writes and
// reads no private key, so any user that can read the certificates may call it.
func ReadRoot(dataDir string) (*RootInfo, error) {
	dir := filepath.Join(dataDir, pkiDir)
	path := filepath.Join(dir, "root.crt")

	rootPEM, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no root CA at %s, start Gordon first to generate it: %w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read root cert: %w", err)
	}
	cert, err := parseCertPEM(rootPEM)
	if err != nil {
		return nil, fmt.Errorf("root cert %s: %w", path, err)
	}

	info := &RootInfo{Certificate: cert, PEM: rootPEM}
	if interPEM, err := os.ReadFile(filepath.Join(dir, "intermediate.crt")); err == nil {
		if inter, err := parseCertPEM(interPEM); err == nil {
			info.IntermediateExpiresAt = inter.NotAfter
		}
	}
	return info, nil
}
