// App.test.tsx — the admin-reset fence's route gate: behind mustChange
// only the profile (its password form) and the login round-trip stay
// reachable; everything else — token and SSH-key pages included —
// redirects until a self-chosen password is set. The render test pins the
// guard's placement too: an early return ABOVE the hooks once changed the
// hook count between renders and crashed React (#300, caught live on the
// demo stack). The subtree routes ride the same tree (second group).
import { describe, expect, it, vi, afterEach, beforeEach } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { AppRoutes, mustChangeAllowed } from "./App";
import { LocaleProvider } from "./i18n";
import { ModeProvider } from "./mode";
import { SessionProvider } from "./session";

describe("mustChangeAllowed", () => {
  it("allows the profile page and the login round-trip", () => {
    expect(mustChangeAllowed("/settings/profile")).toBe(true);
    expect(mustChangeAllowed("/login")).toBe(true);
    expect(mustChangeAllowed("/login?back=%2F")).toBe(true);
  });
  it("blocks repo pages, settings siblings, and the mint faces", () => {
    expect(mustChangeAllowed("/")).toBe(false);
    expect(mustChangeAllowed("/r/demo")).toBe(false);
    expect(mustChangeAllowed("/settings/tokens")).toBe(false);
    expect(mustChangeAllowed("/settings/ssh-keys")).toBe(false);
    expect(mustChangeAllowed("/settings")).toBe(false); // redirects to profile anyway
  });
});

function stubMatchMedia(): void {
  // jsdom ships no matchMedia; the theme code only reads it
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: (q: string) => ({ matches: false, media: q, addListener(): void {}, removeListener(): void {}, addEventListener(): void {}, removeEventListener(): void {} }),
  });
}

function stubAPI(session: Record<string, unknown> | null): void {
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/api/session")) {
      return new Response(session === null ? null : JSON.stringify(session), {
        status: session === null ? 401 : 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    if (url.includes("/api/mode")) {
      return new Response(
        JSON.stringify({
          profile: "standalone", sso: false, providers: [],
          capabilities: ["groups", "settings", "tokens", "sshKeys", "mergeRequests", "branches", "code", "history", "createRepos"],
        }),
        { headers: { "Content-Type": "application/json" } }
      );
    }
    return new Response("{}", { headers: { "Content-Type": "application/json" } });
  }));
}

function tree(at = "/r/demo"): React.ReactElement {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <ModeProvider>
          <SessionProvider>
            <MemoryRouter initialEntries={[at]}>
              <AppRoutes />
            </MemoryRouter>
          </SessionProvider>
        </ModeProvider>
      </LocaleProvider>
    </QueryClientProvider>
  );
}

describe("the fence in the router", () => {
  afterEach(() => vi.unstubAllGlobals());
  beforeEach(() => stubMatchMedia());

  it("redirects a must-change session to the profile page without crashing", async () => {
    stubAPI({ user: "alice", sso: false, mustChange: true });
    render(tree());
    // lands on the profile page and shows the explaining banner — and the
    // render itself is the regression: a guard above the hooks crashed it
    await waitFor(() => expect(screen.getByText(/reset by an administrator/i)).toBeTruthy());
    expect(screen.getByRole("button", { name: /change password/i })).toBeTruthy();
  });

  it("leaves a clean session on its route", async () => {
    stubAPI({ user: "alice", sso: false });
    render(tree());
    // the repo home rendered (refs stub answers {} → the empty-branch note)
    await waitFor(() => expect(screen.getByText(/no branches yet/i)).toBeTruthy());
  });

  it("wears the site's wordmark on the shell and the door", async () => {
    // the brand's degree, the one mark the wordmark carries on the site, is
    // on the top bar's name and on the login door's; the door's sky carries
    // the shooting star as its first layer, behind the text
    stubAPI({ user: "alice", sso: false });
    const shell = render(tree());
    await waitFor(() => expect(screen.getByText(/no branches yet/i)).toBeTruthy());
    expect(document.querySelector("header .brand .brand-dot")?.textContent).toBe("°");
    expect(document.querySelector("header .brand")?.textContent).toBe("banyan°");
    shell.unmount();
    stubAPI(null);
    render(tree("/login"));
    await waitFor(() => expect(document.querySelector(".login-hero .shoot")).toBeTruthy());
    expect(document.querySelector(".login-wordmark")?.textContent).toBe("banyan°");
    expect(document.querySelector(".login-hero")?.firstElementChild?.classList.contains("shoot")).toBe(true);
  });
});

// A directory's own pages (docs/design/subtree-parity.md §6): under
// /r/<repo>/-/subtrees/<dir> the repository's pages render inside the
// directory — the data carries sub, the advertisement is the directory's,
// the sidebar and the trail name it, and every directory row opens its own
// view. The repository's own pages carry no sub.
// repoGroups — the group labels the pages build a repository's links by
// (repo.ts); a grouped route is answered with its label.
// view7 — fields laid over request !7's detail answer.
function stubSubtreeAPI(repoGroups: Record<string, string> = {}, view7: Record<string, unknown> = {}): ReturnType<typeof vi.fn> {
  const pkt = (line: string): string => (line.length + 4).toString(16).padStart(4, "0") + line;
  const listing = [
    { name: "a.txt", type: "blob", mode: "100644", oid: "3".repeat(40), size: 12 },
    { name: "nested", type: "tree", mode: "040000", oid: "4".repeat(40) },
  ];
  const withFeature = [
    pkt("# service=git-upload-pack\n"),
    "0000",
    pkt(`${"1".repeat(40)} HEAD\0symref=HEAD:refs/heads/main\n`),
    pkt(`${"2".repeat(40)} refs/heads/main\n`),
    pkt(`${"8".repeat(40)} refs/heads/feature\n`),
    "0000",
  ].join("");
  const libRequest = {
    repo: "demo", iid: 7, title: "lib: the topic", source: "topic", target: "main", anchor: "/lib",
    state: "open", author: "ada", source_head: "", merge_commit: "", merged_by: "", created_at: 1700000000, updated_at: 1700000000,
  };
  const rootRequest = { ...libRequest, iid: 3, title: "root: the fix", source: "fix", anchor: "/" };
  const libView = { ...libRequest, source_tip: "7".repeat(40), mergeable: true, merge_base: "6".repeat(40), approvals: [], required_approvals: 1, ...view7 };
  const f = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://console");
    const json = (body: unknown, status = 200): Response =>
      new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    if (url.pathname === "/api/session") return json({ user: "alice", sso: false });
    if (url.pathname === "/api/mode") {
      return json({
        profile: "standalone", sso: false, providers: [],
        capabilities: { code: true, history: true, branches: true, mergeRequests: true, subtrees: true, groups: true },
      });
    }
    if (url.pathname === "/api/v1/groups") return json({ groups: [], repoGroups });
    if (url.pathname.endsWith("/info/refs")) return new Response(withFeature);
    if (url.pathname === "/api/v1/tree") {
      return json({ repo: "demo", rev: "main", path: url.searchParams.get("path"), count: listing.length, entries: listing });
    }
    if (url.pathname === "/api/v1/log") {
      return json({
        repo: "demo", from: "", count: 1,
        entries: [{ oid: "5".repeat(40), subject: "the directory's commit", author: "Ada <ada@example>", when: 1700000000, parents: 1 }],
      });
    }
    if (url.pathname === "/api/v1/blame" || url.pathname === "/api/v1/diff") {
      return new Response("", { headers: { "Content-Type": "text/plain" } });
    }
    if (url.pathname === "/api/v1/subtrees") return json({ repo: "demo", defaultBranch: "main", subtrees: [] });
    if (url.pathname === "/api/v1/refs" || url.pathname === "/api/v1/commit") return json({});
    if (url.pathname === "/api/v1/resolve") return json({ type: "tree", oid: "", size: 0 });
    if (url.pathname === "/api/v1/repos/demo/merge-requests") {
      if (init?.method === "POST") return json({ ...libRequest, ...JSON.parse(String(init.body)), iid: 8 }, 201);
      const sub = url.searchParams.get("sub");
      // a directory lists its own; the repository's own list spans every anchor
      return json({ repo: "demo", merge_requests: sub === "/lib" ? [libRequest] : sub === null ? [libRequest, rootRequest] : [] });
    }
    if (url.pathname === "/api/v1/repos/demo/merge-requests/7") return json(libView);
    if (url.pathname === "/api/v1/repos/demo/merge-requests/7/comments") return json({ comments: [], approval_events: [] });
    return json({});
  });
  vi.stubGlobal("fetch", f);
  return f;
}

/** hit — the first request to a pathname, parsed. */
function hit(f: ReturnType<typeof vi.fn>, pathname: string): URL | undefined {
  return f.mock.calls.map((c) => new URL(String(c[0]), "http://console")).find((u) => u.pathname === pathname);
}

/** posted — the JSON bodies POSTed to a pathname, in order. */
function posted(f: ReturnType<typeof vi.fn>, pathname: string): Record<string, unknown>[] {
  return f.mock.calls
    .filter((c) => new URL(String(c[0]), "http://console").pathname === pathname && c[1]?.method === "POST")
    .map((c) => JSON.parse(String(c[1]?.body)) as Record<string, unknown>);
}

const hrefs = (root: ParentNode, selector: string): (string | null)[] =>
  Array.from(root.querySelectorAll(selector)).map((a) => (a as HTMLAnchorElement).getAttribute("href"));

describe("a directory's own pages", () => {
  // no vitest globals here: the rendered trees are taken down by hand
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });
  beforeEach(() => stubMatchMedia());

  it("browses the directory with the repository's page carrying sub", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib/tree?ref=main"));
    const page = within(view.container);
    const q = (selector: string): Element | null => view.container.querySelector(selector);
    await waitFor(() => expect(page.getByText("nested")).toBeTruthy());
    // the listing is the directory's, read at the repository
    expect(hit(f, "/api/v1/tree")?.searchParams.get("sub")).toBe("/lib");
    expect(hit(f, "/api/v1/tree")?.searchParams.get("repo")).toBe("demo");
    // the advertisement is the directory's own address, never the root's
    expect(f.mock.calls.map((c) => String(c[0]))).toContain("/r/demo.git/tree/lib/info/refs?service=git-upload-pack");
    expect(f.mock.calls.map((c) => String(c[0]))).not.toContain("/r/demo.git/info/refs?service=git-upload-pack");
    // the title names the repository and the directory; the trail runs from the root
    expect(q("h1 code")?.textContent).toBe("demo/lib");
    expect(hrefs(q(".crumb-top")!, "a")).toEqual(["/r/demo", "/r/demo/-/subtrees/lib/tree"]);
    expect(q(".crumb-top .crumb-here")?.textContent).toBe("/lib");
    // the sidebar carries the directory's destinations and names it
    expect(q(".side-title")?.textContent).toBe("demo · /lib");
    expect(hrefs(q(".sidebar")!, "a.side-item")).toEqual([
      "/r/demo/-/subtrees/lib/tree",
      "/r/demo/-/subtrees/lib/history",
      "/r/demo/-/subtrees/lib/branches",
      "/r/demo/-/subtrees/lib/merge_requests",
    ]);
    expect(q(".side-item.active")?.textContent).toBe("Code");
    // every directory row opens its own view; the listing's links stay in the directory
    expect(page.getByText("as a subtree").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/nested/tree?ref=main");
    expect(page.getByText("a.txt").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/tree/a.txt?ref=main");
  });

  it("lands a URL that names the directory alone on its tree, and one that names none on the subtree page", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib"));
    await waitFor(() => expect(hit(f, "/api/v1/tree")).toBeTruthy());
    expect(hit(f, "/api/v1/tree")?.searchParams.get("sub")).toBe("/lib");
    view.unmount();
    const g = stubSubtreeAPI();
    render(tree("/r/demo/-/subtrees"));
    await waitFor(() => expect(hit(g, "/api/v1/subtrees")).toBeTruthy());
    expect(hit(g, "/api/v1/tree")).toBeUndefined();
  });

  it("walks the directory's history on the grouped shape, each commit the repository's own page", async () => {
    const f = stubSubtreeAPI({ demo: "platform" });
    const view = render(tree("/r/platform/demo/-/subtrees/lib/history?ref=main"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText("the directory's commit")).toBeTruthy());
    expect(hit(f, "/api/v1/log")?.searchParams.get("sub")).toBe("/lib");
    expect(hit(f, "/api/v1/log")?.searchParams.get("repo")).toBe("demo");
    expect(page.getByText("the directory's commit").getAttribute("href")).toBe(`/r/platform/demo/commit/${"5".repeat(40)}`);
    // the row is a timeline entry: the oid chip opens the same commit as the subject
    expect(view.container.querySelectorAll(".g-item").length).toBe(1);
    expect(view.container.querySelector(".g-item .g-oid")?.getAttribute("href")).toBe(`/r/platform/demo/commit/${"5".repeat(40)}`);
    expect(view.container.querySelector(".side-title")?.textContent).toBe("platform / demo · /lib");
    expect(hrefs(view.container.querySelector(".crumb-top")!, "a")).toEqual([
      "/groups/platform",
      "/r/platform/demo",
      "/r/platform/demo/-/subtrees/lib/tree",
    ]);
  });

  it("blames the directory's file and returns to it", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib/blame/nested/a.txt?ref=main"));
    await waitFor(() => expect(hit(f, "/api/v1/blame")).toBeTruthy());
    expect(hit(f, "/api/v1/blame")?.searchParams.get("path")).toBe("nested/a.txt");
    expect(hit(f, "/api/v1/blame")?.searchParams.get("sub")).toBe("/lib");
    expect(within(view.container).getByText("← back to the file").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/tree/nested/a.txt?ref=main");
  });

  it("leaves the repository's own pages without a sub", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/tree?ref=main"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText("nested")).toBeTruthy());
    expect(hit(f, "/api/v1/tree")?.searchParams.has("sub")).toBe(false);
    expect(f.mock.calls.map((c) => String(c[0]))).toContain("/r/demo.git/info/refs?service=git-upload-pack");
    expect(page.getByText("as a subtree").getAttribute("href")).toBe("/r/demo/-/subtrees/nested/tree?ref=main");
    expect(view.container.querySelector("h1 code")?.textContent).toBe("demo");
  });
});

// A directory's branches and merge requests (docs/design/subtree-parity.md
// §4, §6): the advertisement is the directory's, the ref CAS and the open
// carry sub, a request opens on the directory's page, and the repository's
// own list names a directory's request by its directory.
describe("a directory's branches and merge requests", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });
  beforeEach(() => stubMatchMedia());

  it("manages the directory's branches through the ref CAS with sub", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib/branches"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText("feature")).toBeTruthy());
    expect(f.mock.calls.map((c) => String(c[0]))).toContain("/r/demo.git/tree/lib/info/refs?service=git-upload-pack");
    expect(view.container.querySelector("h1 code")?.textContent).toBe("demo/lib");
    // the rows link into the directory; a head is the repository's own commit
    expect(page.getByText("feature").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/tree?ref=feature");
    expect(page.getByText("88888888").getAttribute("href")).toBe(`/r/demo/commit/${"8".repeat(40)}`);
    fireEvent.change(page.getByPlaceholderText("new branch"), { target: { value: "fresh" } });
    fireEvent.click(page.getByRole("button", { name: "create" }));
    await waitFor(() => expect(posted(f, "/api/v1/refs")).toHaveLength(1));
    // born in the directory, off the default branch's view there
    expect(posted(f, "/api/v1/refs")[0]).toEqual({ repo: "demo", sub: "/lib", name: "refs/heads/fresh", old: "", new: "2".repeat(40) });
    window.confirm = vi.fn(() => true);
    fireEvent.click(within(page.getByText("feature").closest("tr")!).getByRole("button", { name: "delete" }));
    await waitFor(() => expect(posted(f, "/api/v1/refs")).toHaveLength(2));
    expect(posted(f, "/api/v1/refs")[1]).toMatchObject({ repo: "demo", sub: "/lib", name: "refs/heads/feature", new: "" });
  });

  it("lists the directory's merge requests and opens one there", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib/merge_requests"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText("lib: the topic")).toBeTruthy());
    expect(hit(f, "/api/v1/repos/demo/merge-requests")?.searchParams.get("sub")).toBe("/lib");
    expect(f.mock.calls.map((c) => String(c[0]))).toContain("/r/demo.git/tree/lib/info/refs?service=git-upload-pack");
    expect(page.getByText("lib: the topic").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/merge_requests/7");
    // the directory's own list names no directory: every row is the directory's
    expect(page.getByText("!7")).toBeTruthy();
    expect(page.queryByText("/lib!7")).toBeNull();
    expect(view.container.querySelector("h1 code")?.textContent).toBe("demo/lib");
    expect(view.container.querySelector(".side-item.active")?.textContent).toBe("Merge Requests");
    expect(hrefs(view.container.querySelector(".crumb-top")!, "a")).toEqual([
      "/r/demo",
      "/r/demo/-/subtrees/lib/tree",
      "/r/demo/-/subtrees/lib/merge_requests",
    ]);
    const [source, target] = Array.from(view.container.querySelectorAll("select"));
    fireEvent.change(source, { target: { value: "main" } });
    fireEvent.change(target, { target: { value: "main" } });
    fireEvent.change(page.getByPlaceholderText("title"), { target: { value: "lib: another" } });
    fireEvent.click(page.getByRole("button", { name: "open request" }));
    await waitFor(() => expect(posted(f, "/api/v1/repos/demo/merge-requests")).toHaveLength(1));
    expect(posted(f, "/api/v1/repos/demo/merge-requests")[0]).toEqual({ source: "main", target: "main", title: "lib: another", sub: "/lib" });
  });

  it("shows a directory's request on the directory's page, the trail naming it", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/subtrees/lib/merge_requests/7"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText(/!7 lib: the topic/)).toBeTruthy());
    expect(hit(f, "/api/v1/repos/demo/merge-requests/7")).toBeTruthy();
    expect(view.container.querySelector("p.muted code")?.textContent).toBe("demo/lib");
    expect(hrefs(view.container.querySelector(".crumb-top")!, "a")).toEqual([
      "/r/demo",
      "/r/demo/-/subtrees/lib/tree",
      "/r/demo/-/subtrees/lib/merge_requests",
    ]);
    expect(view.container.querySelector(".crumb-top .crumb-here")?.textContent).toBe("!7");
    expect(view.container.querySelector(".side-item.active")?.textContent).toBe("Merge Requests");
  });

  it("carries the merge request's verdict on its merge box: green while it can merge, red on a conflict", async () => {
    stubSubtreeAPI();
    const mergeable = render(tree("/r/demo/-/subtrees/lib/merge_requests/7"));
    await waitFor(() => expect(within(mergeable.container).getByText(/!7 lib: the topic/)).toBeTruthy());
    // the identity is the hero card; the merge box answers with the status green
    expect(mergeable.container.querySelector(".mr-hero h1")?.textContent).toContain("lib: the topic");
    expect(mergeable.container.querySelector(".merge-box.ok")).toBeTruthy();
    expect(mergeable.container.querySelector(".merge-box.conf")).toBeNull();
    mergeable.unmount();
    stubSubtreeAPI({}, { mergeable: false, conflicts: ["src/a.txt"] });
    const conflict = render(tree("/r/demo/-/subtrees/lib/merge_requests/7"));
    await waitFor(() => expect(conflict.container.querySelector(".merge-box.conf")).toBeTruthy());
    expect(conflict.container.querySelector(".merge-box.ok")).toBeNull();
  });

  it("names a directory's request by its directory in the repository's own list", async () => {
    const f = stubSubtreeAPI();
    const view = render(tree("/r/demo/-/merge_requests"));
    const page = within(view.container);
    await waitFor(() => expect(page.getByText("lib: the topic")).toBeTruthy());
    expect(hit(f, "/api/v1/repos/demo/merge-requests")?.searchParams.has("sub")).toBe(false);
    expect(page.getByText("/lib!7")).toBeTruthy();
    expect(page.getByText("lib: the topic").getAttribute("href")).toBe("/r/demo/-/subtrees/lib/merge_requests/7");
    expect(page.getByText("!3")).toBeTruthy();
    expect(page.getByText("root: the fix").getAttribute("href")).toBe("/r/demo/-/merge_requests/3");
  });
});
