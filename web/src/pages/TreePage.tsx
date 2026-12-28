// TreePage.tsx — the code browser: one lazy directory level at a time
// (GET /api/v1/tree) with breadcrumbs and a branch switcher; selecting a
// file opens the FilePanel (plain view, the Monaco editor view, and the
// online edit that rides the server-side assembly) with a blame entry.
// Under /-/subtrees/<dir> it is that directory's (docs/design/subtree-parity.md
// §6): the listing, the resolve and the edit carry sub, the advertisement is
// the directory's, the trail runs from the repository's root, and every
// directory row offers its own subtree view.
import { queryKeys } from "../api/queryKeys";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { api, qs } from "../api/client";
import { branchesOf, listRefs } from "../api/gitrefs";
import type { TreeResponse } from "../api/types";
import { FileIcon } from "../components/FileIcon";
import { FilePanel } from "../components/FilePanel";
import { ErrorBox, Pill, Spinner, sizeStr } from "../components/ui";
import { useMergeRequestBase, useRepoBase, useRepoId, useScopeBase, useSubtree } from "../repo";
import { joinSub, subtreeBase } from "../subtree";
import { useT } from "../i18n";

interface ResolveResult {
  type: "blob" | "tree";
  oid: string;
  size: number;
}

export function TreePage(): ReactNode {
  const t = useT();
  const { "*": splat = "" } = useParams();
  const repo = useRepoId();
  const repoBase = useRepoBase();
  const base = useScopeBase();
  const mergeRequests = useMergeRequestBase();
  const subtree = useSubtree();
  const sub = subtree ? subtree.sub : "";
  const [params, setParams] = useSearchParams();
  const qc = useQueryClient();
  const path = (subtree ? subtree.rest : splat).replace(/^\/+|\/+$/g, "");
  const refs = useQuery({ queryKey: queryKeys.refs(repo, sub), queryFn: () => listRefs(repo, sub), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });
  const ref = params.get("ref") || refs.data?.defaultBranch || branches[0]?.name || "";
  const headOid = branches.find((b) => b.name === ref)?.oid || "";
  // An edit that went through a merge request says so here: the page
  // outlives its queries' refresh, the file panel does not.
  const [opened, setOpened] = useState(0);
  useEffect(() => setOpened(0), [repo, ref, path]);

  const tree = useQuery({
    queryKey: queryKeys.tree(repo, ref, path, sub),
    queryFn: () => api<TreeResponse>(`/api/v1/tree${qs({ repo, rev: ref, path, sub })}`),
    enabled: ref !== "",
    retry: false,
  });
  // a 404 from the tree listing may just mean "this path is a file"
  const resolved = useQuery({
    queryKey: queryKeys.resolve(repo, ref, path, sub),
    queryFn: () => api<ResolveResult>("/api/v1/resolve", { method: "POST", body: JSON.stringify({ repo, rev: ref, path, sub: sub || undefined }) }),
    enabled: ref !== "" && path !== "" && tree.isError,
    retry: false,
  });
  const blob = useQuery({
    queryKey: queryKeys.object(repo, resolved.data?.oid),
    queryFn: () => api<ArrayBuffer>(`/api/v1/objects${qs({ repo, oid: resolved.data?.oid || "" })}`),
    enabled: resolved.data?.type === "blob",
    retry: false,
  });

  const crumbs = path === "" ? [] : path.split("/");
  const parent = crumbs.slice(0, -1).join("/");
  // The directory's own segments open the trail from the repository's root;
  // each is a scope of its own.
  const dirs = sub
    .replace(/^\/+|\/+$/g, "")
    .split("/")
    .filter(Boolean);
  const withRef = (to: string): string => `${to}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`;

  return (
    <>
      <h1>
        <code>{repo}{sub}</code>
        <select
          className="ref-select"
          value={ref}
          onChange={(e) => {
            const next = new URLSearchParams(params);
            next.set("ref", e.target.value);
            setParams(next, { replace: true });
          }}
        >
          {branches.map((b) => (
            <option key={b.name} value={b.name}>
              {b.name}
              {b.isDefault ? ` (${t("default")})` : ""}
            </option>
          ))}
        </select>
      </h1>
      <div className="crumbs">
        <Link to={withRef(`${repoBase}/tree`)}>{repo}</Link>
        {dirs.map((seg, i) => {
          const upto = "/" + dirs.slice(0, i + 1).join("/");
          return (
            <span key={upto}>
              {" / "}
              <Link to={withRef(`${subtreeBase(repoBase, upto)}/tree`)}>{seg}</Link>
            </span>
          );
        })}
        {crumbs.map((seg, i) => {
          const upto = crumbs.slice(0, i + 1).join("/");
          return (
            <span key={upto}>
              {" / "}
              <Link to={withRef(`${base}/tree/${upto}`)}>{seg}</Link>
            </span>
          );
        })}
        {ref && <Pill>{ref}</Pill>}
      </div>

      {tree.isPending && ref !== "" && <Spinner />}
      {tree.isSuccess && (
        <table>
          <thead>
            <tr>
              <th>{t("name")}</th>
              <th>{t("size")}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {path !== "" && (
              <tr>
                <td colSpan={3}>
                  <Link to={withRef(`${base}/tree/${parent}`)} className="muted">
                    ../
                  </Link>
                </td>
              </tr>
            )}
            {tree.data.entries.map((e) => (
              <tr key={e.name}>
                <td>
                  <span className={"entry-icon " + e.type}>
                    <FileIcon name={e.name} kind={e.type} mode={e.mode} />
                  </span>{" "}
                  {e.type === "tree" ? (
                    <Link to={withRef(`${base}/tree/${path ? path + "/" : ""}${e.name}`)}>
                      {e.name}
                    </Link>
                  ) : (
                    <Link to={withRef(`${base}/tree/${path ? path + "/" : ""}${e.name}`)}>
                      {e.name}
                    </Link>
                  )}
                </td>
                <td className="muted">{e.size !== undefined ? sizeStr(e.size) : e.type === "commit" ? t("submodule") : "—"}</td>
                <td>
                  {e.type === "blob" && ref && (
                    <Link
                      className="muted rowlink"
                      to={`${base}/blame/${path ? path + "/" : ""}${e.name}?ref=${encodeURIComponent(ref)}`}
                    >
                      {t("blame")}
                    </Link>
                  )}
                  {e.type === "tree" && ref && (
                    <Link className="muted rowlink" to={withRef(`${subtreeBase(repoBase, joinSub(sub, path ? `${path}/${e.name}` : e.name))}/tree`)}>
                      {t("as a subtree")}
                    </Link>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      {opened > 0 && (
        <p className="ok-text">
          <Link to={`${mergeRequests}/${opened}`}>{t("merge request !{0} opened", opened)}</Link>
        </p>
      )}

      {tree.isError && path !== "" && (
        <>
          {resolved.isPending && <Spinner label={t("resolving…")} />}
          {resolved.data?.type === "blob" && (
            <>
              {blob.isPending && <Spinner label={t("loading file…")} />}
              {blob.isError && <ErrorBox error={blob.error} />}
              {blob.isSuccess && (
                <FilePanel
                  repo={repo}
                  sub={sub || undefined}
                  branch={ref}
                  headOid={headOid}
                  path={path}
                  name={crumbs[crumbs.length - 1] || ""}
                  bytes={new Uint8Array(blob.data as ArrayBuffer)}
                  size={resolved.data.size}
                  onSaved={(iid) => {
                    setOpened(iid);
                    qc.invalidateQueries({ queryKey: queryKeys.refs(repo) });
                    qc.invalidateQueries({ queryKey: queryKeys.resolve(repo) });
                    qc.invalidateQueries({ queryKey: queryKeys.object(repo) });
                    qc.invalidateQueries({ queryKey: queryKeys.tree(repo) });
                  }}
                />
              )}
            </>
          )}
          {(resolved.isError || resolved.data?.type === "tree") && <ErrorBox error={tree.error} />}
        </>
      )}
    </>
  );
}
