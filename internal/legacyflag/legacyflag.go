// Package legacyflag keeps the historical single-dash spelling of long
// flags alive on the command line. The Dockerfile CMD, the compose files
// and every documented command line spell `-listen 0.0.0.0:8080`; pflag
// wants `--listen`. Normalize rewrites the one into the other before pflag
// sees the arguments, so the daemon and the thin client both accept their
// documented command lines verbatim.
package legacyflag

import (
	"regexp"
	"strings"
)

// longDash matches a single-dash long flag: a dash, a lowercase letter,
// then at least one more letter/digit/hyphen. True shorthands (-C, -b, -m
// — exactly two characters) and negative numbers (a digit first) do not
// match.
var longDash = regexp.MustCompile(`^-[a-z][a-z0-9-]+$`)

// Normalize rewrites single-dash long flags to their --form. Tokens after
// the `--` terminator are positional and pass through untouched.
func Normalize(argv []string) []string {
	out := make([]string, 0, len(argv))
	positional := false
	for _, a := range argv {
		name := a
		if i := strings.IndexByte(a, '='); i >= 0 { // -max-mb=512 → name -max-mb
			name = a[:i]
		}
		switch {
		case positional, a == "-", !strings.HasPrefix(a, "-"):
			out = append(out, a)
		case a == "--":
			positional = true
			out = append(out, a)
		case strings.HasPrefix(a, "--") || !longDash.MatchString(name):
			out = append(out, a)
		default:
			out = append(out, "-"+a)
		}
	}
	return out
}
