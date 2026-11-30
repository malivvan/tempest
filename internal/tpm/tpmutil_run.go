// Copyright (c) 2018, Google LLC All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package tpmutil provides common utility functions for both TPM 1.2 and TPM
// 2.0 devices.
package tpm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// maxTPMResponse is the largest possible response from the TPM. We need to know
// this because we don't always know the length of the TPM response, and
// /dev/tpm insists on giving it all back in a single value rather than
// returning a header and a body in separate responses.
const maxTPMResponse = 4096

// RunCommandRaw executes the given raw command and returns the raw response.
// Does not check the response code except to execute retry logic.
func RunCommandRaw(rw io.ReadWriter, inb []byte) ([]byte, error) {
	if rw == nil {
		return nil, errors.New("nil TPM handle")
	}

	// f(t) = (2^t)ms, up to 2s
	var backoffFac uint
	var rh responseHeader
	var outb []byte

	for {
		traceExchange("cmd ", inb)
		if _, err := rw.Write(inb); err != nil {
			return nil, err
		}

		// A real device may not have the response ready the instant the command
		// is written, and a device read that finds nothing returns no bytes
		// rather than blocking. Upstream waited for readability with poll(2);
		// retrying the read keeps this portable and gives the same guarantee.
		outb = make([]byte, maxTPMResponse)
		outlen, err := readResponse(rw, outb)
		if err != nil {
			return nil, err
		}
		// Resize the buffer to match the amount read from the TPM.
		outb = outb[:outlen]
		traceExchange("resp", outb)

		_, err = Unpack(outb, &rh)
		if err != nil {
			return nil, err
		}

		// If TPM is busy, retry the command after waiting a few ms.
		if rh.Res == RCRetry {
			if backoffFac < 11 {
				dur := (1 << backoffFac) * time.Millisecond
				time.Sleep(dur)
				backoffFac++
			} else {
				return nil, err
			}
		} else {
			break
		}
	}

	return outb, nil
}

// responseWait bounds how long an empty device read is retried while the TPM has
// not produced its response yet.
const responseWait = 2 * time.Second

// readResponse reads one TPM response. A device read can come back empty while
// the TPM is still working on the command, so empty reads are retried until
// responseWait elapses; without that, the empty buffer reaches the response
// parser as EOF.
func readResponse(rw io.ReadWriter, out []byte) (int, error) {
	deadline := time.Now().Add(responseWait)
	for {
		n, err := rw.Read(out)
		if n > 0 {
			return n, nil
		}
		// Nothing to read yet. A device reports that either as a zero-length
		// read or as io.EOF, and both mean "the TPM has not answered yet", not
		// "the connection is gone" — so both are retried. Any other error is
		// real and comes back as it is.
		if err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("tpm: no response within %v", responseWait)
		}
		time.Sleep(time.Millisecond)
	}
}

// traceEnabled reports whether TEMPEST_TPM_TRACE asks for the raw command and
// response bytes on stderr. Off unless the variable is set.
func traceEnabled() bool { return os.Getenv("TEMPEST_TPM_TRACE") != "" }

// traceExchange writes the raw bytes of one exchange to stderr when tracing is
// enabled. It is for diagnosing a device that rejects or drops a command.
func traceExchange(dir string, b []byte) {
	if traceEnabled() {
		fmt.Fprintf(os.Stderr, "tpm: %s % x\n", dir, b)
	}
}

// RunCommand executes cmd with given tag and arguments. Returns TPM response
// body (without response header) and response code from the header. Returned
// error may be nil if response code is not RCSuccess; caller should check
// both.
func RunCommand(rw io.ReadWriter, tag Tag, cmd rawCommand, in ...interface{}) ([]byte, ResponseCode, error) {
	inb, err := packWithHeader(commandHeader{tag, 0, cmd}, in...)
	if err != nil {
		return nil, 0, err
	}

	outb, err := RunCommandRaw(rw, inb)
	if err != nil {
		return nil, 0, err
	}

	var rh responseHeader
	read, err := Unpack(outb, &rh)
	if err != nil {
		return nil, 0, err
	}
	if rh.Res != RCSuccess {
		return nil, rh.Res, nil
	}

	return outb[read:], rh.Res, nil
}
