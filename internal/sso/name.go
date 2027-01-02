package sso

// What an account's name may be when a login makes one: the profile
// fields a person offers, cleaned and held to one rule (the link page holds
// a chosen name to the same rule), the lookup that says whether a name is
// free, and the profile strings clipped to their columns.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// nameFree reports whether no account goes by that name — in the table
// or in the config file.
func (s *Service) nameFree(ctx context.Context, name string) (bool, error) {
	if s.ConfigUsers[name] {
		return false, nil
	}
	_, err := s.Users.UserByName(ctx, name)
	if errors.Is(err, meta.ErrUserUnknown) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// firstFreeName answers the first of the names that no account goes by,
// best first — "" when every one is somebody's.
func (s *Service) firstFreeName(ctx context.Context, names []string) (string, error) {
	for _, name := range names {
		free, err := s.nameFree(ctx, name)
		if err != nil {
			return "", err
		}
		if free {
			return name, nil
		}
	}
	return "", nil
}

// checkName validates a chosen name and refuses one that is taken.
func (s *Service) checkName(ctx context.Context, name string) error {
	if !validName(name) {
		return fmt.Errorf("%w: lower-case letters, digits, dot, underscore or dash — 1 to 64 bytes, not starting or ending with a dot or dash, no dot pair", ErrNameInvalid)
	}
	free, err := s.nameFree(ctx, name)
	if err != nil {
		return err
	}
	if !free {
		return fmt.Errorf("%w: %s", ErrNameTaken, name)
	}
	return nil
}

// validName is the one rule for an account's name that a login makes: a
// name the metadata plane takes (meta.ValidUserName — so a login never
// proposes what the plane would refuse) that is also what cleanName
// leaves behind — lower-case ASCII letters, digits, dot, underscore and
// dash — with no dot pair. A name is a person's own choice on the link
// page, so it is held to this whoever the person is: no markup a chat
// message would read, nothing a path would take twice.
func validName(name string) bool {
	return meta.ValidUserName(name) == nil && name == cleanName(name) && !strings.Contains(name, "..")
}

// candidates lists the user names a new account may take, best first —
// each one a name validName accepts.
func candidates(p Provider, who Identity) []string {
	sources := who.Sources
	if p.UsernameFrom != "" {
		// The configured source leads; the rest keep their order.
		var first, rest []Source
		for _, s := range sources {
			if s.From == p.UsernameFrom {
				first = append(first, s)
			} else {
				rest = append(rest, s)
			}
		}
		sources = append(first, rest...)
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range sources {
		name := cleanName(s.Value)
		if !validName(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// cleanName turns a profile field into a user name: ASCII letters and
// digits in lower case with dot, underscore and dash. A "+tag" on an
// address is dropped, and so is everything else — a name written in
// another script offers nothing here, and the next candidate is asked.
func cleanName(s string) string {
	if plus := strings.Index(s, "+"); plus > 0 {
		s = s[:plus]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ".-")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// clipName keeps a provider's display name inside its column.
func clipName(name string) string { return clipRunes(name, 190) }

// clipRunes keeps a profile string within max characters, on a boundary.
func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// clipBytes keeps a profile string within max bytes, on a boundary.
func clipBytes(s string, max int) string {
	for len(s) > max {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}
