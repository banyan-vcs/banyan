// branchrules.ts — the branch rules as the contract carries them
// (docs/design/branch-protection.md §2, §3, §8): four settings on one
// timeline, composed along the anchor chain, the question the console asks
// of them before a write — whether the viewer may commit to a branch
// directly — and the route a protected branch asks for instead: a new
// branch, the commit on it, and a merge request back into the target.
import { api } from "./client";
import { commitFileEdit } from "./commitEdit";
import { openMergeRequest, type MergeRequestInfo } from "./mergerequests";

export interface BranchRule {
  repo: string;
  branch: string;
  level: "protected" | "merge-request-only" | string; // the derived label, as the server sends it
  approvals: number;
  anchor: string; // "/" for the repository's own timeline, "/dir" for a directory's
  direct_push: string;
  delete: string;
  force_push: boolean;
}

/** RuleSettings — what a write sends: the four settings, nothing derived. */
export interface RuleSettings {
  direct_push: string;
  delete: string;
  force_push: boolean;
  approvals: number;
}

/** The rule a write leaves untouched takes: the owner pushes directly, nobody deletes, no rewind, one approval. */
export const DEFAULT_RULE: Readonly<RuleSettings> = Object.freeze({
  direct_push: "owner",
  delete: "none",
  force_push: false,
  approvals: 1,
});

// The circles widen — nobody, the owner, the developers — and a rule names
// the widest it admits. A value this client does not know is the strictest
// there is.
const width = (rank: string | undefined): number =>
  rank === "developer" ? 2 : rank === "owner" ? 1 : rank === "none" ? 0 : -1;
const standing = (viewer: string): number => (viewer === "owner" ? 1 : 2);

/** admits — whether a rule's setting lets the viewer in. A service
 * administrator stands above every rule. */
export function admits(setting: string, viewer: string): boolean {
  if (viewer === "admin") return true;
  const w = width(setting);
  return w > 0 && w >= standing(viewer);
}

/** covers — whether the rule set on an anchor governs a path: the root's
 * rules reach the whole repository, a directory's reach its own subtree. */
export function covers(anchor: string, path: string): boolean {
  const dir = anchor.replace(/^\/+|\/+$/g, "");
  if (!dir) return true;
  return path === dir || path.startsWith(dir + "/");
}

/** ruleFor — the rule a write to a branch is judged by: the branch's rules
 * on every anchor covering the path, each setting at its strictest. null
 * when no anchor of that chain carries one. */
export function ruleFor(rules: readonly BranchRule[], branch: string, path = ""): BranchRule | null {
  let eff: BranchRule | null = null;
  for (const r of rules) {
    if (r.branch !== branch || !covers(r.anchor, path)) continue;
    if (!eff) {
      eff = { ...r };
      continue;
    }
    if (width(r.direct_push) < width(eff.direct_push)) eff.direct_push = r.direct_push;
    if (width(r.delete) < width(eff.delete)) eff.delete = r.delete;
    eff.force_push = !!eff.force_push && !!r.force_push;
    eff.approvals = Math.max(eff.approvals || 0, r.approvals || 0);
  }
  return eff;
}

/** mayCommitDirectly — whether the viewer may land a commit on the branch
 * themselves. Without a rule the policy decides, which is not this client's
 * to know: it says yes, and the server refuses what it refuses. A viewer
 * whose standing is not known is taken for a developer. */
export function mayCommitDirectly(rules: readonly BranchRule[] | undefined, branch: string, viewer: string | undefined, path = ""): boolean {
  const rule = ruleFor(rules ?? [], branch, path);
  return !rule || admits(rule.direct_push, viewer || "developer");
}

/** suggestBranch — a name for the branch a protected change lands on, from
 * the file's own name. */
export function suggestBranch(path: string): string {
  const file = path.slice(path.lastIndexOf("/") + 1);
  const stem = file
    .replace(/\.[^.]*$/, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 24);
  return `edit-${stem || "file"}`;
}

/** branchNameOk — what a branch name has to be here: one segment, no
 * whitespace, not a dash's start. */
export function branchNameOk(name: string): boolean {
  return /^[^\s/-][^\s/]*$/.test(name);
}

// The rule routes take the branch as the rest of the path: a name with a
// slash stays its own segments. `sub` in the query string names the
// timeline — a directory's own; without it, the repository's.
const rulePath = (repo: string, branch = "", sub = ""): string =>
  `/api/v1/repos/${encodeURIComponent(repo)}/branch-rules${branch ? `/${branch.split("/").map(encodeURIComponent).join("/")}` : ""}${
    sub ? `?sub=${encodeURIComponent(sub)}` : ""
  }`;

/** subOf — the query-string name of a rule's timeline: none for the root's. */
export const subOf = (anchor: string): string => (!anchor || anchor === "/" ? "" : anchor);

export const branchRules = (repo: string): Promise<BranchRule[]> =>
  api<{ repo: string; rules: BranchRule[] }>(rulePath(repo)).then((r) => r.rules ?? []);

/** putBranchRule writes the whole rule; a setting the caller leaves out is
 * the default's. Answers the rule as it is stored. */
export const putBranchRule = (repo: string, branch: string, settings: RuleSettings = DEFAULT_RULE, sub = ""): Promise<BranchRule> =>
  api<BranchRule>(rulePath(repo, branch, sub), { method: "PUT", body: JSON.stringify(settings) });

export const deleteBranchRule = (repo: string, branch: string, sub = ""): Promise<unknown> =>
  api(rulePath(repo, branch, sub), { method: "DELETE" });

export interface RepoOwner {
  repo: string;
  owner: string; // "" — the repository names no owner
  viewer_rank: "developer" | "owner" | "admin" | string;
}

/** repoOwner — who owns the repository and where the viewer stands in it. */
export const repoOwner = (repo: string): Promise<RepoOwner> =>
  api<RepoOwner>(`/api/v1/repos/${encodeURIComponent(repo)}/owner`);

/** commitViaMergeRequest — the route a protected branch asks for: a new
 * branch at the base, the edit committed on it, and a merge request back
 * into the target, titled with the commit's first line. A failure after the
 * branch exists says so: the branch stays, under its name. With a sub all
 * three land in that directory (docs/design/subtree-parity.md §6). */
export async function commitViaMergeRequest(args: {
  repo: string;
  target: string;
  branch: string;
  base: string;
  path: string;
  content: string;
  message: string;
  sub?: string;
}): Promise<MergeRequestInfo> {
  const { repo, target, branch, base, sub } = args;
  await api("/api/v1/refs", {
    method: "POST",
    body: JSON.stringify({ repo, sub, name: `refs/heads/${branch}`, old: "", new: base }),
  });
  try {
    await commitFileEdit({ repo, branch, base, path: args.path, content: args.content, message: args.message, sub });
  } catch (e) {
    throw new Error(`${branch} was created, but the commit did not land: ${e instanceof Error ? e.message : String(e)}`);
  }
  const title = args.message.split("\n", 1)[0].trim();
  return openMergeRequest(repo, { source: branch, target, title: title || `edit ${args.path}`, sub });
}
