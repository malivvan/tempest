// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build windows
// +build windows

package termcolor

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

// Enable prepares w for ANSI escape sequences and reports whether it can render
// them.
//
// This replaces github.com/mattn/go-colorable for the case the logger needs: a
// Windows console understands the codes termcolor emits once
// ENABLE_VIRTUAL_TERMINAL_PROCESSING is switched on, so the writer needs no
// translating wrapper. A redirected handle, or a console too old to support
// virtual terminal processing, reports false and the caller falls back to plain
// output rather than writing escape bytes to a file.
func Enable(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}

	handle := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
