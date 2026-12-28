// FilePanel.tsx — one file's content panel under the tree browser: the
// plain BlobView by default, the Monaco editor as a toggle (full
// tokenization), and an edit mode that commits through the server-side
// assembly (blob upload + POST /api/v1/commit) — the same publish path the
// thin CLI rides, so every protection applies unchanged. Where the viewer
// may not commit to the branch directly (its rule's circle, the viewer's
// standing), the edit defaults to a new branch and a merge request
// (docs/design/branch-protection.md §8). Monaco is code-split behind the
// toggle.
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery } from "@tanstack/react-query";
import { lazy, Suspense, useState, type ReactNode } from "react";
import { commitFileEdit, EDIT_CAP } from "../api/commitEdit";
import { branchNameOk, branchRules, commitViaMergeRequest, mayCommitDirectly, repoOwner, suggestBranch } from "../api/branchrules";
import { useT } from "../i18n";
import { BlobView, looksBinary } from "./Blob";
import { ErrorBox, Spinner } from "./ui";
import { useMutationError } from "../useMutationError";

const CodeEditor = lazy(() => import("./CodeEditor").then((m) => ({ default: m.CodeEditor })));

export function FilePanel({
  repo,
  sub = "",
  branch,
  headOid,
  path,
  name,
  bytes,
  size,
  onSaved,
}: {
  repo: string;
  sub?: string; // the directory the file is read at ("" — the repository's own)
  branch: string;
  headOid: string;
  path: string;
  name: string;
  bytes: Uint8Array;
  size: number;
  // onSaved hears the merge request's iid when the edit went through one,
  // 0 for a direct commit. The page holds the notice: its refresh after a
  // save remounts this panel.
  onSaved: (openedMergeRequest: number) => void;
}): ReactNode {
  const t = useT();
  const [monacoView, setMonacoView] = useState(false);
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState("");
  const [message, setMessage] = useState("");
  const [error, onError, clearError] = useMutationError();
  // Where the commit goes: null until the viewer picks — until then the
  // rule decides (a branch they may not commit to starts on the request
  // route).
  const [picked, setPicked] = useState<"direct" | "request" | null>(null);
  const [newBranch, setNewBranch] = useState("");

  const rules = useQuery({ queryKey: queryKeys.branchRules(repo), queryFn: () => branchRules(repo), retry: false, enabled: editing });
  const owner = useQuery({ queryKey: queryKeys.repoOwner(repo), queryFn: () => repoOwner(repo), retry: false, enabled: editing });
  const mayDirect = mayCommitDirectly(rules.data, branch, owner.data?.viewer_rank, sub ? `${sub}/${path}`.replace(/\/+/g, "/") : path);
  // Only a standing the server stated closes the direct route; when it
  // could not say, the choice stays the viewer's and the server refuses.
  const directClosed = owner.isSuccess && !mayDirect;
  const route = picked ?? (mayDirect ? "direct" : "request");
  const checking = rules.isPending || owner.isPending;

  const editable = !looksBinary(bytes) && bytes.length <= EDIT_CAP && !!branch && !!headOid;
  const text = new TextDecoder("utf-8", { fatal: false }).decode(bytes);

  const save = useMutation({
    mutationFn: async (): Promise<number> => {
      const commitMessage = message.trim() || `edit ${path}`;
      if (route === "request") {
        const target = newBranch.trim() || suggestBranch(path);
        if (!branchNameOk(target)) throw new Error(t("a branch name is one word: no spaces, no slashes."));
        const mr = await commitViaMergeRequest({ repo, target: branch, branch: target, base: headOid, path, content: draft, message: commitMessage, sub: sub || undefined });
        return mr.iid;
      }
      await commitFileEdit({ repo, branch, base: headOid, path, content: draft, message: commitMessage, sub: sub || undefined });
      return 0;
    },
    onSuccess: (iid) => {
      setEditing(false);
      setPicked(null);
      clearError();
      onSaved(iid);
    },
    onError,
  });

  return (
    <div className="file-panel">
      <div className="file-panel-bar">
        <span className="muted mono">{path}</span>
        <span className="spacer" />
        {!editing && !looksBinary(bytes) && (
          <button className="btn ghost" onClick={() => setMonacoView((v) => !v)}>
            {monacoView ? t("plain view") : t("editor view")}
          </button>
        )}
        {!editing && editable && (
          <button
            className="btn"
            onClick={() => {
              setDraft(text);
              setEditing(true);
              setMessage("");
              clearError();
            }}
          >
            {t("edit")}
          </button>
        )}
      </div>
      {error && <ErrorBox error={error} raw />}
      {editing ? (
        <>
          <Suspense fallback={<Spinner label={t("loading editor…")} />}>
            <CodeEditor path={name} value={draft} readOnly={false} onChange={setDraft} height="55vh" />
          </Suspense>
          <form
            className="edit-commit"
            onSubmit={(e) => {
              e.preventDefault();
              save.mutate();
            }}
          >
            <select aria-label={t("where the commit goes")} value={route} disabled={checking || save.isPending} onChange={(e) => setPicked(e.target.value as "direct" | "request")}>
              <option value="direct" disabled={directClosed}>
                {t("commit to {0}", branch)}
              </option>
              <option value="request">{t("new branch + merge request")}</option>
            </select>
            {route === "request" && (
              <input
                aria-label={t("new branch")}
                placeholder={t("new branch: {0}", suggestBranch(path))}
                value={newBranch}
                onChange={(e) => setNewBranch(e.target.value)}
              />
            )}
            <input
              placeholder={t("commit message (default: edit {0})", path)}
              value={message}
              onChange={(e) => setMessage(e.target.value)}
            />
            <button className="btn primary" type="submit" disabled={save.isPending || checking}>
              {route === "request" ? t("open a merge request to {0}", branch) : t("commit to {0}", branch)}
            </button>
            <button className="btn ghost" type="button" onClick={() => setEditing(false)} disabled={save.isPending}>
              {t("cancel")}
            </button>
          </form>
          {route === "request" && (
            <p className="muted">
              {directClosed
                ? t("{0} takes your change through a merge request: the edit lands on the new branch, the request targets {0}.", branch)
                : t("the edit lands on the new branch and the request targets {0}.", branch)}
            </p>
          )}
          <p className="muted">
            {t("commits through the server-side assembly (the thin CLI's publish path) — branch protections apply.")}
          </p>
        </>
      ) : monacoView && !looksBinary(bytes) ? (
        <Suspense fallback={<Spinner label={t("loading editor…")} />}>
          <CodeEditor path={name} value={text} readOnly height="60vh" />
        </Suspense>
      ) : (
        <BlobView name={name} bytes={bytes} size={size} />
      )}
    </div>
  );
}
