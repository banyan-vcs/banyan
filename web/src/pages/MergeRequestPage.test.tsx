// MergeRequestPage.test.tsx (docs/gateway/service-api.md §3.4): a chat
// message's approve link — ?approve=1 — asks the reader to confirm the
// approval of an open request they have not approved, then drops the
// parameter; a declined confirm, a closed request or an approval already
// given leaves the request untouched — the page is only opened. The ask
// waits for the page to be in front of the reader, and each request gets
// its own ask.
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Link } from "react-router-dom";
import { MergeRequestPage } from "./MergeRequestPage";
import { page, stubGateway, type Call } from "../test/page";

let calls: Call[] = [];
let confirm: ReturnType<typeof vi.fn>;
// The request as the API answers it; a test changes what it needs.
let view: Record<string, unknown>;

const openRequest = (): Record<string, unknown> => ({
  iid: 7,
  repo: "proj",
  title: "the fix",
  state: "open",
  source: "feat",
  target: "main",
  author: "alice",
  anchor: "/",
  created_at: 1,
  source_tip: "b",
  merge_base: "a",
  mergeable: true,
  approvals: [],
  required_approvals: 0,
});

beforeEach(() => {
  confirm = vi.fn(() => true);
  view = openRequest();
  vi.stubGlobal("confirm", confirm);
  calls = stubGateway((path, method) => {
    if (path.endsWith("/api/session")) return { user: "bob", sso: false };
    if (path.endsWith("/api/mode")) return { profile: "standalone", sso: false, providers: [], capabilities: {} };
    if (method === "POST" && path.endsWith("/approve")) return { approvals: ["bob"] };
    if (method === "GET" && /\/merge-requests\/7$/.test(path)) return view;
    if (path.endsWith("/merge-requests/7/comments")) return { comments: [], approval_events: [] };
    return undefined;
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// The request's page at its route, opened at the url.
const at = (url: string) => page(url, "/r/:repo/-/merge_requests/:iid", <MergeRequestPage />);

const approvings = (): Call[] => calls.filter((c) => c.method === "POST" && c.path.endsWith("/approve"));

// hiddenPage makes the document read as a tab the reader is not looking
// at, until show() is called; restore() puts the document back.
function hiddenPage(): { show: () => void; restore: () => void } {
  let visibility: DocumentVisibilityState = "hidden";
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility });
  return {
    show: () => {
      visibility = "visible";
      document.dispatchEvent(new Event("visibilitychange"));
    },
    restore: () => {
      delete (document as { visibilityState?: unknown }).visibilityState;
    },
  };
}

describe("the approve link", () => {
  it("asks once the request is in, approves on yes, and drops the parameter", async () => {
    const { container, getByTestId } = render(at("/r/proj/-/merge_requests/7?approve=1"));
    await waitFor(() => expect(approvings()).toEqual([{ method: "POST", path: "/api/v1/repos/proj/merge-requests/7/approve" }]));
    expect(confirm).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(getByTestId("probe").textContent).toBe(""));
    expect(container.textContent).toContain("the fix");
  });

  it("a declined confirm only opens the request", async () => {
    confirm = vi.fn(() => false);
    vi.stubGlobal("confirm", confirm);
    const { container, getByTestId } = render(at("/r/proj/-/merge_requests/7?approve=1"));
    await waitFor(() => expect(container.textContent).toContain("the fix"));
    await waitFor(() => expect(getByTestId("probe").textContent).toBe(""));
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(approvings()).toEqual([]);
  });

  it("a request already approved, or a closed one, is only opened", async () => {
    view = { ...openRequest(), approvals: ["bob"] };
    let rendered = render(at("/r/proj/-/merge_requests/7?approve=1"));
    await waitFor(() => expect(rendered.getByTestId("probe").textContent).toBe(""));
    expect(confirm).not.toHaveBeenCalled();
    expect(approvings()).toEqual([]);
    cleanup();
    view = { ...openRequest(), state: "merged", merged_by: "carol" };
    rendered = render(at("/r/proj/-/merge_requests/7?approve=1"));
    await waitFor(() => expect(rendered.getByTestId("probe").textContent).toBe(""));
    expect(confirm).not.toHaveBeenCalled();
    expect(approvings()).toEqual([]);
  });

  it("without the parameter nothing is asked", async () => {
    const { container } = render(at("/r/proj/-/merge_requests/7"));
    await waitFor(() => expect(container.textContent).toContain("the fix"));
    expect(confirm).not.toHaveBeenCalled();
    expect(approvings()).toEqual([]);
  });

  it("the ask waits until the page is in front of the reader", async () => {
    const tab = hiddenPage();
    try {
      const { container, getByTestId } = render(at("/r/proj/-/merge_requests/7?approve=1"));
      await waitFor(() => expect(container.textContent).toContain("the fix"));
      // In: the request and the session both — but the tab is not looked
      // at, so nothing is asked and the link stays armed.
      expect(confirm).not.toHaveBeenCalled();
      expect(getByTestId("probe").textContent).toBe("approve=1");
      tab.show();
      await waitFor(() => expect(approvings()).toHaveLength(1));
      await waitFor(() => expect(getByTestId("probe").textContent).toBe(""));
      expect(confirm).toHaveBeenCalledTimes(1);
    } finally {
      tab.restore();
    }
  });

  it("a second link followed inside the page asks for its own request", async () => {
    // The router keeps the component across the two requests: the ask is
    // per request, not per page.
    calls = stubGateway((path, method) => {
      if (path.endsWith("/api/session")) return { user: "bob", sso: false };
      if (path.endsWith("/api/mode")) return { profile: "standalone", sso: false, providers: [], capabilities: {} };
      if (method === "POST" && path.endsWith("/approve")) return { approvals: ["bob"] };
      if (method === "GET" && /\/merge-requests\/[78]$/.test(path)) return { ...view, iid: Number(path.slice(path.lastIndexOf("/") + 1)) };
      if (/\/merge-requests\/[78]\/comments$/.test(path)) return { comments: [], approval_events: [] };
      return undefined;
    });
    const { getByText } = render(
      page(
        "/r/proj/-/merge_requests/7?approve=1",
        "/r/:repo/-/merge_requests/:iid",
        <>
          <MergeRequestPage />
          <Link to="/r/proj/-/merge_requests/8?approve=1">next</Link>
        </>,
      ),
    );
    await waitFor(() => expect(approvings()).toHaveLength(1));
    expect(confirm).toHaveBeenCalledTimes(1);
    fireEvent.click(getByText("next"));
    await waitFor(() => expect(confirm).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(approvings().map((c) => c.path)).toEqual(["/api/v1/repos/proj/merge-requests/7/approve", "/api/v1/repos/proj/merge-requests/8/approve"]));
  });
});
