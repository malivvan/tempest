// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package termcolor

import (
	"bytes"
	"strings"
	"testing"
)

func TestSprint(t *testing.T) {
	cases := []struct {
		name string
		code Code
		in   []any
		want string
	}{
		{name: "no code keeps the text", code: "", in: []any{"info"}, want: "info"},
		{name: "single code wraps and resets", code: FgHiBlue, in: []any{"[INFO]"}, want: "\x1b[94m[INFO]"},
		{name: "joined codes share one sequence", code: Join(Faint, Bold), in: []any{"key"}, want: "\x1b[2;1mkey"},
		{name: "fmt.Sprint rules apply", code: Faint, in: []any{"a", 1, "b"}, want: "\x1b[2ma1b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.code.Sprint(tc.in...)
			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("Sprint() = %q, want prefix %q", got, tc.want)
			}
			if tc.code != "" && !strings.HasSuffix(got, "\x1b[0m") {
				t.Fatalf("Sprint() = %q, want a trailing reset", got)
			}
			if tc.code == "" && strings.Contains(got, "\x1b") {
				t.Fatalf("Sprint() = %q, want no escape sequence for the zero Code", got)
			}
		})
	}
}

func TestSprintf(t *testing.T) {
	got := FgHiRed.Sprintf("%s=%d", "level", 3)
	want := "\x1b[91mlevel=3\x1b[0m"
	if got != want {
		t.Fatalf("Sprintf() = %q, want %q", got, want)
	}

	if got := Code("").Sprintf("%s", "plain"); got != "plain" {
		t.Fatalf("Sprintf() with the zero Code = %q, want %q", got, "plain")
	}

	// The logger colours a rendered line by passing the bytes through.
	got = FgHiWhite.Sprintf("%s", []byte("line\n"))
	want = "\x1b[97mline\n\x1b[0m"
	if got != want {
		t.Fatalf("Sprintf() over bytes = %q, want %q", got, want)
	}
}

func TestFprint(t *testing.T) {
	var buf bytes.Buffer
	n, err := FgHiYellow.Fprint(&buf, "[WARN] ", "disk full")
	if err != nil {
		t.Fatalf("Fprint() error = %v", err)
	}
	want := "\x1b[93m[WARN] disk full\x1b[0m"
	if buf.String() != want {
		t.Fatalf("Fprint() wrote %q, want %q", buf.String(), want)
	}
	if n != len(want) {
		t.Fatalf("Fprint() = %d bytes, want %d", n, len(want))
	}
}

func TestJoin(t *testing.T) {
	cases := []struct {
		name string
		in   []Code
		want Code
	}{
		{name: "none", in: nil, want: ""},
		{name: "one", in: []Code{Faint}, want: "2"},
		{name: "two", in: []Code{Faint, Bold}, want: "2;1"},
		{name: "empty codes are skipped", in: []Code{"", FgHiRed, ""}, want: "91"},
		{name: "already joined", in: []Code{Join(Faint, Bold), FgHiBlue}, want: "2;1;94"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Join(tc.in...); got != tc.want {
				t.Fatalf("Join(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
