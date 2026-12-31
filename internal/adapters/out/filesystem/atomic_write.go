package filesystem

import (
	"errors"
	"os"
	"path/filepath"
)

// writeFileAtomic replaces path in one step, so readers and crashes see either
// the old or the new content. The content is synced before the rename; syncing
// the directory is best effort, so power loss may still bring back the old
// content. The temporary file is private (0600).
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, syncAndClose(tmp)); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncAndClose flushes a file to disk and closes it. Content must not be
// published under its final name when this fails.
func syncAndClose(f *os.File) error {
	return errors.Join(f.Sync(), f.Close())
}

// syncFile flushes a file written by earlier, closed handles.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return syncAndClose(f)
}

// syncDir makes a rename in dir durable where the filesystem allows it. A
// failure is not reported: the new content is already visible to readers.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
