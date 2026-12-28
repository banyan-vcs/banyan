// BranchesPage.tsx — branch management: the list (your filtered view) plus
// create/delete through the same ref CAS a git push rides (POST /api/v1/refs).
// Under /-/subtrees/<dir> they are the directory's (docs/design/subtree-parity.md
// §5): the advertisement is its clone address's and the writes carry sub; a
// branch the root has too is the root's to delete (SHARED_BRANCH).
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { useState, type ReactNode } from "react";
import { branchesOf, listRefs, updateRef } from "../api/gitrefs";
import { ErrorBox, Pill, Spinner, shortOid } from "../components/ui";
import { useRepoBase, useRepoId, useScopeBase, useSub } from "../repo";
import { useT } from "../i18n";
import { useMutationError } from "../useMutationError";

export function BranchesPage(): ReactNode {
  const t = useT();
  const repo = useRepoId();
  const repoBase = useRepoBase();
  const base = useScopeBase();
  const sub = useSub();
  const qc = useQueryClient();
  const [name, setName] = useState("");
  const [from, setFrom] = useState("");
  const [error, onError, clearError, setError] = useMutationError();
  const refs = useQuery({ queryKey: queryKeys.refs(repo, sub), queryFn: () => listRefs(repo, sub), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });

  const invalidate = (): void => {
    qc.invalidateQueries({ queryKey: queryKeys.refs(repo) });
  };
  const create = useMutation({
    mutationFn: async () => {
      // the select defaults to the first row (default branch sorts first)
      const source = branches.find((b) => b.name === from) || branches[0];
      if (!source) throw new Error(t("no source branch to branch from"));
      await updateRef({ repo, sub: sub || undefined, name: `refs/heads/${name}`, old: "", new: source.oid });
    },
    onSuccess: () => {
      setName("");
      clearError();
      invalidate();
    },
    onError,
  });
  const del = useMutation({
    mutationFn: (branch: string) => {
      const b = branches.find((x) => x.name === branch);
      if (!b) throw new Error(t("branch vanished"));
      return updateRef({ repo, sub: sub || undefined, name: `refs/heads/${branch}`, old: b.oid, new: "" });
    },
    onSuccess: invalidate,
    // A branch the root has too is listed in a directory as its view there,
    // but is the root's to delete: the server says so by name.
    onError: (e) => {
      onError(String(e).includes("SHARED_BRANCH") ? new Error(t("a branch the root has too — delete it in the root repository")) : e);
    },
  });

  return (
    <>
      <h1>
        {t("Branches")} · <code>{repo}{sub}</code>
      </h1>
      {error && <ErrorBox error={error} raw />}
      <form
        className="create-branch"
        onSubmit={(e) => {
          e.preventDefault();
          clearError();
          if (name.includes("/")) { setError(t("branch names are single-segment in banyan (the timeline model) — no slashes")); return; }
          if (name.trim()) create.mutate();
        }}
      >
        <input placeholder={t("new branch")} value={name} onChange={(e) => setName(e.target.value)} />
        <select value={from || branches[0]?.name || ""} onChange={(e) => setFrom(e.target.value)}>
          {branches.map((b) => (
            <option key={b.name} value={b.name}>
              {t("from {0}", b.name)}
            </option>
          ))}
        </select>
        <button className="btn" type="submit" disabled={create.isPending || branches.length === 0}>
          {t("create")}
        </button>
      </form>
      {refs.isPending && <Spinner />}
      {refs.isError && <ErrorBox error={refs.error} />}
      {refs.isSuccess && branches.length === 0 && <p className="muted pad">{t("no branches yet — push one.")}</p>}
      {branches.length > 0 && (
        <table>
          <thead>
            <tr>
              <th>{t("branch")}</th>
              <th>{t("head")}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {branches.map((b) => (
              <tr key={b.name}>
                <td>
                  <Link to={`${base}/tree?ref=${encodeURIComponent(b.name)}`}>{b.name}</Link>
                  {b.isDefault && <Pill>{t("default")}</Pill>}
                </td>
                <td>
                  <Link to={`${repoBase}/commit/${b.oid}`} className="muted mono">
                    {shortOid(b.oid)}
                  </Link>
                </td>
                <td>
                  {!b.isDefault && (
                    <button
                      className="btn ghost danger"
                      disabled={del.isPending}
                      onClick={() => {
                        if (window.confirm(t("delete branch {0}?", b.name))) del.mutate(b.name);
                      }}
                    >
                      {t("delete")}
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <p className="muted pad">{t("creation and deletion go through the same ref CAS (old→new) a git push rides.")}</p>
    </>
  );
}
