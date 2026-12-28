// SubtreesPage.tsx — the directory-timeline management view: every
// directory that owns a history, branch heads with their last commits, the
// projected pill (refs/banyan/tree/<dir>), per-path activity, the two
// clone recipes, and the runtime access rules (admin). Every row links to
// the directory's own pages (docs/design/subtree-parity.md §6).
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router-dom";
import { useState, type ReactNode } from "react";
import { api, qs } from "../api/client";
import { listGitlabNames } from "../api/repos";
import { deleteSubtreeRule, listSubtreeRules, listSubtrees, putSubtreeRule } from "../api/subtrees";
import { useSession } from "../session";
import { useRepoBase, useRepoId } from "../repo";
import { subtreeBase } from "../subtree";
import type { LogResponse, SubtreeRule, SubtreeSummary } from "../api/types";
import { useT } from "../i18n";
import { Empty, ErrorBox, Pill, Spinner, shortOid, whenStr } from "../components/ui";
import { useMutationError } from "../useMutationError";

export function SubtreesPage(): ReactNode {
  const t = useT();
  const repo = useRepoId();
  const base = useRepoBase();
  const qc = useQueryClient();
  const { info } = useSession();
  const [params, setParams] = useSearchParams();
  const selected = params.get("path") || "";
  const [ruleUsers, setRuleUsers] = useState("");
  const [error, onError, clearError] = useMutationError();

  const listing = useQuery({
    queryKey: queryKeys.subtrees(repo),
    queryFn: () => listSubtrees(repo),
    retry: false,
  });
  // GitLab-profile display names (hashed repo id → root/project); empty
  // in the standalone profile — same cache the repos page rides.
  const names = useQuery({
    queryKey: queryKeys.gitlabNames,
    queryFn: listGitlabNames,
    retry: false,
  });
  const rules = useQuery({
    queryKey: queryKeys.subtreeRules(repo),
    queryFn: () => listSubtreeRules(repo),
    retry: false,
  });
  const admin = rules.isSuccess;
  const sub: SubtreeSummary | undefined = listing.data?.subtrees.find((s) => s.path === selected);
  // projection refs are per top-level directory — /frameworks/base rides
  // refs/banyan/tree/frameworks (docs/design/data-model.md §12)
  const top = sub ? sub.path.replace(/^\//, "").split("/")[0] : "";
  const activity = useQuery({
    queryKey: queryKeys.log(repo, "", selected, "activity"),
    queryFn: () => api<LogResponse>(`/api/v1/log${qs({ repo, limit: 10, path: selected })}`),
    enabled: selected !== "",
    retry: false,
  });

  const ruleOf = (path: string): SubtreeRule | undefined => (rules.data?.rules || []).find((r) => r.path === path);
  const putRule = useMutation({
    mutationFn: (r: { path: string; users: string[] }) => putSubtreeRule(repo, r),
    onSuccess: () => {
      clearError();
      qc.invalidateQueries({ queryKey: queryKeys.subtreeRules(repo) });
    },
    onError,
  });
  const delRule = useMutation({
    mutationFn: (path: string) => deleteSubtreeRule(repo, path),
    onSuccess: () => qc.invalidateQueries({ queryKey: queryKeys.subtreeRules(repo) }),
    onError,
  });

  const select = (path: string): void => {
    const next = new URLSearchParams(params);
    if (path) next.set("path", path);
    else next.delete("path");
    setParams(next, { replace: true });
  };

  return (
    <>
      <h1>
        {t("Subtrees")} · <code>{repo}</code>
      </h1>
      <p className="muted">
        {t(
          "every directory that owns a commit history. {0} marks the projection refs (refs/banyan/tree/<dir>) — one URL, one credential per subtree.",
          <code>projected</code>
        )}
      </p>
      {error && <ErrorBox error={error} raw />}
      {listing.isPending && <Spinner />}
      {listing.isError && <ErrorBox error={listing.error} />}
      {listing.isSuccess && listing.data.subtrees.length === 0 && <Empty>{t("no directory timelines yet — push into a subdirectory.")}</Empty>}
      {listing.isSuccess && listing.data.subtrees.length > 0 && (
        <div className="two-col">
          <table>
            <thead>
              <tr>
                <th>{t("path")}</th>
                <th>{t("branches")}</th>
              </tr>
            </thead>
            <tbody>
              {listing.data.subtrees.map((s) => (
                <tr key={s.path} className={s.path === selected ? "selected" : ""}>
                  <td>
                    <a
                      href="#"
                      onClick={(e) => {
                        e.preventDefault();
                        select(s.path === selected ? "" : s.path);
                      }}
                    >
                      {s.path}
                    </a>
                    {s.projected && <Pill>{t("projected")}</Pill>}
                    {ruleOf(s.path) && <Pill tone="warn">{t("restricted")}</Pill>}{" "}
                    <Link className="rowlink" to={`${subtreeBase(base, s.path)}/tree`}>
                      {t("as a subtree")}
                    </Link>
                  </td>
                  <td className="muted">{s.branches.map((b) => b.name).join(", ")}</td>
                </tr>
              ))}
            </tbody>
          </table>
          <section>
            {!sub && (
              <p className="muted pad">
                {t("select a subtree to see its activity")}
                {admin ? t(" and access rule") : ""}.
              </p>
            )}
            {sub && (
              <>
                <h2>{sub.path}</h2>
                <h3>{t("Branch Heads")}</h3>
                <table>
                  <tbody>
                    {sub.branches.map((b) => (
                      <tr key={b.name}>
                        <td>
                          <code>{b.name}</code>
                          <div className="muted">
                            {b.subject || ""} · {b.author || ""} {b.when ? `· ${whenStr(b.when)}` : ""}
                          </div>
                        </td>
                        <td className="muted mono">{shortOid(b.head)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
                <h3>{t("clone")}</h3>
                {info?.provider?.kind === "gitlab" && (names.data?.names[repo] || "").includes("/") && (
                  <>
                    <p className="muted">{t("via the GitLab URL (one URL, one credential):")}</p>
                    <pre>
                      <code>{`git clone http://<gitlab-host>/${names.data!.names[repo]}.git
git fetch origin refs/banyan/tree/${top}:refs/heads/${top}
git checkout ${top}          # workspace = that subtree only
# work, commit, then push back:
git push origin ${top}:refs/banyan/tree/${top}`}</code>
                    </pre>
                  </>
                )}
                <p className="muted">{t("via banyan's own face:")}</p>
                <pre>
                  <code>{`git clone http://<banyan>/r/${repo}.git/tree${sub.path}
# work, commit, then push back:
git push origin ${listing.data?.defaultBranch || "main"}`}</code>
                </pre>
                <h3>{t("activity")}</h3>
                {activity.isPending && <Spinner />}
                {activity.isSuccess && activity.data.entries.length === 0 && <p className="muted pad">{t("no history at this path yet.")}</p>}
                {activity.isSuccess && (
                  <table>
                    <tbody>
                      {activity.data.entries.map((e) => (
                        <tr key={e.oid}>
                          <td>
                            <Link to={`${base}/commit/${e.oid}`}>{e.subject}</Link>
                            <div className="muted">
                              {e.author} · {whenStr(e.when)}
                            </div>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
                {admin && (
                  <>
                    <h3>{t("access rule")}</h3>
                    {ruleOf(sub.path) ? (
                      <div className="rule-box">
                        <div>
                          {t("allowed users: ")}
                          <strong>{ruleOf(sub.path)!.users.join(", ") || t("(nobody)")}</strong>
                        </div>
                        <button className="btn ghost danger" onClick={() => delRule.mutate(sub.path)}>
                          {t("remove rule")}
                        </button>
                      </div>
                    ) : (
                      <p className="muted">{t("no rule — inherited from the repo policy.")}</p>
                    )}
                    <form
                      className="rule-form"
                      onSubmit={(e) => {
                        e.preventDefault();
                        const users = ruleUsers.split(/[\s,]+/).filter(Boolean);
                        if (users.length > 0 || ruleOf(sub.path)) putRule.mutate({ path: sub.path, users });
                      }}
                    >
                      <input
                        placeholder={t("allowed users (space or comma separated; empty = nobody)")}
                        value={ruleUsers}
                        onChange={(e) => setRuleUsers(e.target.value)}
                      />
                      <button className="btn" type="submit" disabled={putRule.isPending}>
                        {ruleOf(sub.path) ? t("update rule") : t("restrict to users")}
                      </button>
                    </form>
                  </>
                )}
              </>
            )}
          </section>
        </div>
      )}
    </>
  );
}
