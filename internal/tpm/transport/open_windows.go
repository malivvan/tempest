//go:build windows

package transport

import (
	"errors"
	"os"
)

// OpenTPM opens the local TPM device. Windows exposes the TPM through the base
// services (TBS) ioctls rather than as a character device, so this opens the
// canonical device name; a platform that refuses it surfaces the error and the
// platform factor reports ErrUnavailable rather than guessing.
func OpenTPM() (TPMCloser, error) {
	rwc, err := os.OpenFile(`\\.\TPM`, os.O_RDWR, 0)
	if err != nil {
		return nil, errors.Join(errors.New("transport: no TPM device"), err)
	}
	return &wrappedRWC{transport: rwc}, nil
}
