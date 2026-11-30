package tpmutil

import "os"

// poll waits for the device to be ready for reading.
//
// The upstream package used poll(2) here, which the standard library does not
// expose portably; a read on a TPM device blocks until the TPM answers anyway, so
// the readiness check is left to the read itself. That is the same behaviour the
// upstream code had on every platform other than Linux and macOS.
func poll(_ *os.File) error { return nil }
