import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LocaleProvider } from "../i18n";
import { SessionProvider } from "../session";
import { parseExpiresDays, TokensSection } from "./TokensSection";

const posts: { path: string; body: unknown }[] = [];

function json(body: unknown): Response {
  return new Response(JSON.stringify(body), { headers: { "content-type": "application/json" } });
}

beforeEach(() => {
  posts.length = 0;
  localStorage.setItem("banyan.locale", "en");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL, init?: RequestInit): Promise<Response> => {
      const path = String(input).replace(/^https?:\/\/[^/]+/, "");
      const method = init?.method ?? "GET";
      if (path.endsWith("/api/session")) return json({ user: "alice" });
      if (path.startsWith("/api/v1/auth/tokens") && method === "GET") return json({ tokens: [] });
      if (path === "/api/v1/auth/tokens" && method === "POST") {
        const body = JSON.parse(String(init?.body));
        posts.push({ path, body });
        return json({ token: "tok_secret", hash: "abc12345", scope: body.scope, expires: 0 });
      }
      return json({});
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  localStorage.clear();
});

function renderSection() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <SessionProvider>
          <TokensSection />
        </SessionProvider>
      </LocaleProvider>
    </QueryClientProvider>,
  );
}

describe("parseExpiresDays", () => {
  it("accepts blank, zero, and positive integers, and rejects non-numeric input", () => {
    expect(parseExpiresDays("")).toBe(0);
    expect(parseExpiresDays("   ")).toBe(0);
    expect(parseExpiresDays("0")).toBe(0);
    expect(parseExpiresDays("30")).toBe(30);
    expect(parseExpiresDays("abc")).toBeNull();
    expect(parseExpiresDays("-5")).toBeNull();
    expect(parseExpiresDays("12d")).toBeNull();
    expect(parseExpiresDays("1.5")).toBeNull();
  });
});

describe("TokensSection", () => {
  it("rejects non-numeric expires_days without calling the mint API", async () => {
    const { container } = renderSection();
    const daysInput = container.querySelector("input.days") as HTMLInputElement;
    const form = container.querySelector("form.mint-form") as HTMLFormElement;
    expect(daysInput).toBeTruthy();

    fireEvent.change(daysInput, { target: { value: "abc" } });
    fireEvent.submit(form);

    await waitFor(() => {
      const box = container.querySelector(".error-box");
      expect(box?.textContent).toContain("days must be a non-negative whole number");
    });
    expect(posts).toHaveLength(0);
  });
});
