package pki

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"bnema.dev/zerowrap"
)

const lockFile = ".lock"

// RotateRoot replaces the existing root CA with a new ML-DSA-65 root and
// intermediate, after copying the current files to a backup directory, whose
// path it returns. It must run as the user that owns the current root key.
// An error leaves the previous root in place, unless it says that restoring
// it failed.
func RotateRoot(dataDir string, log zerowrap.Logger) (*CA, string, error) {
	return rotateRoot(dataDir, log, os.Geteuid(), NewCA)
}

// CheckRotate reports, without writing anything, why the effective user cannot
// rotate the root CA in dataDir.
func CheckRotate(dataDir string) error {
	return checkRotate(filepath.Join(dataDir, pkiDir), os.Geteuid())
}

type caLoader func(dataDir string, log zerowrap.Logger) (*CA, error)

func rotateRoot(dataDir string, log zerowrap.Logger, euid int, load caLoader) (*CA, string, error) {
	dir := filepath.Join(dataDir, pkiDir)
	// Checked before locking so that a refused rotation creates nothing.
	if err := checkRotate(dir, euid); err != nil {
		return nil, "", err
	}

	unlock, err := lockRotation(dir)
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	return replaceRoot(dataDir, log, load)
}

// replaceRoot does the rotation. The caller holds the rotation lock.
func replaceRoot(dataDir string, log zerowrap.Logger, load caLoader) (*CA, string, error) {
	dir := filepath.Join(dataDir, pkiDir)

	previous, err := readRootPair(dir)
	if err != nil {
		return nil, "", err
	}
	defer clear(previous.key)

	root, inter, err := generateHierarchy(log)
	if err != nil {
		return nil, "", fmt.Errorf("generate new CA: %w", err)
	}
	defer clear(root.key)
	defer clear(inter.key)

	backupDir, err := backupCA(dir)
	if err != nil {
		return nil, "", fmt.Errorf("back up current CA: %w", err)
	}
	log.Info().Str("path", backupDir).Msg("backed up current CA")

	install, err := stageInstall(dir, root, inter, previous)
	if err != nil {
		// No live file has changed, so the backup has no use.
		if removeErr := os.RemoveAll(backupDir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove unused backup: %w", removeErr))
		}
		return nil, "", fmt.Errorf("stage new CA: %w", err)
	}
	defer install.discard()

	ca, err := install.apply(dataDir, log, load)
	if err == nil {
		return ca, backupDir, nil
	}
	if restoreErr := install.restore(); restoreErr != nil {
		return nil, "", fmt.Errorf("%w; restoring the previous root CA failed, copy root.crt and root.key from %s to %s: %w",
			err, backupDir, dir, restoreErr)
	}
	return nil, "", fmt.Errorf("%w (previous root CA restored, backup in %s)", err, backupDir)
}

// checkRotate checks that dir holds a complete root CA whose key is a regular
// file owned by euid. Replacement keys are 0600 and owned by their creator, so
// Gordon could not read them if another user rotated.
func checkRotate(dir string, euid int) error {
	certPath := filepath.Join(dir, "root.crt")
	keyPath := filepath.Join(dir, "root.key")

	_, certErr := os.Lstat(certPath)
	info, keyErr := os.Lstat(keyPath)
	certMissing := errors.Is(certErr, os.ErrNotExist)
	keyMissing := errors.Is(keyErr, os.ErrNotExist)

	for _, err := range []error{certErr, keyErr} {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot access %s: run this command as the user that runs Gordon: %w", dir, err)
		}
	}

	switch {
	case certMissing && keyMissing:
		return fmt.Errorf("nothing to rotate, no existing root CA in %s", dir)
	case certMissing:
		return fmt.Errorf("incomplete root CA: %s is missing", certPath)
	case keyMissing:
		return fmt.Errorf("incomplete root CA: %s is missing", keyPath)
	}
	if err := errors.Join(certErr, keyErr); err != nil {
		return fmt.Errorf("stat root CA: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (%s): replace it with the key itself", keyPath, info.Mode().Type())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine the owner of %s", keyPath)
	}
	if int(stat.Uid) != euid {
		return fmt.Errorf("%s is owned by uid %d: run this command as that user, not as uid %d", keyPath, stat.Uid, euid)
	}
	return nil
}

// lockRotation takes the exclusive rotation lock without blocking. The lock
// file stays on disk; the returned function releases the lock.
func lockRotation(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open CA lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another CA rotation is in progress in %s", dir)
		}
		return nil, fmt.Errorf("lock CA directory: %w", err)
	}
	// Closing the file releases the lock.
	return func() { f.Close() }, nil
}

// readRootPair reads the current root CA files.
func readRootPair(dir string) (pemPair, error) {
	certPEM, certErr := os.ReadFile(filepath.Join(dir, "root.crt"))
	keyPEM, keyErr := os.ReadFile(filepath.Join(dir, "root.key"))
	if err := errors.Join(certErr, keyErr); err != nil {
		return pemPair{}, fmt.Errorf("read root CA: %w", err)
	}
	return pemPair{cert: certPEM, key: keyPEM}, nil
}

// backupCA durably copies the existing CA files to a new timestamped directory.
// On failure it removes that directory.
func backupCA(dir string) (_ string, retErr error) {
	backupDir := filepath.Join(dir, "backup-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	// Mkdir fails if the directory exists, so a backup is never overwritten.
	if err := os.Mkdir(backupDir, 0700); err != nil {
		return "", fmt.Errorf("create backup dir: %w", err)
	}
	defer func() {
		if retErr == nil {
			return
		}
		if err := os.RemoveAll(backupDir); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("remove partial backup: %w", err))
		}
	}()

	files := []struct {
		name string
		perm os.FileMode
	}{
		{"root.crt", 0644},
		{"root.key", 0600},
		{"intermediate.crt", 0644},
		{"intermediate.key", 0600},
	}
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(dir, file.name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read %s: %w", file.name, err)
		}
		err = writeSecure(filepath.Join(backupDir, file.name), data, file.perm)
		clear(data)
		if err != nil {
			return "", err
		}
	}
	// writeSecure synced backupDir; this makes its own entry durable.
	if err := syncDir(dir); err != nil {
		return "", err
	}
	return backupDir, nil
}

// caInstall holds the staged files of a new CA and of the root it replaces.
type caInstall struct {
	next     []stagedFile
	previous []stagedFile
}

// stageInstall writes every file needed to install the new CA or to restore the
// previous root, without touching the live files.
func stageInstall(dir string, root, inter, previousRoot pemPair) (*caInstall, error) {
	install := &caInstall{}
	stage := func(files *[]stagedFile, name string, pair pemPair) error {
		for _, f := range []struct {
			ext  string
			data []byte
			perm os.FileMode
		}{{".key", pair.key, 0600}, {".crt", pair.cert, 0644}} {
			file, err := stageFile(filepath.Join(dir, name+f.ext), f.data, f.perm)
			if err != nil {
				return err
			}
			*files = append(*files, file)
		}
		return nil
	}
	err := stage(&install.next, "root", root)
	if err == nil {
		err = stage(&install.next, "intermediate", inter)
	}
	if err == nil {
		err = stage(&install.previous, "root", previousRoot)
	}
	if err != nil {
		install.discard()
		return nil, err
	}
	return install, nil
}

// apply renames the new files into place and loads the resulting CA.
func (i *caInstall) apply(dataDir string, log zerowrap.Logger, load caLoader) (*CA, error) {
	if err := commitFiles(i.next); err != nil {
		return nil, fmt.Errorf("install new CA: %w", err)
	}
	ca, err := load(dataDir, log)
	if err != nil {
		return nil, fmt.Errorf("load new CA: %w", err)
	}
	return ca, nil
}

// restore renames the previous root back. It attempts every file, so that one
// failure cannot leave a mismatched key and certificate.
func (i *caInstall) restore() error {
	errs := make([]error, 0, len(i.previous))
	for _, file := range i.previous {
		errs = append(errs, commitFiles([]stagedFile{file}))
	}
	return errors.Join(errs...)
}

func (i *caInstall) discard() {
	discardFiles(i.next)
	discardFiles(i.previous)
}
