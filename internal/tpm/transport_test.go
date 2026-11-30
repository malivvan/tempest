// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package tpm

import "testing"

// fakeRWC records the calls the wrappers make on their underlying transport.
type fakeRWC struct {
	closed bool
}

func (f *fakeRWC) Read(p []byte) (int, error)  { return 0, nil }
func (f *fakeRWC) Write(p []byte) (int, error) { return len(p), nil }
func (f *fakeRWC) Close() error                { f.closed = true; return nil }

// TestWrappedRWCClose checks that closing a wrapped transport closes the
// transport it wraps rather than calling itself. It is a regression test: the
// wrapper's Close once read t.Close(), so the deferred close after a successful
// seal recursed until the goroutine stack overflowed.
func TestWrappedRWCClose(t *testing.T) {
	underlying := &fakeRWC{}
	wrapped := &wrappedRWC{transport: underlying}

	if err := wrapped.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if !underlying.closed {
		t.Fatalf("Close() did not close the underlying transport")
	}
}
