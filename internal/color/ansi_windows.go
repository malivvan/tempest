// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build windows
// +build windows

package color

import (
	"io"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

// enableVirtualTerminalProcessing is the console output mode bit that makes the
// console interpret ANSI escape sequences.
const enableVirtualTerminalProcessing = 0x0004

// Enable prepares w for ANSI escape sequences and reports whether it can render
// them.
//
// A Windows console understands the codes this package emits once virtual
// terminal processing is switched on, so the writer needs no translating
// wrapper. A redirected handle, or a console too old to support virtual terminal
// processing, reports false and the caller falls back to plain output rather
// than writing escape bytes to a file.
func Enable(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}

	handle := f.Fd()
	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(handle, uintptr(unsafe.Pointer(&mode))); r == 0 {
		return false
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	r, _, _ := procSetConsoleMode.Call(handle, uintptr(mode|enableVirtualTerminalProcessing))
	return r != 0
}
