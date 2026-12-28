// subtree.test.ts — the location helpers behind the console's subtree pages
// (docs/design/subtree-parity.md §6): what follows /-/subtrees/ splits into
// the directory, the page segment and the rest, the page segment being the
// FIRST segment named like a page — a directory of that name is reached
// inside its parent's tree, never as a scope of its own.
import { describe, expect, it } from "vitest";
import { encPath, joinSub, parseSubtreeSplat, subtreeBase } from "./subtree";

describe("parseSubtreeSplat", () => {
  it("splits a directory, its page and what follows", () => {
    expect(parseSubtreeSplat("lib/tree")).toEqual({ sub: "/lib", page: "tree", rest: "" });
    expect(parseSubtreeSplat("lib/tree/nested/a.txt")).toEqual({ sub: "/lib", page: "tree", rest: "nested/a.txt" });
    expect(parseSubtreeSplat("lib/merge_requests/7")).toEqual({ sub: "/lib", page: "merge_requests", rest: "7" });
    expect(parseSubtreeSplat("lib/blame/a.txt")).toEqual({ sub: "/lib", page: "blame", rest: "a.txt" });
  });

  it("reads a directory of several segments, a page named inside it included", () => {
    expect(parseSubtreeSplat("lib/nested/deep/history")).toEqual({ sub: "/lib/nested/deep", page: "history", rest: "" });
  });

  it("takes the FIRST segment named like a page for the page", () => {
    // lib's "tree" directory, browsed inside lib — never lib/tree as a scope
    expect(parseSubtreeSplat("lib/tree/tree")).toEqual({ sub: "/lib", page: "tree", rest: "tree" });
    expect(parseSubtreeSplat("lib/tree/branches")).toEqual({ sub: "/lib", page: "tree", rest: "branches" });
    expect(parseSubtreeSplat("lib/tree/t")).toEqual({ sub: "/lib", page: "tree", rest: "t" });
  });

  it("names the directory alone when no page segment follows", () => {
    expect(parseSubtreeSplat("lib")).toEqual({ sub: "/lib", page: "", rest: "" });
    expect(parseSubtreeSplat("/lib/nested/")).toEqual({ sub: "/lib/nested", page: "", rest: "" });
  });

  it("answers the root when the URL names no directory", () => {
    expect(parseSubtreeSplat("")).toEqual({ sub: "/", page: "", rest: "" });
    expect(parseSubtreeSplat("/")).toEqual({ sub: "/", page: "", rest: "" });
    // a first segment named like a page is the page, the directory before it empty
    expect(parseSubtreeSplat("tree")).toEqual({ sub: "/", page: "tree", rest: "" });
  });
});

describe("subtreeBase, encPath, joinSub", () => {
  it("hangs the directory's prefix off the repository's", () => {
    expect(subtreeBase("/r/demo", "/lib")).toBe("/r/demo/-/subtrees/lib");
    expect(subtreeBase("/r/platform/demo", "/lib/nested")).toBe("/r/platform/demo/-/subtrees/lib/nested");
    expect(subtreeBase("/r/demo", "/")).toBe("/r/demo/-/subtrees");
  });

  it("encodes the directory's segments and keeps the slashes", () => {
    expect(encPath("/a b/c+d/")).toBe("a%20b/c%2Bd");
    expect(subtreeBase("/r/demo", "/a b")).toBe("/r/demo/-/subtrees/a%20b");
  });

  it("joins a directory and a path under it as the API spells a sub", () => {
    expect(joinSub("", "lib")).toBe("/lib");
    expect(joinSub("/lib", "")).toBe("/lib");
    expect(joinSub("/lib", "nested/x")).toBe("/lib/nested/x");
    expect(joinSub("/lib/", "/nested")).toBe("/lib/nested");
  });
});
