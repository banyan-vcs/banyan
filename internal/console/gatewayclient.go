package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
)

// gatewayCreateRepo asks the gateway to create the underlying physical repo,
// vouching as the internal "console" identity.
func (s *Server) gatewayCreateRepo(ctx context.Context, uid string) error {
	body, _ := json.Marshal(map[string]string{"name": uid})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Gateway+"/api/v1/repos", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(s.Secret, serviceUser, time.Now()))
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// ConvertProtected retires the project protected lists
// (docs/design/branch-protection.md §7). Every name a project still lists
// becomes the default rule on that branch of its repository — the owner
// pushes, nobody deletes, no rewind, one approval — and the list is then
// emptied: converted means empty, so a later run never rebuilds a rule an
// owner removed since. A name that carries a rule already is left alone.
// A project whose rules could not all be written keeps its list, and the
// answer names it; the caller tries again. A project whose repository the
// gateway no longer holds is no error: nothing there is left to protect and
// no retry would change that, so its list stays and the next boot asks
// again.
func (s *Server) ConvertProtected(ctx context.Context) error {
	projects, err := s.DB.ListProjects(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, p := range projects {
		if len(p.ProtectedBranches()) == 0 {
			continue
		}
		err := s.convertProtected(ctx, p)
		var status gatewayStatus
		switch {
		case err == nil:
		case errors.As(err, &status) && status == http.StatusNotFound:
			log.Printf("banyand console: %s: protected list left as it is, the gateway holds no such repository", p.RepoUID)
		default:
			failed = append(failed, fmt.Errorf("%s: %w", p.RepoUID, err))
		}
	}
	return errors.Join(failed...)
}

// conversionRule is the rule a listed name becomes: the rule's defaults
// (docs/design/branch-protection.md §2), written out so the conversion
// does not move with a later default.
var conversionRule = map[string]any{
	"direct_push": "owner", "delete": "none", "force_push": false, "approvals": 1,
}

// convertProtected converts one project: the rules first, the emptying
// last, so an interruption leaves the names on the list rather than
// unprotected.
func (s *Server) convertProtected(ctx context.Context, p Node) error {
	ruled, err := s.gatewayRuledBranches(ctx, p.RepoUID)
	if err != nil {
		return err
	}
	for _, branch := range p.ProtectedBranches() {
		if ruled[branch] {
			continue
		}
		if err := s.gatewayCall(ctx, http.MethodPut, "/api/v1/repos/"+p.RepoUID+"/branch-rules/"+branch, conversionRule, nil); err != nil {
			return err
		}
	}
	return s.DB.SetProtected(ctx, p.ID, nil)
}

// gatewayRuledBranches answers which root branches of the repository carry
// a rule on the gateway.
func (s *Server) gatewayRuledBranches(ctx context.Context, uid string) (map[string]bool, error) {
	var out struct {
		Rules []struct {
			Branch string `json:"branch"`
			Anchor string `json:"anchor"`
		} `json:"rules"`
	}
	if err := s.gatewayCall(ctx, http.MethodGet, "/api/v1/repos/"+uid+"/branch-rules", nil, &out); err != nil {
		return nil, err
	}
	ruled := map[string]bool{}
	for _, r := range out.Rules {
		if r.Anchor == "/" {
			ruled[r.Branch] = true
		}
	}
	return ruled, nil
}

// gatewayCall is one request to the gateway as the console's service
// identity (docs/web/console.md §5) — an administrator there, so the
// rules are the console's to write. out, when not nil, takes the answer's
// JSON; a status other than 200 is the error.
func (s *Server) gatewayCall(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Gateway+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(s.Secret, serviceUser, time.Now()))
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return gatewayStatus(resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// gatewayStatus is the gateway's answer to a call that was not 200.
type gatewayStatus int

func (s gatewayStatus) Error() string { return fmt.Sprintf("gateway answered %d", s) }

// kick tells the gateway to drop its cached snapshot so the next decision
// re-syncs (management changes take effect immediately, not one TTL later).
// Synchronous — mutations are low-rate, and callers expect the grant they
// just made to hold on the very next git command. The kick is vouched with
// the shared secret, the way the gateway's call for the snapshot is: the
// face is the console's alone.
func (s *Server) kick() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Gateway+"/internal/authz/refresh", nil)
	if err != nil {
		return
	}
	req.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(s.Secret, serviceUser, time.Now()))
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		// Not fatal — the next decision re-syncs after the TTL — but a
		// gateway that no longer takes the kick is worth a line in the log.
		log.Printf("banyand console: gateway answered %d to the policy refresh", resp.StatusCode)
	}
}
