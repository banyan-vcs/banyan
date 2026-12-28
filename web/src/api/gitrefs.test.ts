import { afterEach, describe, expect, it, vi } from "vitest";
import { branchesOf, listRefs, parseAdvertisement } from "./gitrefs";

// pkt helper: encode one pkt-line
function pkt(line: string): Buffer {
  const payload = Buffer.from(line, "utf8");
  const head = (payload.length + 4).toString(16).padStart(4, "0");
  return Buffer.concat([Buffer.from(head, "ascii"), payload]);
}

const adv = Buffer.concat([
  pkt("# service=git-upload-pack\n"),
  Buffer.from("0000", "ascii"),
  // HEAD carries the symref capability after NUL
  pkt("0000000000000000000000000000000000000000 HEAD\0symref=HEAD:refs/heads/main object-format=sha1 agent=git/2.47\n"),
  pkt("1111111111111111111111111111111111111111 refs/heads/feature\n"),
  pkt("2222222222222222222222222222222222222222 refs/heads/zebra\n"),
  pkt("3333333333333333333333333333333333333333 refs/heads/main\n"),
  pkt("4444444444444444444444444444444444444444 refs/tags/v1\n"),
  Buffer.from("0000", "ascii"),
]);

describe("parseAdvertisement", () => {
  it("reads refs, drops the service header, keeps capabilities", () => {
    const ad = parseAdvertisement(new Uint8Array(adv));
    expect(ad.refs.map((r) => r.name)).toEqual([
      "HEAD",
      "refs/heads/feature",
      "refs/heads/zebra",
      "refs/heads/main",
      "refs/tags/v1",
    ]);
    expect(ad.capabilities).toContain("symref=HEAD:refs/heads/main");
    expect(ad.defaultBranch).toBe("main");
  });

  it("distills branches with the default first", () => {
    const ad = parseAdvertisement(new Uint8Array(adv));
    const rows = branchesOf(ad);
    expect(rows[0]).toEqual({ name: "main", oid: "3333333333333333333333333333333333333333", isDefault: true });
    expect(rows.map((r) => r.name)).toEqual(["main", "feature", "zebra"]);
  });

  it("accepts 64-hex oids (sha256 repos)", () => {
    const oid = "a".repeat(64);
    const raw = Buffer.concat([pkt(`${oid} refs/heads/main\n`), Buffer.from("0000", "ascii")]);
    const ad = parseAdvertisement(new Uint8Array(raw));
    expect(ad.refs[0].oid).toBe(oid);
  });
});

// A directory's branches are advertised at its own clone address
// (docs/design/subtree-parity.md §6); the root repository's at its.
describe("listRefs", () => {
  afterEach(() => vi.unstubAllGlobals());

  function stub(): ReturnType<typeof vi.fn> {
    const f = vi.fn(async () => new Response(adv, { status: 200 }));
    vi.stubGlobal("fetch", f);
    return f;
  }

  it("reads the repository's advertisement", async () => {
    const f = stub();
    const ad = await listRefs("demo");
    expect(f).toHaveBeenCalledTimes(1);
    expect(String(f.mock.calls[0][0])).toBe("/r/demo.git/info/refs?service=git-upload-pack");
    expect(ad.defaultBranch).toBe("main");
  });

  it("reads a directory's at its own clone address", async () => {
    const f = stub();
    const ad = await listRefs("demo", "/lib/nested");
    expect(f).toHaveBeenCalledTimes(1);
    expect(String(f.mock.calls[0][0])).toBe("/r/demo.git/tree/lib/nested/info/refs?service=git-upload-pack");
    // the same advertisement, at the directory's address: the stub answers one list
    expect(branchesOf(ad).map((b) => b.name)).toEqual(["main", "feature", "zebra"]);
  });

  it("encodes the repository and the directory's segments", async () => {
    const f = stub();
    await listRefs("a b", "/c d");
    expect(String(f.mock.calls[0][0])).toBe("/r/a%20b.git/tree/c%20d/info/refs?service=git-upload-pack");
  });
});
