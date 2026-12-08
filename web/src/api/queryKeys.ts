// queryKeys.ts — central TanStack Query key factory so queries and
// invalidations share one source of truth instead of repeating string
// literals across pages and components.

export const queryKeys = {
  session: ["session"] as const,
  mode: ["mode"] as const,
  repos: ["repos"] as const,
  groups: ["groups"] as const,
  gitlabNames: ["gitlab-names"] as const,
  imports: ["imports"] as const,
  sshKeys: ["ssh-keys"] as const,
  tokens: ["tokens"] as const,
  tokensMine: ["tokens", "mine"] as const,
  tokensAll: ["tokens", "all"] as const,
  avatar: (user: string) => ["avatar", user] as const,
  refs: (repo: string) => ["refs", repo] as const,
  repoDesc: (repo: string) => ["repo-desc", repo] as const,
  repoSize: (repo: string) => ["size", repo] as const,
  repoOwner: (repo: string) => ["repo-owner", repo] as const,
  repoGroup: (repo: string) => ["repo-group", repo] as const,
  repoMembers: (repo: string) => ["repo-members", repo] as const,
  groupMembers: (name: string) => ["group-members", name] as const,
  forcePush: (repo: string) => ["force-push", repo] as const,
  branchRules: (repo: string) => ["branch-rules", repo] as const,
  subtrees: (repo: string) => ["subtrees", repo] as const,
  subtreeRules: (repo: string) => ["subtree-rules", repo] as const,
  mergeRequests: (repo: string, state?: string) =>
    state === undefined ? (["merge-requests", repo] as const) : (["merge-requests", repo, state] as const),
  mergeRequestsAll: (state: string) => ["merge-requests-all", state] as const,
  mergeRequest: (repo: string, iid: string) => ["mergeRequest", repo, iid] as const,
  mergeRequestDiscussion: (repo: string, iid: string) => ["merge-request-discussion", repo, iid] as const,
  mergeRequestEditResolve: (repo: string, branch: string, base: string, path: string) =>
    ["merge-request-edit-resolve", repo, branch, base, path] as const,
  mergeRequestEditBlob: (repo: string, base: string, oid: string | undefined) =>
    ["merge-request-edit-blob", repo, base, oid] as const,
  diffBrowser: (repo: string, iid: string, mergeBase: string | undefined, sourceTip: string | undefined) =>
    ["diff-browser", repo, iid, mergeBase, sourceTip] as const,
  diff: (repo: string, parent: string, oid: string) => ["diff", repo, parent, oid] as const,
  blame: (repo: string, ref: string, path: string) => ["blame", repo, ref, path] as const,
  readme: (repo: string, rev: string) => ["readme", repo, rev] as const,
  log: (repo: string, rev: string, path: string, extra?: string) =>
    extra === undefined ? (["log", repo, rev, path] as const) : (["log", repo, rev, path, extra] as const),
  tree: (repo: string, ref?: string, path?: string) =>
    ref === undefined ? (["tree", repo] as const) : (["tree", repo, ref, path] as const),
  resolve: (repo: string, ref?: string, path?: string) =>
    ref === undefined ? (["resolve", repo] as const) : (["resolve", repo, ref, path] as const),
  object: (repo: string, oid?: string) =>
    oid === undefined ? (["object", repo] as const) : (["object", repo, oid] as const),
} as const;
