// ReposPage.tsx — the workbench (the ui-v3 mockup's screen 03): a stats
// strip (counts the existing list endpoints can honestly answer), a search
// + sort filter row, and one card per repository — mono name with the
// group prefix muted in front, one-line description, meta chips (default
// branch, relative freshness). The flat addressing keeps its GitHub shape
// underneath: the group IS the path, cards link to the same repoHref
// routes the old table used. In GitLab SSO mode repo ids are
// sha256(project_id); the BFF maps them back to project paths for display
// (only what the user can see). Creation lives at /new (the topbar "+").
import { queryKeys } from "../api/queryKeys";
import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { useMemo, useState, type ReactNode } from "react";
import { listGroups, type GroupInfo } from "../api/groups";
import { listGitlabNames, listRepos } from "../api/repos";
import { listAllMergeRequests } from "../api/mergerequests";
import type { RepoInfo } from "../api/types";
import { repoHref } from "../repo";
import { can, useMode } from "../mode";
import { useT } from "../i18n";
import { Empty, ErrorBox, Spinner } from "../components/ui";
import { timeAgo } from "../time";

type SortKey = "updated" | "name";

export function ReposPage(): ReactNode {
  const t = useT();
  const mode = useMode();
  const [sort, setSort] = useState<SortKey>("updated");
  const [needle, setNeedle] = useState("");
  const repos = useQuery({
    queryKey: queryKeys.repos,
    queryFn: listRepos,
  });
  const names = useQuery({
    queryKey: queryKeys.gitlabNames,
    queryFn: listGitlabNames,
    retry: false,
    staleTime: 60_000,
  });
  const groups = useQuery({
    queryKey: queryKeys.groups,
    queryFn: listGroups,
    retry: false,
    enabled: can(mode, "groups"),
  });
  const mrs = useQuery({
    queryKey: queryKeys.mergeRequestsAll("open"),
    queryFn: () => listAllMergeRequests("open"),
    enabled: can(mode, "mergeRequests"),
  });

  const display = (r: RepoInfo): string => names.data?.names?.[r.id] || r.id;
  const assignments = groups.data?.repoGroups ?? {};
  const groupOf = (id: string): GroupInfo | undefined =>
    (groups.data?.groups ?? []).find((g) => g.name === assignments[id]);

  const list = useMemo(() => {
    const all = repos.data?.repos ?? [];
    const q = needle.trim().toLowerCase();
    const hit = (r: RepoInfo): boolean =>
      !q ||
      display(r).toLowerCase().includes(q) ||
      (assignments[r.id] || "").toLowerCase().includes(q) ||
      (r.description || "").toLowerCase().includes(q);
    const picked = all.filter(hit);
    if (sort === "name") {
      picked.sort((a, b) => display(a).localeCompare(display(b)));
    } else {
      picked.sort((a, b) => (b.updatedAt ?? 0) - (a.updatedAt ?? 0));
    }
    return picked;
  }, [repos.data, names.data, groups.data, needle, sort]);

  const repoCount = repos.data?.repos.length ?? 0;
  const mrCount = mrs.data?.length ?? 0;
  const groupCount = groups.data?.groups.length ?? 0;

  return (
    <>
      <div className="sec-label">
        <span className="no">{t("workspace")}</span>
        <span className="name">{t("Repositories")}</span>
      </div>
      <div className="stats">
        <div className="stat">
          <span className="v">{repoCount}</span>
          <span className="k">{t("repositories")}</span>
        </div>
        {can(mode, "mergeRequests") && (
          <div className="stat">
            <span className="v">{mrs.isSuccess ? mrCount : "—"}</span>
            <span className="k">{t("open merge requests")}</span>
          </div>
        )}
        {can(mode, "groups") && (
          <div className="stat">
            <span className="v">{groups.isSuccess ? groupCount : "—"}</span>
            <span className="k">{t("groups")}</span>
          </div>
        )}
      </div>
      <div className="filters">
        <div className="input-search">
          <svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" aria-hidden="true">
            <circle cx="7" cy="7" r="4.5" />
            <path d="m10.5 10.5 3.5 3.5" />
          </svg>
          <input value={needle} placeholder={t("filter repositories…")} onChange={(e) => setNeedle(e.target.value)} aria-label={t("filter repositories…")} />
        </div>
        <div className="seg" role="group" aria-label={t("sort")}>
          <button className={sort === "updated" ? "on" : ""} onClick={() => setSort("updated")}>{t("recently updated")}</button>
          <button className={sort === "name" ? "on" : ""} onClick={() => setSort("name")}>{t("by name")}</button>
        </div>
      </div>
      {repos.isPending && <Spinner />}
      {repos.isError && <ErrorBox error={repos.error} />}
      {repos.isSuccess && (
        list.length === 0 ? (
          <Empty>
            {t(
              "no repositories yet — push one (first push auto-creates) or use the {0} in the top bar.",
              <Link to="/new?kind=repo">+</Link>
            )}
          </Empty>
        ) : (
          <div className="repo-cards">
            {list.map((r) => {
              const g = groupOf(r.id);
              return (
                <Link key={r.id} to={repoHref(r.id, g?.name)} className="repo-card">
                  <div className="rc-top">
                    <span className="rc-name">
                      {g && <span className="grp">{g.name}/</span>}
                      {display(r)}
                    </span>
                  </div>
                  <p className={"rc-desc" + (r.description ? "" : " rc-none")}>{r.description || t("no description")}</p>
                  <div className="rc-meta">
                    <span className="chip">{r.defaultBranch}</span>
                    <span title={r.updatedAt ? new Date(r.updatedAt * 1000).toLocaleString() : undefined}>{timeAgo(r.updatedAt, t)}</span>
                  </div>
                </Link>
              );
            })}
          </div>
        )
      )}
    </>
  );
}
