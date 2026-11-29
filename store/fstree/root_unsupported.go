//go:build !(go1.25 && unix)

package fstree

import (
	"errors"
	"os"

	"github.com/malivvan/tempest/fsutil"
)

// openRoot reports that this build cannot confine a filesystem.
func openRoot(dir string) (fsutil.SymlinkFileSystem, error) {
	return nil, &os.PathError{Op: "openroot", Path: dir, Err: errors.ErrUnsupported}
}
