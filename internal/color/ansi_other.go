// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build !windows
// +build !windows

package color

import "io"

// Enable reports whether w can render ANSI escape sequences. Every terminal the
// logger can reach on a non-Windows platform understands them, and the logger
// does its own terminal detection before it colours anything, so this is always
// true and w needs no wrapping.
func Enable(io.Writer) bool { return true }
