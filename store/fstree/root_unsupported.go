//go:build !(go1.25 && unix)

package fstree

import (
	"errors"
	"os"

	"github.com/malivvan/tempest/blobutil"
)

// openRoot reports that this build cannot confine a filesystem.
func openRoot(dir string) (blobutil.SymlinkFileSystem, error) {
	return nil, &os.PathError{Op: "openroot", Path: dir, Err: errors.ErrUnsupported}
}
