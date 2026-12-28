// MergeRequestsPage.tsx — the repo's merge-request list at
// /r/:repo/-/merge_requests (the /-/ reserved separator — shareable URLs,
// IIDs never reused). Open/merged/closed filtering via the state tabs; the
// new-request form picks from the advertised branches. Under
// /-/subtrees/<dir> it is the directory's (docs/design/subtree-parity.md
// §4, §6): the list and the open carry sub and the branches are the
// directory's; the repository's own list spans every directory and names
// each directory's request by it.
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router-dom";
import { useState, type ReactNode } from "react";
import { branchesOf, listRefs } from "../api/gitrefs";
import { listMergeRequests, openMergeRequest } from "../api/mergerequests";
import { ErrorBox, Pill, Spinner, shortOid, whenStr } from "../components/ui";
import { useMergeRequestBase, useRepoBase, useRepoId, useSub } from "../repo";
import { subtreeBase } from "../subtree";
import { useT } from "../i18n";
import { useMutationError } from "../useMutationError";

const STATES = ["open", "merged", "closed"] as const;

export function MergeRequestsPage(): ReactNode {
  const t = useT();
  const repo = useRepoId();
  const repoBase = useRepoBase();
  const base = useMergeRequestBase();
  const sub = useSub();
  const [params, setParams] = useSearchParams();
  const state = (params.get("state") || "open") as (typeof STATES)[number];
  const qc = useQueryClient();
  const [source, setSource] = useState("");
  const [target, setTarget] = useState("");
  const [title, setTitle] = useState("");
  const [error, onError, clearError, setError] = useMutationError();

  const mergeRequests = useQuery({ queryKey: queryKeys.mergeRequests(repo, state, sub), queryFn: () => listMergeRequests(repo, state, sub), retry: false });
  const refs = useQuery({ queryKey: queryKeys.refs(repo, sub), queryFn: () => listRefs(repo, sub), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });

  const create = useMutation({
    mutationFn: () => openMergeRequest(repo, { source, target, title, sub: sub || undefined }),
    onSuccess: (mergeRequest) => {
      setTitle("");
      clearError();
      qc.invalidateQueries({ queryKey: queryKeys.mergeRequests(repo) });
      window.location.hash = ""; // stay; the list refreshes and the new row links on
      void mergeRequest;
    },
    onError,
  });

  // A list that spans the repository names a directory's request by its
  // directory (/lib!7) and opens it on that directory's page; a directory's
  // own list needs neither — every row there is the directory's.
  const elsewhere = (m: { anchor?: string }): string => (sub === "" && m.anchor && m.anchor !== "/" ? m.anchor : "");
  const labelOf = (m: { iid: number; anchor?: string }): string => (elsewhere(m) ? `${elsewhere(m)}!${m.iid}` : `!${m.iid}`);
  const pageOf = (m: { iid: number; anchor?: string }): string =>
    elsewhere(m) ? `${subtreeBase(repoBase, elsewhere(m))}/merge_requests/${m.iid}` : `${base}/${m.iid}`;

  return (
    <>
      <h1>
        {t("Merge Requests")} · <code>{repo}{sub}</code>
      </h1>
      <div className="tab-row">
        {STATES.map((s) => (
          <button
            key={s}
            className={"tab" + (s === state ? " active" : "")}
            onClick={() => setParams(s === "open" ? {} : { state: s })}
          >
            {t(s)}
          </button>
        ))}
      </div>

      <details className="merge-request-new">
        <summary>{t("new merge request")}</summary>
        <form
          className="create-branch"
          onSubmit={(e) => {
            e.preventDefault();
            setError("");
            if (!source || !target || !title.trim()) {
              setError(t("source, target and title are required"));
              return;
            }
            create.mutate();
          }}
        >
          <select value={source} onChange={(e) => setSource(e.target.value)}>
            <option value="">{t("source branch…")}</option>
            {branches.map((b) => (
              <option key={b.name} value={b.name}>
                {b.name}
              </option>
            ))}
          </select>
          <span className="muted">→</span>
          <select value={target} onChange={(e) => setTarget(e.target.value)}>
            <option value="">{t("target branch…")}</option>
            {branches.map((b) => (
              <option key={b.name} value={b.name}>
                {b.name}
              </option>
            ))}
          </select>
          <input placeholder={t("title")} value={title} onChange={(e) => setTitle(e.target.value)} />
          <button className="btn" type="submit" disabled={create.isPending}>
            {t("open request")}
          </button>
        </form>
      </details>
      {error && <ErrorBox error={error} />}

      {mergeRequests.isPending && <Spinner />}
      {mergeRequests.isError && <ErrorBox error={mergeRequests.error} />}
      {mergeRequests.isSuccess && (mergeRequests.data || []).length === 0 && (
        <p className="muted pad">{t("no {0} merge requests.", t(state))}</p>
      )}
      {(mergeRequests.data || []).length > 0 && (
        <table>
          <thead>
            <tr>
              <th>!</th>
              <th>{t("title")}</th>
              <th>{t("branches")}</th>
              <th>{t("author")}</th>
              <th>{t("updated")}</th>
            </tr>
          </thead>
          <tbody>
              {(mergeRequests.data || []).map((mergeRequest) => (
                <tr key={mergeRequest.iid}>
                  <td className="mono">{labelOf(mergeRequest)}</td>
                  <td>
                    <Link to={pageOf(mergeRequest)}>{mergeRequest.title}</Link>{" "}
                    {mergeRequest.state !== "open" && <Pill>{t(mergeRequest.state)}</Pill>}
                  </td>
                <td className="mono muted">
                  {mergeRequest.source} → {mergeRequest.target}
                </td>
                <td>{mergeRequest.author}</td>
                <td className="muted" title={String(mergeRequest.updated_at)}>
                  {whenStr(mergeRequest.updated_at)}
                  {mergeRequest.merge_commit ? ` · ${shortOid(mergeRequest.merge_commit)}` : ""}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <p className="muted pad">
        {sub
          ? t(
              "URLs are /r/{0}/-/subtrees{1}/merge_requests/<iid> — IIDs never restart, merged and closed requests keep their links.",
              repo,
              sub,
            )
          : t(
              "URLs are /r/{0}/-/merge_requests/<iid> — IIDs never restart, merged and closed requests keep their links.",
              repo
            )}
      </p>
    </>
  );
}
