// BranchProtectionPage.tsx — the repository settings area's protection
// page (/r/<repo>/settings/branch-protection): the force-push switch and
// the branch rules, each four settings on one timeline
// (docs/design/branch-protection.md §2, §8). A new rule takes the defaults;
// each row's four controls are saved together, as the whole rule they are.
// A rule is the repository owner's or a service administrator's to change —
// the server says where the viewer stands (GET /owner) and the rest read.
// The switch is the service administrator's (a 403 downgrades it to
// read-only).
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type ReactNode } from "react";
import { branchesOf, listRefs } from "../api/gitrefs";
import {
  branchRules,
  deleteBranchRule,
  putBranchRule,
  repoOwner,
  subOf,
  type BranchRule,
  type RuleSettings,
} from "../api/branchrules";
import { useT } from "../i18n";
import { ErrorBox, Spinner } from "../components/ui";
import { api } from "../api/client";
import { useRepoId } from "../repo";

const RANKS = ["none", "owner", "developer"];
const ruleKey = (r: BranchRule): string => r.anchor + "#" + r.branch;

// RankSetting is one circle setting: a choice while the viewer may change
// the rule, the value itself while they only read.
function RankSetting({ value, name, onChange }: { value: string; name: string; onChange?: (v: string) => void }): ReactNode {
  if (!onChange) return <code>{value}</code>;
  return (
    <select aria-label={name} value={value} onChange={(e) => onChange(e.target.value)}>
      {(RANKS.includes(value) ? RANKS : [value, ...RANKS]).map((r) => (
        <option key={r} value={r}>
          {r}
        </option>
      ))}
    </select>
  );
}

// RuleRow holds a rule's four settings as its own draft until saved.
function RuleRow({
  rule,
  editable,
  busy,
  onSave,
  onRemove,
}: {
  rule: BranchRule;
  editable: boolean;
  busy: boolean;
  onSave: (rule: BranchRule, settings: RuleSettings) => void;
  onRemove: (rule: BranchRule) => void;
}): ReactNode {
  const t = useT();
  const [direct, setDirect] = useState(rule.direct_push);
  const [del, setDel] = useState(rule.delete);
  const [force, setForce] = useState(rule.force_push);
  const [approvals, setApprovals] = useState(rule.approvals);
  const dirty =
    direct !== rule.direct_push || del !== rule.delete || force !== rule.force_push || approvals !== rule.approvals;
  const edit = editable && !busy;
  return (
    <tr>
      <td className="mono">{rule.anchor}</td>
      <td className="mono">{rule.branch}</td>
      <td>
        <RankSetting value={direct} name={t("direct push")} onChange={edit ? setDirect : undefined} />
      </td>
      <td>
        <RankSetting value={del} name={t("delete")} onChange={edit ? setDel : undefined} />
      </td>
      <td>
        {edit ? (
          <input type="checkbox" aria-label={t("force push")} checked={force} onChange={(e) => setForce(e.target.checked)} />
        ) : (
          <code>{force ? t("on") : t("off")}</code>
        )}
      </td>
      <td>
        {edit ? (
          <input
            type="number"
            aria-label={t("approvals")}
            min={0}
            max={9}
            style={{ width: "5em" }}
            value={approvals}
            onChange={(e) => setApprovals(Number(e.target.value))}
          />
        ) : (
          approvals
        )}
      </td>
      {editable && (
        <td>
          <button
            className="btn"
            disabled={busy || !dirty}
            onClick={() => onSave(rule, { direct_push: direct, delete: del, force_push: force, approvals })}
          >
            {t("save")}
          </button>{" "}
          <button className="btn ghost danger" disabled={busy} onClick={() => onRemove(rule)}>
            {t("remove")}
          </button>
        </td>
      )}
    </tr>
  );
}

export function BranchProtectionPage(): ReactNode {
  const t = useT();
  const repo = useRepoId();
  const qc = useQueryClient();
  const [error, setError] = useState("");
  const [ruleBranch, setRuleBranch] = useState("");

  const force = useQuery({
    queryKey: ["force-push", repo],
    queryFn: () => api<{ repo: string; enabled: boolean }>(`/api/v1/repos/${encodeURIComponent(repo)}/force-push`),
    retry: false,
  });
  const rules = useQuery({
    queryKey: ["branch-rules", repo],
    queryFn: () => branchRules(repo),
    retry: false,
  });
  const refs = useQuery({ queryKey: ["refs", repo], queryFn: () => listRefs(repo), retry: false });
  const branches = branchesOf(refs.data || { refs: [], capabilities: "", defaultBranch: "" });
  // Where the viewer stands. A server that cannot say leaves the controls
  // on, and refuses what it refuses.
  const owner = useQuery({ queryKey: ["repo-owner", repo], queryFn: () => repoOwner(repo), retry: false });
  const editable = !owner.isSuccess || owner.data.viewer_rank !== "developer";

  const setForce = useMutation({
    mutationFn: (enabled: boolean) =>
      api(`/api/v1/repos/${encodeURIComponent(repo)}/force-push`, { method: "PUT", body: JSON.stringify({ enabled }) }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["force-push", repo] }),
    onError: (e) => setError(e instanceof Error ? e.message : String(e)),
  });
  const onError = (e: unknown): void => setError(e instanceof Error ? e.message : String(e));
  const invalidate = (): void => {
    setError("");
    qc.invalidateQueries({ queryKey: ["branch-rules", repo] });
  };
  const add = useMutation({ mutationFn: (branch: string) => putBranchRule(repo, branch), onSuccess: invalidate, onError });
  const save = useMutation({
    mutationFn: (a: { rule: BranchRule; settings: RuleSettings }) =>
      putBranchRule(repo, a.rule.branch, a.settings, subOf(a.rule.anchor)),
    onSuccess: invalidate,
    onError,
  });
  const del = useMutation({
    mutationFn: (rule: BranchRule) => deleteBranchRule(repo, rule.branch, subOf(rule.anchor)),
    onSuccess: invalidate,
    onError,
  });
  const busyKey = (key: string): boolean =>
    (save.isPending && !!save.variables && ruleKey(save.variables.rule) === key) ||
    (del.isPending && !!del.variables && ruleKey(del.variables) === key);

  const adminBlocked = (q: { isError: boolean; error: unknown }): boolean => {
    return q.isError && q.error instanceof Error && (q.error.message.includes("403") || q.error.message.includes("FORBIDDEN"));
  };

  return (
    <>
      <h1>
        {t("Branch Protection")} · <code>{repo}</code>
      </h1>
      {error && <div className="error-box">{error}</div>}

      <section>
        <h2>{t("Force-Push Switch")}</h2>
        <p className="muted">
          {t("the subtree rollback guard is default-on; enabling rewrites is an explicit administrative opt-in.")}{" "}
          {t("it governs the subtree branches that carry no rule; a branch under a rule takes the rule's force-push setting.")}
        </p>
        {refs.isPending && <Spinner />}
        {adminBlocked(force) && <p className="muted pad">{t("admin required.")}</p>}
        {force.isSuccess && (
          <p className="pad">
            <button className={"btn" + (force.data.enabled ? " danger" : "")} disabled={setForce.isPending} onClick={() => setForce.mutate(!force.data.enabled)}>
              {force.data.enabled ? t("disable force-push") : t("enable force-push")}
            </button>{" "}
            {t("currently ")}<strong>{force.data.enabled ? t("enabled") : t("disabled")}</strong>
          </p>
        )}
        {force.isError && !adminBlocked(force) && <ErrorBox error={force.error} />}
      </section>

      <section>
        <h2>{t("Rules")}</h2>
        <p className="muted">
          {t(
            "each rule is four settings on one timeline. {0} — who commits to the branch directly: {1}, the repository owner, or every developer. {2} — who deletes it. {3} — whether a rewind may land. {4} — the approvals a merge request needs before it merges. A new rule takes the defaults: the owner pushes, nobody deletes, no rewind, one approval. A rule on {5} covers the branch of that name in every directory, and a directory's own rule only tightens it. A service administrator stands above every rule.",
            <code>direct push</code>,
            <code>none</code>,
            <code>delete</code>,
            <code>force push</code>,
            <code>approvals</code>,
            <code>/</code>
          )}
        </p>
        {!editable && <p className="muted">{t("the repository owner or a service administrator changes the rules; you read them here.")}</p>}
        {rules.isPending && <Spinner />}
        {rules.isSuccess && (rules.data || []).length > 0 && (
          <table>
            <thead>
              <tr>
                <th>{t("timeline")}</th>
                <th>{t("branch")}</th>
                <th>{t("direct push")}</th>
                <th>{t("delete")}</th>
                <th>{t("force push")}</th>
                <th>{t("approvals")}</th>
                {editable && <th />}
              </tr>
            </thead>
            <tbody>
              {(rules.data || []).map((r) => (
                <RuleRow
                  key={ruleKey(r)}
                  rule={r}
                  editable={editable}
                  busy={busyKey(ruleKey(r))}
                  onSave={(rule, settings) => save.mutate({ rule, settings })}
                  onRemove={(rule) => del.mutate(rule)}
                />
              ))}
            </tbody>
          </table>
        )}
        {rules.isSuccess && (rules.data || []).length === 0 && <p className="muted pad">{t("no rules — every branch takes the policy default.")}</p>}
        {editable && (
          <form
            className="create-branch"
            onSubmit={(e) => {
              e.preventDefault();
              if (ruleBranch) add.mutate(ruleBranch);
            }}
          >
            <select value={ruleBranch} onChange={(e) => setRuleBranch(e.target.value)} aria-label={t("branch")}>
              <option value="">{t("branch…")}</option>
              {branches.map((b) => (
                <option key={b.name} value={b.name}>
                  {b.name}
                </option>
              ))}
            </select>
            <button className="btn" type="submit" disabled={add.isPending || !ruleBranch}>
              {t("add rule")}
            </button>
          </form>
        )}
        {editable && (
          <p className="muted">
            {t("a directory's own timeline takes its rule from the command line: {0}", <code>banyan branch rule set &lt;branch&gt; --sub /dir</code>)}
          </p>
        )}
      </section>
    </>
  );
}
