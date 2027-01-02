// mergerequests.go — the merge-request API face (docs/design/merge-requests.md):
// /api/v1/repos/<repo>/merge-requests[/<iid>[/<action>]], the branch
// protection rules at /api/v1/repos/<repo>/branch-rules[/<branch>], and
// the workspace-wide list at /api/v1/merge-requests (the console sidebar's
// cross-repo view). Read routes answer whoever may fetch the repository;
// every mutation needs push rank. A target under a branch rule takes the merge
// request as its declared way in: any developer merges, and the rule's
// approvals are the gate (the service counts them, docs/design/branch-protection.md
// §4). A target without a rule takes the policy's own answer for that
// branch name. The
// direct writes — commit, ref CAS, sync — ask the rule the same question
// the git wire does (ruleRefusal).
package rpc

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/notify"
)

// actingUser answers the caller's username. The nil-policy dev plane has
// no identities — "local" stands in (the same shape the dev-mode push path
// serves); anonymous callers on an authed plane are rejected.
func (s *Server) actingUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.Auth == nil {
		return "local", true
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() {
		writeErr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "login first")
		return "", false
	}
	return id.User, true
}

// subAnchor reads a request's sub as an anchor; ok is false for a malformed
// one, which the service refuses with its own message.
func subAnchor(sub string) (anchor model.AnchorPath, ok bool) {
	if sub == "" {
		return model.RootAnchor, true
	}
	anchor, err := model.ParseAnchorPath(sub)
	return anchor, err == nil
}

// ruleRefusal answers why a branch rule refuses the caller's write to the
// timeline (anchor, branch) — "" when it may go on — and whether a rule is
// set on the timeline's chain at all, which the callers that act for an
// administrator need: a rule asks the force of them too (handleRefs). The
// rule asked is the chain's, composed (docs/design/branch-protection.md §3),
// so a directory's write is judged by the root's rule too. It is the API's
// twin of the git wire's gate (§4): the caller has cleared requirePush by
// now, so they are at least a developer, the owner question raises that to
// owner, and a service administrator stands above the rules. The dev plane
// has no identity: everybody is a developer. A rule store that cannot be
// read is an error, never a pass.
func (s *Server) ruleRefusal(r *http.Request, repo string, anchor model.AnchorPath, branch string, w meta.Write) (string, bool, error) {
	if branch == "" {
		return "", false, nil
	}
	rules, err := s.rulesOf(r, repo)
	if err != nil {
		return "", false, err
	}
	refusal, ruled := s.rulesRefusal(r, rules, repo, anchor, branch, w)
	return refusal, ruled, nil
}

// rulesOf reads a repository's rules for matching; a metadata plane that
// keeps none answers an empty set.
func (s *Server) rulesOf(r *http.Request, repo string) (*meta.RuleSet, error) {
	rs, _ := s.Meta.(meta.BranchRuleStore)
	return meta.LoadRules(r.Context(), rs, repo)
}

// rulesRefusal judges a write on rules already read — for the caller that
// asks the set something else first (handleRefs: whether the timeline is
// ruled, before it pays for the ancestry test).
func (s *Server) rulesRefusal(r *http.Request, rules *meta.RuleSet, repo string, anchor model.AnchorPath, branch string, w meta.Write) (refusal string, ruled bool) {
	rule, has := rules.Effective(anchor, branch)
	if !has {
		return "", false
	}
	var id auth.Identity
	if s.Auth != nil {
		id = s.Auth.Identify(r)
	}
	admin, rank := auth.WriteRank(s.Auth, id, repo)
	if admin {
		return "", true
	}
	return rule.Judge(rank, w), true
}

// refuseRule answers the 403 a write a branch rule refused
// (docs/design/branch-protection.md §5): BRANCH_PROTECTED, the sentence
// the git face prints too, and data naming the repository, the ref, the
// anchor and the row that refused. The git wire has no envelope — its
// report line is the sentence alone.
func (s *Server) refuseRule(w http.ResponseWriter, repo, ref string, anchor model.AnchorPath, branch, reason string) {
	writeJSON(w, http.StatusForbidden, errEnvelope{Error: errBody{
		Code:    "BRANCH_PROTECTED",
		Message: branch + ": " + meta.RefusalText(reason),
		Data:    map[string]string{"repo": repo, "ref": ref, "anchor": string(anchor), "reason": reason},
	}})
}

// handleMergeRequestsAll serves GET /api/v1/merge-requests — the
// workspace-wide list behind the console sidebar's merge-requests item:
// every request across the repos the caller can see, newest update first.
// Ledger fields only — mergeability is a per-request computation (merge
// base + tree merge) and stays on the detail page.
func (s *Server) handleMergeRequestsAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "merge requests not available on this deployment's metadata plane")
		return
	}
	repos, err := s.Svc.ListRepos(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	state := r.URL.Query().Get("state")
	rows := make([]stakeRow, 0, len(repos))
	for _, repo := range repos {
		rows = append(rows, stakeRow{ID: repo.ID, Owner: repo.Owner})
	}
	stake := s.stakes(r, rows)
	out := []meta.MergeRequestInfo{}
	for _, repo := range repos {
		if !stake[repo.ID] {
			continue // a repository the caller has no stake in is not listed
		}
		mergeRequests, err := st.ListMergeRequests(r.Context(), repo.ID, state)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		out = append(out, mergeRequests...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	writeJSON(w, http.StatusOK, map[string]any{"merge_requests": out})
}

// handleMergeRequests serves the repo's merge request collection and per-request
// actions. parts is the path after /api/v1/repos/ (["<repo>",
// "merge-requests", ...]).
func (s *Server) handleMergeRequests(w http.ResponseWriter, r *http.Request, parts []string) {
	repo := parts[0]
	if !s.requireFetch(w, r, repo, "") {
		return
	}
	rest := parts[2:] // iid / action segments; empty = the collection
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet: // list
		s.mrList(w, r, repo)
	case len(rest) == 0 && r.Method == http.MethodPost: // open
		s.mrOpen(w, r, repo)
	case len(rest) == 1 && r.Method == http.MethodGet: // detail
		s.mrDetail(w, r, repo, rest[0])
	case len(rest) == 2 && rest[1] == "approve" && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
		s.mrApprove(w, r, repo, rest[0])
	case len(rest) == 2 && rest[1] == "comments" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		s.mrComments(w, r, repo, rest[0])
	case len(rest) == 4 && rest[1] == "comments" && rest[3] == "resolve" && r.Method == http.MethodPost:
		s.mrCommentResolve(w, r, repo, rest[0], rest[2])
	case len(rest) == 2 && rest[1] == "review" && r.Method == http.MethodPost:
		s.mrReview(w, r, repo, rest[0])
	case len(rest) == 2 && rest[1] == "merge" && r.Method == http.MethodPost:
		s.mrMerge(w, r, repo, rest[0])
	case len(rest) == 2 && (rest[1] == "close" || rest[1] == "reopen") && r.Method == http.MethodPost:
		s.mrCloseOrReopen(w, r, repo, rest[0], rest[1])
	default:
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "want /repos/<repo>/merge-requests[/<iid>[/approve|merge|close|reopen|comments[/<id>/resolve]|review]]")
	}
}

func (s *Server) mrList(w http.ResponseWriter, r *http.Request, repo string) {
	// sub picks one anchor's requests: a path that directory's, "/" the root
	// repository's, absent every anchor's — the record's anchor says which
	// (docs/design/subtree-parity.md §4).
	mergeRequests, err := s.Svc.ListMergeRequestsAt(r.Context(), repo, r.URL.Query().Get("sub"), r.URL.Query().Get("state"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	mergeRequests = nonNil(mergeRequests)
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "merge_requests": mergeRequests})
}

func (s *Server) mrOpen(w http.ResponseWriter, r *http.Request, repo string) {
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Source      string `json:"source"`
		Target      string `json:"target"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Sub         string `json:"sub"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	// The request is opened at sub's anchor: a subtree's merge request. The
	// contract carries sub in the body; the query string is accepted too, as
	// the design spells it.
	sub := req.Sub
	if sub == "" {
		sub = r.URL.Query().Get("sub")
	}
	if !s.requirePush(w, r, repo, sub, "") {
		return
	}
	mergeRequest, err := s.Svc.OpenMergeRequest(r.Context(), repo, sub, req.Source, req.Target, req.Title, req.Description, user)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.emitFor(r, notify.Created, repo, mergeRequest.IID, "", "")
	writeJSON(w, http.StatusCreated, mergeRequest)
}

func (s *Server) mrDetail(w http.ResponseWriter, r *http.Request, repo, rawIid string) {
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	view, err := s.Svc.MergeRequestDetail(r.Context(), repo, iid)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// mrAnchor is the subtree a merge request belongs to, "" at the root: the
// write doors below judge their push permission at it, as the opener does. A
// request that cannot be read answers "", and the door's own read refuses.
func (s *Server) mrAnchor(r *http.Request, repo string, iid int64) string {
	_, anchor, err := s.Svc.MergeRequestTarget(r.Context(), repo, iid)
	if err != nil || anchor.IsRoot() {
		return ""
	}
	return string(anchor)
}

func (s *Server) mrApprove(w http.ResponseWriter, r *http.Request, repo, rawIid string) {
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	if !s.requirePush(w, r, repo, s.mrAnchor(r, repo, iid), "") {
		return
	}
	if r.Method == http.MethodPost {
		if err := s.Svc.ApproveMergeRequest(r.Context(), repo, iid, user, time.Now().Unix()); err != nil {
			writeServiceErr(w, err)
			return
		}
		s.emitFor(r, notify.Approved, repo, iid, "", "")
	} else if err := s.Svc.UnapproveMergeRequest(r.Context(), repo, iid, user); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) mrComments(w http.ResponseWriter, r *http.Request, repo, rawIid string) {
	// The discussion ledger (docs/design/merge-requests.md §review):
	// GET answers the timeline's data set (ledger + timestamped
	// approvals) behind the detail route's read posture; POST appends a
	// comment or reply at push rank — the same floor the merge request's own
	// creation demands.
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		comments, approvals, err := s.Svc.MergeRequestDiscussion(r.Context(), repo, iid)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		comments = nonNil(comments)
		writeJSON(w, http.StatusOK, map[string]any{"comments": comments, "approval_events": approvals})
		return
	}
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	if !s.requirePush(w, r, repo, s.mrAnchor(r, repo, iid), "") {
		return
	}
	var req struct {
		Body     string `json:"body"`
		Path     string `json:"path"`
		Side     string `json:"side"`
		Line     int    `json:"line"`
		ParentID int64  `json:"parent_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	c, err := s.Svc.AddMergeRequestComment(r.Context(), repo, iid, user, req.Body, req.Path, req.Side, req.Line, req.ParentID)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.emitFor(r, notify.Commented, repo, iid, c.Body, s.replyToAuthor(r, repo, iid, c.ParentID))
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) mrCommentResolve(w http.ResponseWriter, r *http.Request, repo, rawIid, rawID string) {
	// Resolve/unresolve a thread head (replies refuse in the service).
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	if !s.requirePush(w, r, repo, s.mrAnchor(r, repo, iid), "") {
		return
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "comment id must be a positive integer")
		return
	}
	var req struct {
		Resolved bool `json:"resolved"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if err := s.Svc.ResolveMergeRequestComment(r.Context(), repo, iid, id, user, req.Resolved); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) mrReview(w http.ResponseWriter, r *http.Request, repo, rawIid string) {
	// The conclusion bar's submission: verdict approve|request-changes|
	// comment plus an optional body. Push rank here too — a verdict is
	// a stronger statement than a remark.
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	if !s.requirePush(w, r, repo, s.mrAnchor(r, repo, iid), "") {
		return
	}
	var req struct {
		Verdict string `json:"verdict"`
		Body    string `json:"body"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	c, err := s.Svc.SubmitMergeRequestReview(r.Context(), repo, iid, user, req.Verdict, req.Body)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.emitFor(r, notify.Reviewed, repo, iid, reviewNote(c), "")
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) mrMerge(w http.ResponseWriter, r *http.Request, repo, rawIid string) {
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	// The merge gate: a branch rule makes the merge request the target's
	// declared way in — any developer merges, and the rule's approvals
	// are the gate the service counts. A target without a rule takes the
	// policy's own answer for that branch name (the target-aware
	// CanPush: a plain name is any developer's, a personal branch its
	// owner's).
	target, anchor, err := s.Svc.MergeRequestTarget(r.Context(), repo, iid)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	gate := target
	if rs, ok := s.Meta.(meta.BranchRuleStore); ok {
		_, has, rerr := rs.BranchRuleOf(r.Context(), repo, anchor, target)
		if rerr != nil {
			// A rule store that cannot be read is an error, never a
			// pass (ruleRefusal's rule): read as "no rule" here, the
			// merge would clear the rank gate as an ordinary branch.
			writeServiceErr(w, rerr)
			return
		}
		if has {
			gate = "" // any developer; the approval count is the gate
		}
	}
	sub := ""
	if !anchor.IsRoot() {
		sub = string(anchor)
	}
	if !s.requirePush(w, r, repo, sub, gate) {
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) // optional body
	}
	mergeRequest, err := s.Svc.MergeMergeRequest(r.Context(), repo, iid, user, req.Message, time.Now().Unix())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.tips.drop(repo)
	s.emitFor(r, notify.Merged, repo, iid, "", "")
	writeJSON(w, http.StatusOK, mergeRequest)
}

func (s *Server) mrCloseOrReopen(w http.ResponseWriter, r *http.Request, repo, rawIid, action string) {
	iid, ok := parseIid(w, rawIid)
	if !ok {
		return
	}
	if !s.requirePush(w, r, repo, s.mrAnchor(r, repo, iid), "") {
		return
	}
	var mergeRequest meta.MergeRequestInfo
	var err error
	if action == "close" {
		mergeRequest, err = s.Svc.CloseMergeRequest(r.Context(), repo, iid, time.Now().Unix())
	} else {
		mergeRequest, err = s.Svc.ReopenMergeRequest(r.Context(), repo, iid, time.Now().Unix())
	}
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	if action == "close" { // a reopened request is its author's own news
		s.emitFor(r, notify.Closed, repo, iid, "", "")
	}
	writeJSON(w, http.StatusOK, mergeRequest)
}

// handleBranchRules serves the protection rules
// (docs/design/branch-protection.md §6, §8): whoever has a stake in the
// repository reads (fetch permission, or the owner's or an administrator's
// standing); the repository owner and the service administrators write —
// whoever may push a protected branch directly is whoever decides what
// protects it.
//
//	GET    /repos/<repo>/branch-rules[?sub=/dir]
//	PUT    /repos/<repo>/branch-rules/<branch>[?sub=/dir]    the whole rule
//	PATCH  /repos/<repo>/branch-rules/<branch>[?sub=/dir]    only what it names
//	DELETE /repos/<repo>/branch-rules/<branch>[?sub=/dir]
//
// sub names the timeline: empty is the root repository's, a directory path
// is that directory's own. Everything after the marker is the branch name
// — a name may carry slashes (release/v2), and no other sub-route lives
// below, so the whole tail addresses the branch unambiguously. An unknown
// repository answers 404.
func (s *Server) handleBranchRules(w http.ResponseWriter, r *http.Request, parts []string) {
	repo := parts[0]
	rs, ok := s.Meta.(meta.BranchRuleStore)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "NO_STORE", "branch rules not available")
		return
	}
	if _, err := s.Meta.GetRepo(r.Context(), repo); err != nil {
		writeServiceErr(w, err)
		return
	}
	if !s.actingRead(w, r) {
		return
	}
	anchor, ok := subAnchor(r.URL.Query().Get("sub"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "sub: want a directory path such as /lib")
		return
	}
	branch := ""
	if len(parts) >= 3 {
		branch = strings.Join(parts[2:], "/")
	}
	switch {
	case len(parts) == 2 && r.Method == http.MethodGet:
		s.branchRulesList(w, r, rs, repo, anchor)
	case branch != "" && r.Method == http.MethodPut:
		s.branchRulePut(w, r, rs, repo, anchor, branch)
	case branch != "" && r.Method == http.MethodPatch:
		s.branchRulePatch(w, r, rs, repo, anchor, branch)
	case branch != "" && r.Method == http.MethodDelete:
		s.branchRuleDelete(w, r, rs, repo, anchor, branch)
	default:
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "want /repos/<repo>/branch-rules[/<branch>]")
	}
}

func (s *Server) branchRulesList(w http.ResponseWriter, r *http.Request, rs meta.BranchRuleStore, repo string, anchor model.AnchorPath) {
	rules, err := rs.BranchRules(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	if !anchor.IsRoot() {
		own := make([]meta.BranchRule, 0, len(rules))
		for _, rule := range rules {
			if rule.Anchor == anchor {
				own = append(own, rule)
			}
		}
		rules = own
	}
	rules = nonNil(rules)
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "rules": rules})
}

func (s *Server) branchRulePut(w http.ResponseWriter, r *http.Request, rs meta.BranchRuleStore, repo string, anchor model.AnchorPath, branch string) {
	if !s.requireRepoOwner(w, r, repo, "branch rules") {
		return
	}
	var req ruleBody
	if !decodeBody(w, r, &req) {
		return
	}
	// The whole rule: what the call leaves out takes the rule's default
	// (docs/design/branch-protection.md §2). The store fills direct_push and
	// delete; the count comes from DefaultBranchRule, because zero approvals
	// is a setting the store cannot tell from an unset one — so the default
	// has one home, and every door writes the same rule. The two-level label
	// still stands in for direct_push; a direct_push beside it has to agree
	// with it, which the store checks.
	rule := meta.DefaultBranchRule(repo, anchor, branch)
	if req.Level != nil && *req.Level != "" {
		rule.Level = *req.Level
	}
	if req.DirectPush != nil {
		rule.DirectPush = *req.DirectPush
	}
	if req.Delete != nil {
		rule.Delete = *req.Delete
	}
	rule.ForcePush = req.ForcePush != nil && *req.ForcePush
	if req.Approvals != nil {
		rule.Approvals = *req.Approvals
	}
	s.writeRule(w, r, rs, rule)
}

func (s *Server) branchRulePatch(w http.ResponseWriter, r *http.Request, rs meta.BranchRuleStore, repo string, anchor model.AnchorPath, branch string) {
	if !s.requireRepoOwner(w, r, repo, "branch rules") {
		return
	}
	var req ruleBody
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Level != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "level is read off direct_push: name direct_push, delete, force_push or approvals")
		return
	}
	if req.DirectPush == nil && req.Delete == nil && req.ForcePush == nil && req.Approvals == nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "name a setting to change: direct_push, delete, force_push or approvals")
		return
	}
	// Only a rule that exists: one that does not answers 404, and PUT
	// makes it.
	rule, has, err := rs.BranchRuleOf(r.Context(), repo, anchor, branch)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	if !has {
		where := " at " + string(anchor)
		if anchor.IsRoot() {
			where = ""
		}
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "no rule on "+branch+where)
		return
	}
	if req.DirectPush != nil {
		rule.DirectPush = *req.DirectPush
	}
	if req.Delete != nil {
		rule.Delete = *req.Delete
	}
	if req.ForcePush != nil {
		rule.ForcePush = *req.ForcePush
	}
	if req.Approvals != nil {
		rule.Approvals = *req.Approvals
	}
	s.writeRule(w, r, rs, rule)
}

func (s *Server) branchRuleDelete(w http.ResponseWriter, r *http.Request, rs meta.BranchRuleStore, repo string, anchor model.AnchorPath, branch string) {
	if !s.requireRepoOwner(w, r, repo, "branch rules") {
		return
	}
	if err := rs.DeleteBranchRule(r.Context(), repo, anchor, branch); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ruleBody is what a rule write names. Every field is optional on the wire:
// PUT takes what is left out at the rule's default, PATCH leaves it as it
// is.
type ruleBody struct {
	Level      *string `json:"level"`
	Approvals  *int    `json:"approvals"`
	DirectPush *string `json:"direct_push"`
	Delete     *string `json:"delete"`
	ForcePush  *bool   `json:"force_push"`
}

// writeRule stores a rule and answers it as the store kept it — filled in
// with its defaults, so the caller reads back what it left out.
func (s *Server) writeRule(w http.ResponseWriter, r *http.Request, rs meta.BranchRuleStore, rule meta.BranchRule) {
	if err := rs.PutBranchRule(r.Context(), rule); err != nil {
		writeServiceErr(w, err)
		return
	}
	stored, _, err := rs.BranchRuleOf(r.Context(), rule.Repo, rule.Anchor, rule.Branch)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

// actingRead gates the read routes: authenticated on an authed plane, open
// on the dev plane (the nil-policy behavior every read route keeps).
func (s *Server) actingRead(w http.ResponseWriter, r *http.Request) bool {
	if s.Auth == nil {
		return true
	}
	if s.Auth.Identify(r).Anonymous() {
		writeErr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "login first")
		return false
	}
	return true
}

func parseIid(w http.ResponseWriter, s string) (int64, bool) {
	iid, err := strconv.ParseInt(s, 10, 64)
	if err != nil || iid <= 0 {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "merge request id must be a positive integer")
		return 0, false
	}
	return iid, true
}
