// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build windows
// +build windows

package raft

import (
	"os"

	"github.com/malivvan/tempest/internal/termcolor"
)

// setColorization will mutate the values of this logger
// to appropriately configure colorization options.
//
// A Windows console renders ANSI escape sequences once virtual terminal
// processing is enabled, which termcolor.Enable does; the writer therefore needs
// no translating wrapper. When the output is not a console, or one too old to
// support virtual terminal processing, colour is turned off instead of writing
// escape bytes into a file or pipe.
func (l *intLogger) setColorization(opts *LoggerOptions) {
	if opts.Color == ColorOff {
		return
	}

	fi, ok := l.writer.w.(*os.File)
	if !ok || !termcolor.Enable(fi) {
		l.writer.color = ColorOff
		l.headerColor = ColorOff
	}
}
