// CommandPalette.test.tsx — the ⌘K palette's contract: grouped entries from
// the shared list queries, filter narrowing, ↑↓/↵/esc keyboard flow, and
// the theme command actually writing the three-state choice.
import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { CommandPalette } from "./CommandPalette";
import { LocaleProvider } from "../i18n";
import { ModeProvider } from "../mode";

function stubMatchMedia(): void {
  Object.defineProperty(window, "matchMedia", {
    writable: true,
    value: (q: string) => ({ matches: false, media: q, addListener(): void {}, removeListener(): void {}, addEventListener(): void {}, removeEventListener(): void {} }),
  });
}

function stubAPI(): void {
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/api/mode")) {
      return new Response(
        JSON.stringify({
          profile: "standalone", sso: false, providers: [],
          capabilities: ["groups", "mergeRequests"],
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    if (url.includes("/api/v1/repos")) {
      return new Response(
        JSON.stringify({ repos: [{ id: "demo", defaultBranch: "main", updatedAt: 1700000000 }] }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    if (url.includes("/api/v1/merge-requests")) {
      return new Response(
        JSON.stringify({ merge_requests: [{ repo: "demo", iid: 6, title: "fold the sidebar", state: "open" }] }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    return new Response("{}", { headers: { "Content-Type": "application/json" } });
  }));
}

function tree(onClose: () => void): React.ReactElement {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <ModeProvider>
          <MemoryRouter>
            <CommandPalette onClose={onClose} />
          </MemoryRouter>
        </ModeProvider>
      </LocaleProvider>
    </QueryClientProvider>
  );
}

describe("the command palette", () => {
  beforeEach(() => {
    stubMatchMedia();
    stubAPI();
    localStorage.clear();
  });
  afterEach(() => {
    cleanup(); // this suite runs without RTL's automatic cleanup
    vi.unstubAllGlobals();
  });

  it("renders the three groups and navigates on Enter", async () => {
    const onClose = vi.fn();
    render(tree(onClose));
    await waitFor(() => expect(screen.getAllByText("demo").length).toBeGreaterThan(0));
    expect(screen.getByText("go to")).toBeTruthy();
    expect(screen.getByText("commands")).toBeTruthy();
    // first visible entry is the repo; Enter navigates (a Link-less run())
    const dialog = screen.getByRole("dialog");
    fireEvent.keyDown(dialog, { key: "Enter" });
    await waitFor(() => expect(onClose).toHaveBeenCalled());
  });

  it("narrows as the query types", async () => {
    render(tree(vi.fn()));
    await waitFor(() => expect(screen.getAllByText("demo").length).toBeGreaterThan(0));
    const dialog = screen.getByRole("dialog");
    fireEvent.change(screen.getByRole("textbox"), { target: { value: "new repo" } });
    await waitFor(() => expect(dialog.querySelectorAll(".p-item")).toHaveLength(1));
  });

  it("walks with ArrowDown and the theme command writes the choice", async () => {
    const onClose = vi.fn();
    render(tree(onClose));
    await waitFor(() => expect(screen.getAllByText("demo").length).toBeGreaterThan(0));
    const dialog = screen.getByRole("dialog");
    const items = dialog.querySelectorAll(".p-item");
    // walk to the last entry (the theme command) and run it
    for (let i = 0; i < items.length; i++) fireEvent.keyDown(dialog, { key: "ArrowDown" });
    expect(dialog.querySelectorAll(".p-item.sel")).toHaveLength(1);
    fireEvent.keyDown(dialog, { key: "Enter" });
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(localStorage.getItem("banyan.theme")).toBe("light");
  });

  it("closes on Escape", async () => {
    const onClose = vi.fn();
    render(tree(onClose));
    await waitFor(() => expect(screen.getByRole("dialog")).toBeTruthy());
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(onClose).toHaveBeenCalled();
  });
});
