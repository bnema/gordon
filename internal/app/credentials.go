package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"bnema.dev/zerowrap"

	"github.com/bnema/gordon/internal/adapters/localadmin"
)

const (
	internalRegistryUsername = "gordon-internal"
	serviceTokenSubject      = "gordon-service"
	serviceTokenDefaultTTL   = 30 * 24 * time.Hour
)

func generateInternalRegistryAuth() (string, string, error) {
	password, err := randomTokenHex(32)
	if err != nil {
		return "", "", err
	}
	return internalRegistryUsername, password, nil
}

func randomTokenHex(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// InternalCredentials holds the internal registry credentials for CLI access.
type InternalCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// runtimeFile returns the path of a file in the owner-only runtime directory,
// which is created or tightened first. There is no fallback to a shared
// directory such as /tmp.
func runtimeFile(name string) (string, error) {
	dir, err := localadmin.EnsureRuntimeDir()
	if err != nil {
		return "", fmt.Errorf("runtime directory: %w", err)
	}
	return filepath.Join(dir, name), nil
}

// writeRuntimeFile replaces path with a new private file. It never follows a
// link or keeps the mode of a file that already exists there.
func writeRuntimeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // created 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

const internalCredentialsFile = "internal-creds.json"

// persistInternalCredentials saves the internal registry credentials for the
// CLI of the same user. They are for loopback use only and are regenerated on
// each start. The file is removed on graceful shutdown.
func persistInternalCredentials(username, password string) error {
	data, err := json.Marshal(InternalCredentials{Username: username, Password: password})
	if err != nil {
		return fmt.Errorf("failed to marshal credentials: %w", err)
	}
	path, err := runtimeFile(internalCredentialsFile)
	if err != nil {
		return err
	}
	if err := writeRuntimeFile(path, data); err != nil {
		return fmt.Errorf("failed to write credentials file: %w", err)
	}
	return nil
}

// cleanupInternalCredentials removes the internal credentials file.
func cleanupInternalCredentials() {
	if path, err := runtimeFile(internalCredentialsFile); err == nil {
		_ = os.Remove(path)
	}
}

// getInternalCredentialsCandidates returns the paths the daemon may have used,
// in its own order of preference.
func getInternalCredentialsCandidates() []string {
	var candidates []string
	for _, dir := range localadmin.ClientDirCandidates() {
		candidates = append(candidates, filepath.Join(dir, internalCredentialsFile))
	}
	return candidates
}

// GetInternalCredentialsFromCandidates reads credentials from the first candidate file that exists.
// Exported for testing.
func GetInternalCredentialsFromCandidates(candidates []string) (*InternalCredentials, error) {
	var lastErr error
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			// Non-permission errors (e.g. EACCES) may be transient or path-specific;
			// record and try the next candidate rather than failing immediately.
			lastErr = fmt.Errorf("failed to read credentials file %s: %w", path, err)
			continue
		}
		var creds InternalCredentials
		if err := json.Unmarshal(data, &creds); err != nil {
			// Corrupt file — record and fall through to lower-priority candidates.
			lastErr = fmt.Errorf("failed to parse credentials at %s: %w", path, err)
			continue
		}
		return &creds, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no credentials file found (is Gordon running?): checked %v", candidates)
}

// GetInternalCredentials reads the internal registry credentials from file.
// Probes all candidate runtime directories so CLI works regardless of whether
// XDG_RUNTIME_DIR is set in the current shell environment.
func GetInternalCredentials() (*InternalCredentials, error) {
	return GetInternalCredentialsFromCandidates(getInternalCredentialsCandidates())
}

func setupInternalRegistryAuth(svc *services, log zerowrap.Logger) error {
	var err error
	svc.internalRegUser, svc.internalRegPass, err = generateInternalRegistryAuth()
	if err != nil {
		return log.WrapErr(err, "failed to generate internal registry credentials")
	}

	// Persist credentials to file for CLI access (gordon auth internal)
	if err := persistInternalCredentials(svc.internalRegUser, svc.internalRegPass); err != nil {
		log.Warn().Err(err).Msg("failed to persist internal credentials for CLI access")
	}

	log.Debug().Msg("internal registry auth generated for loopback pulls")
	return nil
}
