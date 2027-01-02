// MergeRequestPage.tsx — one merge request at /r/:repo/-/merge_requests/:iid.
// Shareable by construction: the IID never restarts, an unknown iid answers
// an inline not-found (never a bounce home), and the sub-views ride query
// params — ?tab=overview|diff and ?view=split|unified (view also persists
// to localStorage; the URL wins when present) — so a pasted link opens the
// same view it was shared from. The diff itself is merge-base → source-tip.
// A directory's request has the same page under /-/subtrees/<dir>/
// merge_requests/<iid> (docs/design/subtree-parity.md §6): the iid rides
// the location there, and the record's anchor says where its branches are
// read — the inline edit resolves and commits at that directory.
// ?approve=1 — a chat message's approve link — arms the approval: the
// reader confirms it once the request is in (docs/gateway/service-api.md §3.4).
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { apiText } from "../api/client";
import { DIFF_VIEW_KEY } from "../api/diffview";
import { addMergeRequestComment, approveMergeRequest, closeMergeRequest, getDiscussion, getMergeRequest, mergeMergeRequest, reopenMergeRequest, unapproveMergeRequest } from "../api/mergerequests";
import { Avatar } from "../components/Avatar";
import { MergeRequestDiffTab } from "../components/MergeRequestDiffTab";
import { MergeRequestOverviewTab, type MergeRequestAction } from "../components/MergeRequestOverviewTab";
import { ErrorBox, Pill, Spinner, shortOid, whenStr } from "../components/ui";
import { useSession } from "../session";
import { useRepoBase, useRepoId, useSubtree } from "../repo";
import { useT } from "../i18n";

// One split/unified memory across the diff surfaces (the commit page rides
// the same key); this page keeps the URL ?view= override for shareability.
const VIEW_KEY = DIFF_VIEW_KEY;

/** subOf — the directory a request's branches are read at: its anchor,
 * none for the root's. */
const subOf = (anchor: string | undefined): string => (anchor && anchor !== "/" ? anchor : "");

export function MergeRequestPage(): ReactNode {
  const t = useT();
  const { iid: routeIid = "" } = useParams();
  const subtree = useSubtree();
  const iid = subtree ? subtree.rest : routeIid;
  const repo = useRepoId();
  const base = useRepoBase();
  const [params, setParams] = useSearchParams();
  const tab = params.get("tab") === "diff" ? "diff" : "overview";
  const urlView = params.get("view");
  const view: "split" | "unified" = urlView === "split" || urlView === "unified"
    ? urlView
    : localStorage.getItem(VIEW_KEY) === "unified" ? "unified" : "split";
  const setView = (v: "split" | "unified"): void => {
    localStorage.setItem(VIEW_KEY, v);
    setParams((p) => {
      const next = new URLSearchParams(p);
      next.set("view", v);
      return next;
    });
  };
  const qc = useQueryClient();
  const { info, loading: sessionLoading } = useSession();
  const me = info?.user || "";
  // The inline edit: one file of the change view edited straight onto the
  // source branch (Monaco, code-split); the diff and mergeability recompute
  // the moment the commit lands.
  const [editingPath, setEditingPath] = useState("");

  const mergeRequest = useQuery({ queryKey: queryKeys.mergeRequest(repo, iid), queryFn: () => getMergeRequest(repo, iid), retry: false });
  const view0 = mergeRequest.data;

  // The discussion ledger + approval events — the timeline's data set.
  const discussion = useQuery({
    queryKey: queryKeys.mergeRequestDiscussion(repo, iid),
    queryFn: () => getDiscussion(repo, iid),
    enabled: !!view0,
    retry: false,
  });
  const comment = useMutation({
    mutationFn: (a: { body: string; path?: string; side?: "old" | "new"; line?: number; parentID?: number }) =>
      addMergeRequestComment(repo, iid, {
        body: a.body,
        path: a.path,
        side: a.side,
        line: a.line,
        parent_id: a.parentID || 0,
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: queryKeys.mergeRequestDiscussion(repo, iid) });
      qc.invalidateQueries({ queryKey: queryKeys.mergeRequest(repo, iid) });
    },
  });

  const diff = useQuery({
    queryKey: queryKeys.diffBrowser(repo, iid, view0?.merge_base, view0?.source_tip),
    enabled: tab === "diff" && !!view0 && view0.state === "open" && !!view0.merge_base,
    queryFn: (): Promise<string> =>
      apiText(
        `/api/v1/diff?repo=${encodeURIComponent(repo)}&from=${view0?.merge_base}&to=${view0?.source_tip}`,
      ),
    retry: false,
  });

  const invalidate = (): void => {
    qc.invalidateQueries({ queryKey: queryKeys.mergeRequest(repo, iid) });
    qc.invalidateQueries({ queryKey: queryKeys.mergeRequests(repo) });
  };
  const act = useMutation({
    mutationFn: async (what: MergeRequestAction) => {
      const msg = what === "merge" && view0?.state === "open" ? window.prompt(t("merge commit message (empty = default)")) ?? null : undefined;
      if (what === "merge" && msg === null) return; // cancelled
      if (what === "approve") await approveMergeRequest(repo, iid);
      if (what === "unapprove") await unapproveMergeRequest(repo, iid);
      if (what === "merge") await mergeMergeRequest(repo, iid, msg || "");
      if (what === "close") await closeMergeRequest(repo, iid);
      if (what === "reopen") await reopenMergeRequest(repo, iid);
    },
    onSuccess: invalidate,
  });
  const err = act.error ? (act.error instanceof Error ? act.error.message : String(act.error)) : "";

  // A link with ?approve=1 arms the approval: once the request and the
  // reader's session are in, and the page is in front of the reader, they
  // are asked to confirm it; the parameter is dropped once asked — yes or
  // no — so a refresh does not ask again. A closed request, or one the
  // reader approved already, is only opened; a request that does not load
  // keeps the link as it is — nothing was asked.
  const approveArmed = params.get("approve") === "1";
  // A confirm in a tab the reader is not looking at would ask them to
  // approve a page they cannot see: the ask waits for the page to show.
  const [shown, setShown] = useState(() => document.visibilityState === "visible");
  useEffect(() => {
    const onVisibility = (): void => setShown(document.visibilityState === "visible");
    document.addEventListener("visibilitychange", onVisibility);
    return () => document.removeEventListener("visibilitychange", onVisibility);
  }, []);
  // One ask per request: a second link followed inside the page — the
  // router keeps this component — asks for the request it names.
  const askedFor = useRef("");
  useEffect(() => {
    if (!approveArmed || !view0 || sessionLoading || !shown) return;
    const key = `${repo}!${iid}`;
    if (askedFor.current === key) return;
    askedFor.current = key;
    setParams(
      (p) => {
        const next = new URLSearchParams(p);
        next.delete("approve");
        return next;
      },
      { replace: true },
    );
    if (view0.state === "open" && !view0.approvals?.includes(me) && window.confirm(t("approve !{0}?", iid))) {
      act.mutate("approve");
    }
  }, [approveArmed, view0, sessionLoading, shown, me, repo, iid, t, setParams, act]);

  if (mergeRequest.isPending) return <Spinner />;
  if (mergeRequest.isError) {
    const msg = mergeRequest.error instanceof Error ? mergeRequest.error.message : String(mergeRequest.error);
    return (
      <>
        <h1>
          !{iid} · <code>{repo}</code>
        </h1>
        {/not found|404/i.test(msg) ? (
          <p className="muted pad">{t("no merge request !{0} in {1} — IIDs are never reused, so this link points at nothing.", iid, repo)}</p>
        ) : (
          <ErrorBox error={mergeRequest.error} />
        )}
      </>
    );
  }

  const open = view0?.state === "open";
  const approvedByMe = !!view0?.approvals?.includes(me);
  // The target rule's count is the bar (docs/design/branch-protection.md
  // §4); no rule, no bar.
  const approvalsNeeded = view0?.rule_level ? view0.required_approvals : 0;
  const approvalsMet = !approvalsNeeded || (view0?.approvals?.length ?? 0) >= approvalsNeeded;
  const blocking = view0?.blocking || [];
  const blocked = open && blocking.length > 0;
  const sub = subOf(view0?.anchor);

  return (
    <>
      {/* the identity card (the v3 mockup's hero): title, state, the
          branch pair and the author line over the dot grid and the glow */}
      <div className="mr-hero">
        <h1>
          !{view0?.iid} {view0?.title} {view0 && <Pill tone={open ? "warn" : "normal"}>{t(view0.state)}</Pill>}
        </h1>
        <p className="muted">
          <Avatar name={view0?.author || "?"} size={20} /> <code>{repo}{sub}</code> · <span className="mono">{view0?.source} → {view0?.target}</span> · {t("opened by {0}", view0?.author || "")}{" "}
          {whenStr(view0?.created_at)}
          {view0?.merge_commit && (
            <>
              {" "}·{" "}
              {t(
                "merged as {0} by {1}",
                <Link className="mono" to={`${base}/commit/${view0.merge_commit}`}>
                  {shortOid(view0.merge_commit)}
                </Link>,
                view0.merged_by
              )}
            </>
          )}
        </p>
        {view0?.description && <p className="mergeRequest-desc">{view0.description}</p>}
      </div>
      {err && <ErrorBox error={err} />}

      <div className="tab-row">
        <button className={"tab" + (tab === "overview" ? " active" : "")} onClick={() => setParams((p) => { const n = new URLSearchParams(p); n.delete("tab"); return n; })}>
          {t("overview")}
        </button>
        <button className={"tab" + (tab === "diff" ? " active" : "")} onClick={() => setParams((p) => { const n = new URLSearchParams(p); n.set("tab", "diff"); return n; })}>
          {t("changes")}
        </button>
      </div>

      {tab === "diff" && (
        <MergeRequestDiffTab
          repo={repo}
          sub={sub}
          iid={iid}
          view0={view0}
          me={me}
          open={open}
          view={view}
          onViewChange={setView}
          editingPath={editingPath}
          onEdit={setEditingPath}
          diffPending={diff.isPending}
          diffError={diff.isError ? diff.error : null}
          diffData={diff.data}
          discussion={discussion.data}
          commentPending={comment.isPending}
          commentError={comment.error}
          onComment={(a) => comment.mutate(a)}
          onInvalidate={invalidate}
        />
      )}

      {tab === "overview" && (
        <MergeRequestOverviewTab
          repo={repo}
          iid={iid}
          view0={view0}
          discussion={discussion.data}
          me={me}
          open={open}
          approvedByMe={approvedByMe}
          approvalsNeeded={approvalsNeeded}
          approvalsMet={approvalsMet}
          blocking={blocking}
          blocked={blocked}
          actPending={act.isPending}
          onAct={(what) => act.mutate(what)}
          onInvalidate={invalidate}
        />
      )}
    </>
  );
}
