package filesystem

import (
	"errors"
	"io/fs"
)

// vanished reports whether a walk error is about an entry below root that was
// removed or renamed after its directory was read, as concurrent writes do. A
// missing root and every other error still fail the walk.
func vanished(root, path string, err error) bool {
	return path != root && errors.Is(err, fs.ErrNotExist)
}
