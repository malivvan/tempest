//go:build !windows

package transport

import "os"

// OpenTPM opens the TPM at the given path, trying the kernel resource manager
// and then the raw device when no path is given. The device is handed to the
// command channel as an io.ReadWriteCloser: the TPM2 framing is the caller's, so
// no daemon and no extra library is involved.
func OpenTPM(path ...string) (TPMCloser, error) {
	candidates := path
	if len(candidates) == 0 {
		candidates = []string{"/dev/tpmrm0", "/dev/tpm0"}
	}
	var lastErr error = os.ErrNotExist
	for _, candidate := range candidates {
		rwc, err := os.OpenFile(candidate, os.O_RDWR, 0)
		if err != nil {
			lastErr = err
			continue
		}
		return &wrappedRWC{transport: rwc}, nil
	}
	return nil, lastErr
}
