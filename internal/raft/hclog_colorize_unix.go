//go:build !windows
// +build !windows

package raft

import (
	"os"
)

// hasFD is used to check if the writer has an Fd value to check
// if it's a terminal.
type hasFD interface {
	Fd() uintptr
}

// setColorization will mutate the values of this logger
// to appropriately configure colorization options. It provides
// a wrapper to the output stream on Windows systems.
func (l *intLogger) setColorization(opts *LoggerOptions) {
	if opts.Color != AutoColor {
		return
	}

	if sc, ok := l.writer.w.(SupportsColor); ok {
		if !sc.SupportsColor() {
			l.headerColor = ColorOff
			l.writer.color = ColorOff
		}
		return
	}

	fi, ok := l.writer.w.(hasFD)
	if !ok {
		return
	}

	if !isTerminal(fi.Fd()) {
		l.headerColor = ColorOff
		l.writer.color = ColorOff
	}
}

// isTerminal reports whether fd is a character device, which is what a terminal
// is. The ioctl that answers the same question (TIOCGWINSZ) differs per Unix, so
// the file mode is the portable test: a pipe or a regular file answers false,
// which is what decides whether log output is coloured. A character device that
// is not a terminal, such as /dev/null, answers true, and colouring a discarded
// stream costs nothing.
func isTerminal(fd uintptr) bool {
	f := os.NewFile(fd, "")
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
