// TreePage.tsx — the code browser: one lazy directory level at a time
// (GET /api/v1/tree) with breadcrumbs and a branch switcher; selecting a
// file opens the FilePanel (plain view, the Monaco editor view, and the
// online edit that rides the server-side assembly) with a blame entry.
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
import { useRepoBase, useRepoId } from "../repo";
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
  const base = useRepoBase();
  const [params, setParams] = useSearchParams();
  const qc = useQueryClient();
  const path = splat.replace(/^\/+|\/+$/g, "");
  const refs = useQuery({ queryKey: queryKeys.refs(repo), queryFn: () => listRefs(repo), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });
  const ref = params.get("ref") || refs.data?.defaultBranch || branches[0]?.name || "";
  const headOid = branches.find((b) => b.name === ref)?.oid || "";
  // An edit that went through a merge request says so here: the page
  // outlives its queries' refresh, the file panel does not.
  const [opened, setOpened] = useState(0);
  useEffect(() => setOpened(0), [repo, ref, path]);

  const tree = useQuery({
    queryKey: queryKeys.tree(repo, ref, path),
    queryFn: () => api<TreeResponse>(`/api/v1/tree${qs({ repo, rev: ref, path })}`),
    enabled: ref !== "",
    retry: false,
  });
  // a 404 from the tree listing may just mean "this path is a file"
  const resolved = useQuery({
    queryKey: queryKeys.resolve(repo, ref, path),
    queryFn: () => api<ResolveResult>("/api/v1/resolve", { method: "POST", body: JSON.stringify({ repo, rev: ref, path }) }),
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

  return (
    <>
      <h1>
        <code>{repo}</code>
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
        <Link to={`${base}/tree${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`}>{repo}</Link>
        {crumbs.map((seg, i) => {
          const upto = crumbs.slice(0, i + 1).join("/");
          return (
            <span key={upto}>
              {" / "}
              <Link to={`${base}/tree/${upto}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`}>{seg}</Link>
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
                  <Link to={`${base}/tree/${parent}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`} className="muted">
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
                    <Link to={`${base}/tree/${path ? path + "/" : ""}${e.name}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`}>
                      {e.name}
                    </Link>
                  ) : (
                    <Link to={`${base}/tree/${path ? path + "/" : ""}${e.name}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`}>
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
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      {opened > 0 && (
        <p className="ok-text">
          <Link to={`${base}/-/merge_requests/${opened}`}>{t("merge request !{0} opened", opened)}</Link>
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
