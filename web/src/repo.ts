// repo.ts — the console's two-level repository addressing: a grouped repo
// lives at /r/<group>/<project> (GitHub-shaped; the project segment IS the
// physical id the API speaks), a repo without a group keeps its legacy
// one-level /r/<name>. Pages read the physical id through useRepoId and
// build every link through useRepoBase / repoHref — never by hand. Under
// /-/subtrees/<dir> the same pages read the directory through useSubtree
// and hang their links off useScopeBase (docs/design/subtree-parity.md §6).
import { queryKeys } from "./api/queryKeys";
import { useQuery } from "@tanstack/react-query";
import { useParams } from "react-router-dom";
import { createContext, createElement, useContext, type ReactNode } from "react";
import { api } from "./api/client";
import type { GroupsResponse } from "./api/groups";
import { can, useMode } from "./mode";
import { subtreeBase, type SubtreeLoc } from "./subtree";

/** repoHref answers a repo's console URL — group-prefixed when labeled. */
export function repoHref(repo: string, group?: string): string {
  const r = encodeURIComponent(repo);
  return group ? `/r/${encodeURIComponent(group)}/${r}` : `/r/${r}`;
}

/** useRepoId answers the physical repository id from the route: the
 * project segment on two-level routes, the repo segment on legacy ones. */
export function useRepoId(): string {
  const p = useParams();
  return p.project || p.repo || "";
}

/** useRepoGroups answers the repo → group assignment table (empty when
 * the deployment carries no groups). */
export function useRepoGroups(): Record<string, string> {
  const mode = useMode();
  const q = useQuery({
    queryKey: queryKeys.groups,
    queryFn: () => api<GroupsResponse>("/api/v1/groups"),
    retry: false,
    enabled: can(mode, "groups"),
    staleTime: 30_000,
  });
  return q.data?.repoGroups ?? {};
}

/** useRepoBase answers the current repo page's URL prefix —
 * /r/<group>/<repo> or the legacy /r/<repo>. */
export function useRepoBase(): string {
  const repo = useRepoId();
  const groups = useRepoGroups();
  return repoHref(repo, groups[repo]);
}

const SubtreeCtx = createContext<SubtreeLoc | null>(null);

/** SubtreeProvider says where a subtree page sits. App's subtree routes
 * wrap the repository's pages in it, so a page asks useSubtree instead of
 * parsing the location itself. */
export function SubtreeProvider({ value, children }: { value: SubtreeLoc; children: ReactNode }): ReactNode {
  return createElement(SubtreeCtx.Provider, { value }, children);
}

/** useSubtree — the location of a subtree page (docs/design/subtree-parity.md
 * §6); null on the repository's own pages. */
export function useSubtree(): SubtreeLoc | null {
  return useContext(SubtreeCtx);
}

/** useSub — the directory a page reads at: "/"-prefixed under a subtree
 * page, "" on the repository's own. The API takes both: no sub, or a
 * directory's. */
export function useSub(): string {
  const loc = useSubtree();
  return loc ? loc.sub : "";
}

/** useScopeBase — the prefix a page's own links hang off: the directory's
 * under /-/subtrees on a subtree page, the repository's otherwise. A link
 * to one of the repository's pages (a commit) takes useRepoBase still. */
export function useScopeBase(): string {
  const base = useRepoBase();
  const loc = useSubtree();
  return loc ? subtreeBase(base, loc.sub) : base;
}

/** useMergeRequestBase — the prefix of the scope's merge-request pages:
 * <repo>/-/merge_requests, <repo>/-/subtrees/<dir>/merge_requests. */
export function useMergeRequestBase(): string {
  const loc = useSubtree();
  return loc ? `${useScopeBase()}/merge_requests` : `${useRepoBase()}/-/merge_requests`;
}
