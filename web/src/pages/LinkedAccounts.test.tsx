// LinkedAccounts.test.tsx — the profile page's linked-identities section
// (docs/web/web-layer.md §2a): each feishu provider of /api/mode is a row —
// bound, with the provider's name for the person and an unbind that DELETEs
// at the gateway and refetches the session; or unbound, a plain link into
// the authorization round trip. The outcome the callback leaves on the URL
// is said once and wiped.
import { cleanup, render, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useSearchParams } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { LocaleProvider } from "../i18n";
import { SessionProvider } from "../session";
import { ModeProvider } from "../mode";
import { LinkedAccountsSection } from "./ProfilePage";

// what the stubbed gateway answers: the session's bindings, the mode's
// provider list, and the calls that went out
let identities: { provider: string; name: string; linkedAt: number }[] = [];
let providers: { id: string; kind: string; label: string }[] = [];
const calls: { method: string; path: string }[] = [];

function json(body: unknown): Response {
  return new Response(JSON.stringify(body), { headers: { "content-type": "application/json" } });
}

beforeEach(() => {
  identities = [];
  calls.length = 0;
  providers = [{ id: "feishu", kind: "feishu", label: "飞书登录" }];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL, init?: RequestInit): Promise<Response> => {
      const path = String(input).replace(/^https?:\/\/[^/]+/, "");
      const method = init?.method ?? "GET";
      calls.push({ method, path });
      if (path.endsWith("/api/session")) return json({ user: "alice", sso: false, identities });
      if (path.endsWith("/api/mode")) return json({ profile: "standalone", sso: true, providers, capabilities: {} });
      if (method === "DELETE" && path === "/api/v1/auth/sso/identities/feishu") {
        identities = [];
        return json({ unlinked: true });
      }
      return json({});
    }),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// Where the router ended up, so the test can see the URL wiped.
function Probe(): ReactNode {
  const [params] = useSearchParams();
  return <span data-testid="probe">{params.toString()}</span>;
}

function page(url: string): ReactNode {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <MemoryRouter initialEntries={[url]}>
          <SessionProvider>
            <ModeProvider>
              <Routes>
                <Route path="/settings/profile" element={<><LinkedAccountsSection /><Probe /></>} />
              </Routes>
            </ModeProvider>
          </SessionProvider>
        </MemoryRouter>
      </LocaleProvider>
    </QueryClientProvider>
  );
}

describe("the linked-identities section", () => {
  it("renders nothing without an identity provider behind the gateway", async () => {
    providers = [{ id: "gitlab", kind: "gitlab", label: "GitLab" }];
    const { container } = render(page("/settings/profile"));
    await waitFor(() => expect(calls.some((c) => c.path.endsWith("/api/mode"))).toBe(true));
    await waitFor(() => expect(container.querySelector("section")).toBeNull());
  });

  it("a WeCom provider is a row too, beside the others; a gitlab one is not", async () => {
    providers = [
      { id: "gitlab", kind: "gitlab", label: "GitLab" },
      { id: "wecom", kind: "wecom", label: "企业微信登录" },
    ];
    const { container } = render(page("/settings/profile"));
    const a = (await waitFor(() => {
      const el = container.querySelector("a[href='/api/auth/wecom/link']") as HTMLAnchorElement;
      expect(el).toBeTruthy();
      return el;
    })) as HTMLAnchorElement;
    expect(a.textContent).toBe("link 企业微信登录");
    expect(container.querySelectorAll("li")).toHaveLength(1);
  });

  it("an unbound provider is a plain link into the authorization round trip", async () => {
    const { container } = render(page("/settings/profile"));
    const a = (await waitFor(() => {
      const el = container.querySelector("a[href='/api/auth/feishu/link']") as HTMLAnchorElement;
      expect(el).toBeTruthy();
      return el;
    })) as HTMLAnchorElement;
    expect(a.textContent).toBe("link 飞书登录");
    expect(container.querySelector("button")).toBeNull();
  });

  it("a bound one shows the provider's name for the person; unbind DELETEs and refetches", async () => {
    identities = [{ provider: "feishu", name: "张三", linkedAt: 7 }];
    const { container } = render(page("/settings/profile"));
    const btn = (await waitFor(() => {
      const el = [...container.querySelectorAll("button")].find((b) => b.textContent === "unlink") as HTMLButtonElement;
      expect(el).toBeTruthy();
      return el;
    })) as HTMLButtonElement;
    expect(container.textContent).toContain("linked as 张三");
    btn.click();
    await waitFor(() => expect(calls).toContainEqual({ method: "DELETE", path: "/api/v1/auth/sso/identities/feishu" }));
    // the row follows the session the server now answers
    await waitFor(() => expect(container.querySelector("a[href='/api/auth/feishu/link']")).toBeTruthy());
    expect(container.textContent).not.toContain("张三");
  });

  it("says the outcome the callback left on the URL, once, and wipes it", async () => {
    const { container, getByTestId } = render(page("/settings/profile?sso=linked"));
    await waitFor(() => expect(container.querySelector(".ok-box")?.textContent).toBe("the identity is linked to this account."));
    await waitFor(() => expect(getByTestId("probe").textContent).toBe(""));
  });

  it("words a taken identity and a lost session as errors", async () => {
    const first = render(page("/settings/profile?sso=taken"));
    await waitFor(() => expect(first.container.textContent).toContain("that identity belongs to another account already."));
    first.unmount();
    const second = render(page("/settings/profile?sso=signin"));
    await waitFor(() => expect(second.container.textContent).toContain("the session that started the linking is gone — sign in and try again."));
    second.unmount();
    const third = render(page("/settings/profile?sso=failed"));
    await waitFor(() => expect(third.container.textContent).toContain("the linking did not go through — try again."));
  });
});
