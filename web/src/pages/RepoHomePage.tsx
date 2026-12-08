// RepoHomePage.tsx — one repo's landing page in the v2 language: the
// identity hero (dot-grid card: name, default branch and freshness as
// chips, the registry description), the branch list (THE USER'S filtered
// view, parsed from the same ref advertisement git sees), the default
// branch's recent history as a node timeline — merge commits wear the
// merge-node look — and, when the repo sits in a project hierarchy
// (docs/design/data-model.md §14), a breadcrumb of its ancestors and its
// direct sub-projects with an inline ghost-row "create sub-project" form.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type ReactNode } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { api, qs } from "../api/client";
import { repoPath } from "../api/repos";
import { branchesOf, listRefs } from "../api/gitrefs";
import type { LogResponse, RepoInfo } from "../api/types";
import { can, useMode } from "../mode";
import { useT } from "../i18n";
import { Empty, ErrorBox, Pill, Spinner, shortOid, whenStr } from "../components/ui";
import { BranchesIcon, HistoryIcon } from "../components/icons";
import { ReadmeSection } from "../components/Readme";
import { repoHref, useRepoBase, useRepoGroups, useRepoId } from "../repo";
import { useMutationError } from "../useMutationError";

export function RepoHomePage(): ReactNode {
  const t = useT();
  const repo = useRepoId();
  const base = useRepoBase();
  const groups = useRepoGroups();
  const [params] = useSearchParams();
  const mode = useMode();
  const nav = useNavigate();
  const qc = useQueryClient();
  const [subName, setSubName] = useState("");
  const [subError, onSubError, clearSubError] = useMutationError();
  const refs = useQuery({ queryKey: ["refs", repo], queryFn: () => listRefs(repo), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });
  const defaultBranch = refs.data?.defaultBranch || branches[0]?.name || "";

  // The registry list rides the same cache as ReposPage — the hierarchy
  // view (breadcrumb + children) and the hero's description/freshness
  // cost no extra request.
  const registry = useQuery({
    queryKey: ["repos"],
    queryFn: () => api<{ repos: RepoInfo[] }>("/api/v1/repos"),
  });
  const list = registry.data?.repos ?? [];
  const info = list.find((r) => r.id === repo);
  const ancestors = repoPath(list, repo).slice(0, -1); // root … parent
  const children = list.filter((r) => r.parent === repo);

  const log = useQuery({
    queryKey: ["log", repo, defaultBranch, ""],
    queryFn: () => api<LogResponse>(`/api/v1/log${qs({ repo, rev: defaultBranch, limit: 10 })}`),
    enabled: defaultBranch !== "",
    retry: false,
  });

  const createSub = useMutation({
    mutationFn: (name: string) =>
      api("/api/v1/repos", { method: "POST", body: JSON.stringify({ name, parent: repo }) }),
    onSuccess: (_d, name) => {
      setSubName("");
      clearSubError();
      qc.invalidateQueries({ queryKey: ["repos"] });
      nav(repoHref(name));
    },
    onError: onSubError,
  });

  const cloneBase = params.get("clone") || "";

  return (
    <>
      {ancestors.length > 0 && (
        <p className="muted breadcrumb">
          {ancestors.map((a) => (
            <span key={a.id}>
              <Link to={repoHref(a.id, groups[a.id])}>{a.id}</Link> /{" "}
            </span>
          ))}
          <code>{repo}</code>
        </p>
      )}
      {cloneBase === "" && null}
      <section className="repo-hero">
        <div className="hero-row">
          <h1>
            <code>{repo}</code>
          </h1>
          {defaultBranch && (
            <span className="chip">
              <BranchesIcon />
              {defaultBranch}
            </span>
          )}
          {info?.updatedAt ? (
            <span className="chip">
              <HistoryIcon />
              {whenStr(info.updatedAt)}
            </span>
          ) : null}
        </div>
        {info?.description ? <p className="hero-desc">{info.description}</p> : null}
      </section>
      <div className="two-col">
        <section>
          <h2>{t("Branches · Your View")}</h2>
          {refs.isPending && <Spinner />}
          {refs.isError && <ErrorBox error={refs.error} />}
          {refs.isSuccess && branches.length === 0 && <p className="muted pad">{t("no branches yet — push one.")}</p>}
          {branches.length > 0 && (
            <table>
              <thead>
                <tr>
                  <th>{t("branch")}</th>
                  <th>{t("head")}</th>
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
                      <Link to={`${base}/commit/${b.oid}`} className="muted mono">
                        {shortOid(b.oid)}
                      </Link>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          <p className="muted pad">
            {t(
              "personal branches of other users are simply not advertised here — the same filtered ref list your git client gets."
            )}
          </p>
        </section>
        <section>
          {can(mode, "createRepos") && (
            <form
              className="create-repo ghost-row"
              onSubmit={(e) => {
                e.preventDefault();
                if (subName.trim()) createSub.mutate(subName.trim());
              }}
            >
              <input placeholder={t("new sub-project under this repo")} value={subName} onChange={(e) => setSubName(e.target.value)} />
              <button className="btn small" type="submit" disabled={createSub.isPending}>
                {t("create sub-project")}
              </button>
              {subError && <span className="muted">{subError}</span>}
            </form>
          )}
          <h2>{t("Recent Commits")}{defaultBranch ? ` · ${defaultBranch}` : ""}</h2>
          {log.isPending && <Spinner />}
          {log.isError && <p className="muted pad">{t("no history yet.")}</p>}
          {log.isSuccess && (
            <div className="tl">
              {log.data.entries.map((e) => (
                <div key={e.oid} className={"tl-item" + (e.parents > 1 ? " merge" : "")}>
                  <span className="tl-dot" aria-hidden="true" />
                  <div>
                    <Link to={`${base}/commit/${e.oid}`} className="tl-subject">
                      {e.subject}
                    </Link>
                    <div className="tl-meta">
                      <span>
                        {e.author.split(" <")[0]} · {whenStr(e.when)}
                      </span>
                      <Link className="tl-oid" to={`${base}/commit/${e.oid}`}>
                        {shortOid(e.oid)}
                      </Link>
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
          {defaultBranch && (
            <p className="pad">
              <Link to={`${base}/history?ref=${encodeURIComponent(defaultBranch)}`}>{t("all commits →")}</Link>
            </p>
          )}
        </section>
      </div>
      <ReadmeSection repo={repo} rev={defaultBranch} base={base} />
      <section>
        <h2>{t("Sub-Projects")}</h2>
        {children.length === 0 ? (
          <Empty>{t("this project has no sub-projects yet.")}</Empty>
        ) : (
          <table>
            <thead>
              <tr>
                <th>{t("sub-project")}</th>
                <th>{t("default branch")}</th>
              </tr>
            </thead>
            <tbody>
              {children.map((c) => (
                <tr key={c.id}>
                  <td>
                    <Link to={repoHref(c.id, groups[c.id])}>{c.id}</Link>
                  </td>
                  <td className="muted">{c.defaultBranch || "main"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>
    </>
  );
}
