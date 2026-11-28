package msgp

import "strings"

// tag is a parsed struct tag: a name plus its comma-separated options.
type tag struct {
	Name    string
	Options map[string]string
}

// parseTag parses "name,opt,key:value" the way the struct cache consumes it.
func parseTag(s string) tag {
	t := tag{Options: map[string]string{}}
	if s == "" || s == "-" {
		t.Name = s
		return t
	}
	parts := strings.Split(s, ",")
	t.Name = parts[0]
	for _, opt := range parts[1:] {
		if opt == "" {
			continue
		}
		if k, v, ok := strings.Cut(opt, ":"); ok {
			t.Options[k] = v
			continue
		}
		t.Options[opt] = ""
	}
	return t
}

// HasOption reports whether the option is present.
func (t tag) HasOption(opt string) bool {
	_, ok := t.Options[opt]
	return ok
}
