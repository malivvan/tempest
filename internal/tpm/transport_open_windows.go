//go:build windows

package tpm

import (
	"errors"
	"os"
)

// OpenTPM opens the local TPM device. Windows exposes the TPM through the base
// services (TBS) ioctls rather than as a character device, so this opens the
// canonical device name; a platform that refuses it surfaces the error and the
// platform factor reports ErrUnavailable rather than guessing.
//
// The variadic argument mirrors the Unix opener so callers can pass a device path
// where the platform has one; the first path wins and Windows falls back to its
// device name.
func OpenTPM(path ...string) (TPMCloser, error) {
	device := `\\.\TPM`
	if len(path) > 0 && path[0] != "" {
		device = path[0]
	}
	rwc, err := os.OpenFile(device, os.O_RDWR, 0)
	if err != nil {
		return nil, errors.Join(errors.New("transport: no TPM device"), err)
	}
	return &wrappedRWC{transport: rwc}, nil
}
