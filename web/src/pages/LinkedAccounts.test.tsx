// LinkedAccounts.test.tsx — the profile page's linked-identities section
// (docs/web/web-layer.md §2a): each feishu provider of /api/mode is a row —
// bound, with the provider's name for the person and an unbind that DELETEs
// at the gateway and refetches the session; or unbound, a plain link into
// the authorization round trip. The outcome the callback leaves on the URL
// is said once and wiped.
import { cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LinkedAccountsSection } from "./ProfilePage";
import { page, stubGateway, type Call } from "../test/page";

// what the stubbed gateway answers: the session's bindings, the mode's
// provider list, and the calls that went out
let identities: { provider: string; name: string; linkedAt: number }[] = [];
let providers: { id: string; kind: string; label: string }[] = [];
let calls: Call[] = [];

beforeEach(() => {
  identities = [];
  providers = [{ id: "feishu", kind: "feishu", label: "飞书登录" }];
  calls = stubGateway((path, method) => {
    if (path.endsWith("/api/session")) return { user: "alice", sso: false, identities };
    if (path.endsWith("/api/mode")) return { profile: "standalone", sso: true, providers, capabilities: {} };
    if (method === "DELETE" && path === "/api/v1/auth/sso/identities/feishu") {
      identities = [];
      return { unlinked: true };
    }
    return undefined;
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const at = (url: string) => page(url, "/settings/profile", <LinkedAccountsSection />);

describe("the linked-identities section", () => {
  it("renders nothing without an identity provider behind the gateway", async () => {
    providers = [{ id: "gitlab", kind: "gitlab", label: "GitLab" }];
    const { container } = render(at("/settings/profile"));
    await waitFor(() => expect(calls.some((c) => c.path.endsWith("/api/mode"))).toBe(true));
    await waitFor(() => expect(container.querySelector("section")).toBeNull());
  });

  it("a WeCom provider is a row too, beside the others; a gitlab one is not", async () => {
    providers = [
      { id: "gitlab", kind: "gitlab", label: "GitLab" },
      { id: "wecom", kind: "wecom", label: "企业微信登录" },
    ];
    const { container } = render(at("/settings/profile"));
    const a = (await waitFor(() => {
      const el = container.querySelector("a[href='/api/auth/wecom/link']") as HTMLAnchorElement;
      expect(el).toBeTruthy();
      return el;
    })) as HTMLAnchorElement;
    expect(a.textContent).toBe("link 企业微信登录");
    expect(container.querySelectorAll("li")).toHaveLength(1);
  });

  it("an unbound provider is a plain link into the authorization round trip", async () => {
    const { container } = render(at("/settings/profile"));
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
    const { container } = render(at("/settings/profile"));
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
    const { container, getByTestId } = render(at("/settings/profile?sso=linked"));
    await waitFor(() => expect(container.querySelector(".ok-box")?.textContent).toBe("the identity is linked to this account."));
    await waitFor(() => expect(getByTestId("probe").textContent).toBe(""));
  });

  it("words a taken identity and a lost session as errors", async () => {
    const first = render(at("/settings/profile?sso=taken"));
    await waitFor(() => expect(first.container.textContent).toContain("that identity belongs to another account already."));
    first.unmount();
    const second = render(at("/settings/profile?sso=signin"));
    await waitFor(() => expect(second.container.textContent).toContain("the session that started the linking is gone — sign in and try again."));
    second.unmount();
    const third = render(at("/settings/profile?sso=failed"));
    await waitFor(() => expect(third.container.textContent).toContain("the linking did not go through — try again."));
  });
});
