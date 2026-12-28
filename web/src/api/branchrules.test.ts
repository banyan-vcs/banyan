// branchrules.test.ts — the client's mirror of the server's judgement
// (docs/design/branch-protection.md §3, §4), kept honest by the same
// tables: the circles widen, a rule on the root reaches every directory's
// branch of that name and a directory's rule only adds, and the merge
// request route is four writes in one order — a branch, a blob, a commit,
// the request.
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  admits,
  branchNameOk,
  branchRules,
  commitViaMergeRequest,
  covers,
  DEFAULT_RULE,
  mayCommitDirectly,
  putBranchRule,
  repoOwner,
  ruleFor,
  suggestBranch,
  type BranchRule,
} from "./branchrules";

const rule = (anchor: string, branch: string, direct_push: string, o: Partial<BranchRule> = {}): BranchRule => ({
  repo: "demo",
  branch,
  anchor,
  direct_push,
  delete: "none",
  force_push: false,
  approvals: 1,
  level: direct_push === "none" ? "merge-request-only" : "protected",
  ...o,
});

describe("admits", () => {
  it("lets in the circles a rule names, and the narrower ones among them", () => {
    expect(admits("developer", "developer")).toBe(true);
    expect(admits("developer", "owner")).toBe(true);
    expect(admits("owner", "owner")).toBe(true);
    expect(admits("owner", "developer")).toBe(false);
    expect(admits("none", "owner")).toBe(false);
    expect(admits("none", "developer")).toBe(false);
  });
  it("puts an administrator above every rule", () => {
    expect(admits("none", "admin")).toBe(true);
  });
  it("admits nobody under a setting it does not know", () => {
    expect(admits("everybody", "developer")).toBe(false);
    expect(admits("everybody", "owner")).toBe(false);
  });
});

describe("covers", () => {
  it("the root covers everything, a directory its own subtree", () => {
    expect(covers("/", "")).toBe(true);
    expect(covers("/", "lib/a.txt")).toBe(true);
    expect(covers("/lib", "lib/a.txt")).toBe(true);
    expect(covers("/lib", "lib/nested/a.txt")).toBe(true);
    expect(covers("/lib", "lib")).toBe(true);
    expect(covers("/lib", "library/a.txt")).toBe(false);
    expect(covers("/lib", "docs/lib/a.txt")).toBe(false);
    expect(covers("", "anything")).toBe(true);
  });
});

describe("ruleFor", () => {
  it("answers null where no anchor of the chain carries a rule", () => {
    expect(ruleFor([], "main")).toBeNull();
    expect(ruleFor([rule("/", "release", "owner")], "main")).toBeNull();
    expect(ruleFor([rule("/lib", "main", "owner")], "main", "docs")).toBeNull();
  });
  it("takes the root's rule alone for a write at the root", () => {
    const rules = [rule("/lib", "main", "developer"), rule("/", "main", "owner")];
    expect(ruleFor(rules, "main", "")).toMatchObject({ anchor: "/", direct_push: "owner" });
  });
  it("composes the chain at its strictest, setting by setting", () => {
    const rules = [
      rule("/", "main", "developer", { delete: "developer", force_push: true, approvals: 1 }),
      rule("/lib", "main", "owner", { delete: "none", force_push: true, approvals: 2 }),
      rule("/lib/nested", "main", "developer", { delete: "owner", force_push: false, approvals: 3 }),
    ];
    expect(ruleFor(rules, "main", "lib/nested/a.txt")).toMatchObject({
      direct_push: "owner",
      delete: "none",
      force_push: false,
      approvals: 3,
    });
  });
  it("lets a directory's rule tighten, never loosen, its ancestor's", () => {
    const looseChild = [rule("/", "main", "owner"), rule("/lib", "main", "developer")];
    expect(ruleFor(looseChild, "main", "lib/a.txt")).toMatchObject({ direct_push: "owner" });
  });
  it("does not touch the rules it read", () => {
    const rules = [rule("/", "main", "developer"), rule("/lib", "main", "owner")];
    ruleFor(rules, "main", "lib/a.txt");
    expect(rules[0].direct_push).toBe("developer");
  });
});

describe("mayCommitDirectly", () => {
  const rules = [rule("/", "main", "owner"), rule("/", "release", "none")];
  it("is the policy's where there is no rule", () => {
    expect(mayCommitDirectly(rules, "feature", "developer")).toBe(true);
    expect(mayCommitDirectly(undefined, "main", "developer")).toBe(true);
  });
  it("follows the rule's circle where there is one", () => {
    expect(mayCommitDirectly(rules, "main", "owner")).toBe(true);
    expect(mayCommitDirectly(rules, "main", "developer")).toBe(false);
    expect(mayCommitDirectly(rules, "release", "owner")).toBe(false);
    expect(mayCommitDirectly(rules, "release", "admin")).toBe(true);
  });
  it("takes an unknown viewer for a developer", () => {
    expect(mayCommitDirectly(rules, "main", undefined)).toBe(false);
    expect(mayCommitDirectly(rules, "feature", undefined)).toBe(true);
  });
});

describe("suggestBranch and branchNameOk", () => {
  it("names the branch after the file", () => {
    expect(suggestBranch("README.md")).toBe("edit-readme");
    expect(suggestBranch("src/Internal_Parser.go")).toBe("edit-internal-parser");
    expect(suggestBranch("docs/a.b.md")).toBe("edit-a-b");
    expect(suggestBranch("")).toBe("edit-file");
  });
  it("keeps the suggestion a name the server takes", () => {
    expect(branchNameOk(suggestBranch("Weird Name.PNG"))).toBe(true);
    expect(branchNameOk("fix-typo")).toBe(true);
    expect(branchNameOk("")).toBe(false);
    expect(branchNameOk("fix/typo")).toBe(false);
    expect(branchNameOk("fix typo")).toBe(false);
    expect(branchNameOk("-fix")).toBe(false);
  });
});

describe("the wire", () => {
  afterEach(() => vi.unstubAllGlobals());

  const json = (status: number, body: unknown): Response =>
    new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

  it("lists every anchor's rules and writes one on its own timeline", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => json(200, { repo: "demo", rules: [rule("/", "main", "owner")] }));
    vi.stubGlobal("fetch", fetchMock);
    expect(await branchRules("demo")).toHaveLength(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/repos/demo/branch-rules");

    await putBranchRule("demo", "release/v2", { direct_push: "none", delete: "owner", force_push: false, approvals: 2 }, "/lib");
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toBe("/api/v1/repos/demo/branch-rules/release/v2?sub=%2Flib");
    expect(init.method).toBe("PUT");
    expect(JSON.parse(init.body as string)).toEqual({ direct_push: "none", delete: "owner", force_push: false, approvals: 2 });
  });

  it("adds a rule at its default, with nothing said", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => json(200, rule("/", "main", "owner")));
    vi.stubGlobal("fetch", fetchMock);
    await putBranchRule("demo", "main");
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/repos/demo/branch-rules/main");
    const sent = JSON.parse((fetchMock.mock.calls[0][1] as RequestInit).body as string);
    expect(sent).toEqual(DEFAULT_RULE);
    expect(sent).toEqual({ direct_push: "owner", delete: "none", force_push: false, approvals: 1 });
  });

  it("reads the owner and the viewer's standing", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, _init?: RequestInit) => json(200, { repo: "demo", owner: "alice", viewer_rank: "owner" })),
    );
    expect(await repoOwner("demo")).toEqual({ repo: "demo", owner: "alice", viewer_rank: "owner" });
  });

  it("lands a protected edit as a branch, a commit on it, and a merge request", async () => {
    const fetchMock = vi.fn(async (_url: string, init: RequestInit) => {
      if (String(init.method) === "POST" && JSON.parse(init.body as string).source) {
        return json(201, { repo: "demo", iid: 7, title: "fix the readme" });
      }
      return json(200, {});
    });
    vi.stubGlobal("fetch", fetchMock);
    const out = await commitViaMergeRequest({
      repo: "demo",
      target: "main",
      branch: "edit-readme",
      base: "c0ffee",
      path: "README.md",
      content: "# demo\n",
      message: "fix the readme\n\nthe heading was wrong",
    });
    expect(out.iid).toBe(7);
    const calls = fetchMock.mock.calls.map(([u, i]) => [String(u).replace("/api/v1", ""), (i as RequestInit).method, JSON.parse((i as RequestInit).body as string)]);
    expect(calls.map((c) => `${c[1]} ${c[0]}`)).toEqual([
      "POST /refs",
      "POST /objects/content",
      "POST /commit",
      "POST /repos/demo/merge-requests",
    ]);
    expect(calls[0][2]).toMatchObject({ repo: "demo", name: "refs/heads/edit-readme", old: "", new: "c0ffee" });
    expect(calls[2][2]).toMatchObject({ repo: "demo", branch: "edit-readme", base: "c0ffee", message: "fix the readme\n\nthe heading was wrong" });
    expect(calls[3][2]).toMatchObject({ source: "edit-readme", target: "main", title: "fix the readme" });
    // the repository's own route names no directory
    expect(calls[0][2]).not.toHaveProperty("sub");
    expect(calls[2][2]).not.toHaveProperty("sub");
    expect(calls[3][2]).not.toHaveProperty("sub");
  });

  it("lands a directory's protected edit in the directory", async () => {
    const fetchMock = vi.fn(async (_url: string, init: RequestInit) => {
      if (String(init.method) === "POST" && JSON.parse(init.body as string).source) {
        return json(201, { repo: "demo", iid: 8, title: "fix a.txt", anchor: "/lib" });
      }
      return json(200, {});
    });
    vi.stubGlobal("fetch", fetchMock);
    const out = await commitViaMergeRequest({
      repo: "demo",
      target: "main",
      branch: "edit-a",
      base: "c0ffee",
      path: "a.txt",
      content: "x\n",
      message: "fix a.txt",
      sub: "/lib",
    });
    expect(out.iid).toBe(8);
    const calls = fetchMock.mock.calls.map(([u, i]) => [String(u).replace("/api/v1", ""), JSON.parse((i as RequestInit).body as string)]);
    expect(calls.map((c) => c[0])).toEqual(["/refs", "/objects/content", "/commit", "/repos/demo/merge-requests"]);
    // the branch is born in the directory, the commit lands in its timeline, the request is its own
    expect(calls[0][1]).toMatchObject({ repo: "demo", sub: "/lib", name: "refs/heads/edit-a", old: "", new: "c0ffee" });
    expect(calls[2][1]).toMatchObject({ repo: "demo", sub: "/lib", branch: "edit-a", base: "c0ffee", changes: [{ path: "a.txt" }] });
    expect(calls[3][1]).toMatchObject({ source: "edit-a", target: "main", sub: "/lib" });
  });

  it("says when the branch was made and the commit was not", async () => {
    const fetchMock = vi.fn(async (_url: string, init: RequestInit) => {
      if (String(init.method) === "POST" && JSON.parse(init.body as string).branch) {
        return new Response('{"error":{"code":"CONFLICT_BASE_MOVED","message":"base moved"}}', { status: 409 });
      }
      return json(200, {});
    });
    vi.stubGlobal("fetch", fetchMock);
    await expect(
      commitViaMergeRequest({ repo: "demo", target: "main", branch: "edit-readme", base: "c0ffee", path: "README.md", content: "x", message: "m" }),
    ).rejects.toThrow(/edit-readme was created, but the commit did not land/);
    expect(fetchMock.mock.calls.map(([, i]) => (i as RequestInit).method)).toEqual(["POST", "POST", "POST"]);
  });
});
