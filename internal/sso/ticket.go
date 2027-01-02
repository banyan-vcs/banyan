package sso

// The ticket a pending login carries between calls: a person nobody is
// bound to yet, signed by the provider's app secret. Whoever holds one can
// read it — it is their own profile — and nobody can write one. The
// link-or-create calls (service.go) take it back.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ticketMaxLen is the longest ticket: the web tier parks a pending
// login's ticket in a 2048-wide column (docs/web/web-layer.md §2a), and a
// profile with long names and addresses would overflow it.
const ticketMaxLen = 2048

// ticketClaims is what a pending login carries between calls: who the
// provider vouched for, until when. It is readable by whoever holds it
// (their own profile) and writable by nobody — the signature is the
// provider's app secret.
type ticketClaims struct {
	Provider string   `json:"p"`
	Key      string   `json:"k"`
	Address  string   `json:"a"`
	Name     string   `json:"n"`
	Sources  []Source `json:"s,omitempty"`
	Expires  int64    `json:"x"`
}

func (c ticketClaims) identity() Identity {
	return Identity{Key: c.Key, Address: c.Address, Name: c.Name, Sources: c.Sources}
}

// sourceMaxLen is the longest profile field a ticket carries: a name is
// 64 at most, and an address longer than this has a shorter local part or
// none worth keeping.
const sourceMaxLen = 128

func (s *Service) ticket(p Provider, who Identity, now time.Time) (string, error) {
	c := ticketClaims{
		Provider: p.ID, Key: who.Key, Address: who.Address, Name: clipName(who.Name),
		Expires: now.Add(TicketTTL).Unix(),
	}
	for _, src := range who.Sources {
		c.Sources = append(c.Sources, Source{From: src.From, Value: clipBytes(src.Value, sourceMaxLen)})
	}
	// A ticket over the column's width loses what only names a candidate
	// — the last resort first — until it fits. The person, the display
	// name and the address are never dropped.
	for {
		raw, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		payload := base64.RawURLEncoding.EncodeToString(raw)
		ticket := payload + "." + signTicket(p.Conn.secret(), payload)
		switch {
		case len(ticket) <= ticketMaxLen:
			return ticket, nil
		case len(c.Sources) > 0:
			c.Sources = c.Sources[:len(c.Sources)-1]
		default:
			// Nothing left to drop: the person is more than a ticket can
			// carry, and is told so rather than handed a broken one.
			return "", fmt.Errorf("%w: %s: the profile is too large to carry in a ticket", ErrDenied, p.ID)
		}
	}
}

// claims verifies a ticket and answers the person it names.
func (s *Service) claims(providerID, ticket string) (Provider, Identity, error) {
	p, ok := s.provider(providerID)
	if !ok {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s", ErrUnknownProvider, providerID)
	}
	payload, sig, ok := strings.Cut(ticket, ".")
	if !ok {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	if !hmac.Equal([]byte(signTicket(p.Conn.secret(), payload)), []byte(sig)) {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	var c ticketClaims
	if err := json.Unmarshal(raw, &c); err != nil || c.Provider != p.ID || c.Key == "" {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	if c.Expires <= s.now().Unix() {
		return Provider{}, Identity{}, fmt.Errorf("%w: %s, expired", ErrTicket, providerID)
	}
	return p, c.identity(), nil
}

func signTicket(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
