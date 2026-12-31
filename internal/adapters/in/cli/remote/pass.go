package remote

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/bnema/gordon/internal/domain"
)

var (
	passAvailableOnce   sync.Once
	passAvailableResult bool
	passWarnOnce        sync.Once
	validRemoteName     = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
)

func validateRemoteName(name string) error {
	if name == "" {
		return domain.ErrEmptyRemoteName
	}
	if !validRemoteName.MatchString(name) {
		return fmt.Errorf("%w (allowed: a-z, A-Z, 0-9, '.', '_', '-')", domain.ErrInvalidRemoteNameChar)
	}
	if strings.Contains(name, "..") {
		return domain.ErrConsecutiveDots
	}
	return nil
}

func passAvailable() bool {
	passAvailableOnce.Do(func() {
		path, err := exec.LookPath("pass")
		if err != nil || path == "" {
			passAvailableResult = false
			return
		}

		cmd := exec.Command("pass", "ls") //nolint:gosec // pass binary name is constant
		if err := cmd.Run(); err != nil {
			passAvailableResult = false
			return
		}

		passAvailableResult = true
	})

	return passAvailableResult
}

func passTokenPath(name string) string {
	return "gordon/remotes/" + name + "/token"
}

func passReadToken(name string) (string, error) {
	if err := validateRemoteName(name); err != nil {
		return "", err
	}
	if !passAvailable() {
		return "", domain.ErrPassUnavailable
	}

	cmd := exec.Command("pass", "show", passTokenPath(name)) //nolint:gosec // pass binary name is constant; remote names are validated
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("pass show failed: %w: %s", err, stderr.String())
	}

	return strings.TrimSpace(stdout.String()), nil
}

func passWriteToken(name, token string) error {
	if err := validateRemoteName(name); err != nil {
		return err
	}
	if !passAvailable() {
		return domain.ErrPassUnavailable
	}

	cmd := exec.Command("pass", "insert", "--multiline", "--force", passTokenPath(name)) //nolint:gosec // pass binary name is constant; remote names are validated
	cmd.Stdin = strings.NewReader(token + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pass insert failed: %w: %s", err, stderr.String())
	}

	return nil
}

// passEntryFile returns the file pass stores the token of a remote in.
func passEntryFile(name string) (string, error) {
	dir := os.Getenv("PASSWORD_STORE_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate the password store: %w", err)
		}
		dir = filepath.Join(home, ".password-store")
	}
	return filepath.Join(dir, passTokenPath(name)+".gpg"), nil
}

// passDeleteToken removes the stored token of a remote. A missing entry is
// not an error. When pass fails or is not on PATH, the entry file tells whether
// a token is left: it could otherwise reach the next server saved under name.
// pass is tried even if passAvailable is false, which one failure decides.
func passDeleteToken(name string) error {
	if validateRemoteName(name) != nil {
		return nil // such a token can never have been stored
	}

	cmd := exec.Command("pass", "rm", "-f", passTokenPath(name)) //nolint:gosec // pass binary name is constant; remote names are validated
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil || strings.Contains(stderr.String(), "is not in the password store") {
		return nil
	}
	file, fileErr := passEntryFile(name)
	if fileErr != nil {
		return errors.Join(fmt.Errorf("pass rm failed: %w: %s", err, stderr.String()), fileErr)
	}
	if _, statErr := os.Lstat(file); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("the token is still stored in the pass entry %s (%s): delete it with `pass rm %s` where pass works, then retry: pass rm failed: %w: %s",
		passTokenPath(name), file, passTokenPath(name), err, strings.TrimSpace(stderr.String()))
}

func warnPassUnavailable() {
	passWarnOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "Warning: 'pass' not available. Storing token in plaintext config. Consider installing pass (https://www.passwordstore.org/) for secure token storage.\n")
	})
}
