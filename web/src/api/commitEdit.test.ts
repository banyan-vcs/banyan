// commitEdit.test.ts — the blob-oid composition is load-bearing: a missing
// set() offset once made the content overwrite the header, so every web
// edit (tree and merge request alike) landed as "hash mismatch" on the server. The
// helper is pinned against git's reference values, node-computed here; the
// commit's wire shape follows.
import { createHash } from "node:crypto";
import { afterEach, describe, expect, it, vi } from "vitest";
import { blobOidHex, commitFileEdit } from "./commitEdit";

const gitBlobOid = (content: string): string => {
  const bytes = Buffer.from(content, "utf8");
  return createHash("sha1").update(`blob ${bytes.length}\0`).update(bytes).digest("hex");
};

describe("blobOidHex", () => {
  it("computes git blob oids byte-exactly (incl. empty + non-ascii)", async () => {
    const cases = ["hello browser\n", "package main\n\nfunc main() {}\n", "", "ünïcode ✓\n"];
    for (const c of cases) {
      expect(await blobOidHex(c)).toBe(gitBlobOid(c));
    }
    expect(await blobOidHex("")).toBe("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"); // git's empty blob
  });
});

// The commit lands on a directory's timeline when a sub is given
// (docs/design/subtree-parity.md §6); the repository's own names none.
describe("commitFileEdit", () => {
  afterEach(() => vi.unstubAllGlobals());

  const edit = (sub?: string): Promise<void> =>
    commitFileEdit({ repo: "demo", branch: "main", base: "c0ffee", path: "a.txt", content: "x\n", message: "edit a.txt", sub });

  const stub = (): ReturnType<typeof vi.fn> => {
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      new Response("{}", { status: 200, headers: { "content-type": "application/json" } }),
    );
    vi.stubGlobal("fetch", fetchMock);
    return fetchMock;
  };
  const commitBody = (fetchMock: ReturnType<typeof vi.fn>): Record<string, unknown> =>
    JSON.parse((fetchMock.mock.calls[1][1] as RequestInit | undefined)?.body as string) as Record<string, unknown>;

  it("names the directory on the commit; the blob is the repository's object either way", async () => {
    const fetchMock = stub();
    await edit("/lib");
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/objects/content");
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/commit");
    expect(commitBody(fetchMock)).toMatchObject({ repo: "demo", branch: "main", base: "c0ffee", sub: "/lib", changes: [{ path: "a.txt", blob: gitBlobOid("x\n") }] });
  });

  it("names no directory on the repository's own", async () => {
    const fetchMock = stub();
    await edit();
    expect(commitBody(fetchMock)).not.toHaveProperty("sub");
  });
});
