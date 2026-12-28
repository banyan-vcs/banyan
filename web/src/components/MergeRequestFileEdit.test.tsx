// MergeRequestFileEdit.test.tsx — the inline edit resolves the file where
// the request's branches are: a directory's request (docs/design/subtree-parity.md
// §6) resolves and commits at that directory, the repository's own names none.
// The resolve answers a directory here, so the panel stops before the editor.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { LocaleProvider } from "../i18n";
import { MergeRequestFileEdit } from "./MergeRequestFileEdit";

describe("MergeRequestFileEdit", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  function mount(sub?: string): { f: ReturnType<typeof vi.fn>; page: ReturnType<typeof within> } {
    const f = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) =>
      new Response(JSON.stringify({ type: "tree", oid: "", size: 0 }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", f);
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const view = render(
      <QueryClientProvider client={qc}>
        <LocaleProvider>
          <MergeRequestFileEdit repo="demo" sub={sub} branch="topic" base={"7".repeat(40)} path="a.txt" defaultMessage="update a.txt" onDone={() => {}} />
        </LocaleProvider>
      </QueryClientProvider>,
    );
    return { f, page: within(view.container) };
  }

  const resolveBody = (f: ReturnType<typeof vi.fn>): Record<string, unknown> => {
    const call = f.mock.calls.find((c) => String(c[0]) === "/api/v1/resolve");
    expect(call).toBeTruthy();
    return JSON.parse(String(call![1]?.body)) as Record<string, unknown>;
  };

  it("resolves the file at the directory a directory's request names", async () => {
    const { f, page } = mount("/lib");
    await waitFor(() => expect(page.getByText(/is not a file on topic/)).toBeTruthy());
    expect(resolveBody(f)).toEqual({ repo: "demo", rev: "topic", path: "a.txt", sub: "/lib" });
  });

  it("names no directory for the repository's own request", async () => {
    const { f, page } = mount();
    await waitFor(() => expect(page.getByText(/is not a file on topic/)).toBeTruthy());
    expect(resolveBody(f)).toEqual({ repo: "demo", rev: "topic", path: "a.txt" });
  });
});
