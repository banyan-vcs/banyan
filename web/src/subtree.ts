// subtree.ts — the console's subtree pages (docs/design/subtree-parity.md
// §6): one directory of the repository read as if it were the repository,
// at /r/<repo>/-/subtrees/<path>, the repository's own pages after it —
// tree, history, branches, blame and merge requests. Pure helpers; the
// pages read the location through repo.ts's useSubtree.
export const SUBTREE_PAGES = ["tree", "history", "branches", "merge_requests", "blame"] as const;
export type SubtreePage = (typeof SUBTREE_PAGES)[number];

export interface SubtreeLoc {
  /** the directory, "/"-prefixed and decoded ("/lib", "/tree/t/helper"); "/" when the URL names none */
  sub: string;
  /** the page segment after it; "" when the URL names the directory alone */
  page: SubtreePage | "";
  /** what follows the page segment: a path under the tree, an iid under merge_requests */
  rest: string;
}

/** parseSubtreeSplat splits what follows /-/subtrees/ in a location. The
 * page segment is the FIRST segment named like a page: a directory of that
 * name is reached inside its parent's tree, never as a scope of its own. */
export function parseSubtreeSplat(splat: string): SubtreeLoc {
  const segs = splat.replace(/^\/+|\/+$/g, "").split("/").filter(Boolean);
  const at = segs.findIndex((s) => (SUBTREE_PAGES as readonly string[]).includes(s));
  if (at < 0) return { sub: "/" + segs.join("/"), page: "", rest: "" };
  return { sub: "/" + segs.slice(0, at).join("/"), page: segs[at] as SubtreePage, rest: segs.slice(at + 1).join("/") };
}

/** encPath — a decoded "/"-prefixed path as URL segments. */
export function encPath(path: string): string {
  return path
    .replace(/^\/+|\/+$/g, "")
    .split("/")
    .filter(Boolean)
    .map(encodeURIComponent)
    .join("/");
}

/** subtreeBase — the prefix of one directory's pages: <repo base>/-/subtrees<sub>. */
export function subtreeBase(repoBase: string, sub: string): string {
  return `${repoBase}/-/subtrees${sub && sub !== "/" ? "/" + encPath(sub) : ""}`;
}

/** joinSub — a directory and a path under it, as the API spells a sub. */
export function joinSub(sub: string, rel: string): string {
  const segs = [sub, rel]
    .join("/")
    .replace(/^\/+|\/+$/g, "")
    .split("/")
    .filter(Boolean);
  return "/" + segs.join("/");
}
