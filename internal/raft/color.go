// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

// Package raft renders log fields with ANSI SGR escape codes.
//
// It is the small slice of github.com/fatih/color that the logger in
// internal/raft needs: a code, the styles the logger uses, and the three ways
// it renders a value (into a string, through a format, or straight into the log
// writer). Deciding *whether* an output supports colour stays with the caller,
// which owns the writer: this package never inspects the environment, so a
// forced-colour logger and a detected terminal behave exactly as before.
//
//binco:hash
package raft

import (
	"fmt"
	"io"
)

// Code is one or more SGR parameters, as they appear between "ESC [" and "m".
// The zero Code means "no styling": Sprint and friends then return their input
// unchanged, so a lookup that misses (a level without a colour, say) degrades
// to plain text instead of emitting an empty escape sequence.
type Code string

// The styles the logger uses. The foreground values are the bright ones, which
// match the codes the logger emitted before this package existed.
const (
	// Reset ends a styled run.
	Reset Code = "0"
	// Bold is the "bold" attribute.
	Bold Code = "1"
	// Faint is the "faint" attribute.
	Faint Code = "2"
	// FgHiRed is a bright red foreground.
	FgHiRed Code = "91"
	// FgHiGreen is a bright green foreground.
	FgHiGreen Code = "92"
	// FgHiYellow is a bright yellow foreground.
	FgHiYellow Code = "93"
	// FgHiBlue is a bright blue foreground.
	FgHiBlue Code = "94"
	// FgHiWhite is a bright white foreground.
	FgHiWhite Code = "97"
)

// Join combines codes into a single sequence ("2;1"), which is how several
// attributes are applied at once. Empty codes are skipped, so Join() and
// Join(Code("")) both produce the zero Code.
func Join(codes ...Code) Code {
	joined := ""
	for _, c := range codes {
		if c == "" {
			continue
		}
		if joined != "" {
			joined += ";"
		}
		joined += string(c)
	}
	return Code(joined)
}

// Sprint formats its arguments like fmt.Sprint and wraps the result in the
// code, resetting the attributes afterwards.
func (c Code) Sprint(a ...any) string {
	s := fmt.Sprint(a...)
	if c == "" {
		return s
	}
	return "\x1b[" + string(c) + "m" + s + "\x1b[" + string(Reset) + "m"
}

// Sprintf formats its arguments like fmt.Sprintf and wraps the result in the
// code, resetting the attributes afterwards.
func (c Code) Sprintf(format string, a ...any) string {
	s := fmt.Sprintf(format, a...)
	if c == "" {
		return s
	}
	return "\x1b[" + string(c) + "m" + s + "\x1b[" + string(Reset) + "m"
}

// Fprint writes its arguments like fmt.Fprint, wrapped in the code, to w.
func (c Code) Fprint(w io.Writer, a ...any) (int, error) {
	return io.WriteString(w, c.Sprint(a...))
}
