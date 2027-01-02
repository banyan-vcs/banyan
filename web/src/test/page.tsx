// page.tsx — what a page test needs around the page: the console's
// providers around a route, a probe of where the router ended up, and a
// stand-in for the gateway's API that records what went out.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useSearchParams } from "react-router-dom";
import { vi } from "vitest";
import type { ReactElement, ReactNode } from "react";
import { LocaleProvider } from "../i18n";
import { ModeProvider } from "../mode";
import { SessionProvider } from "../session";

// Probe shows the query string the router is on, so a test can see a
// parameter wiped.
export function Probe(): ReactNode {
  const [params] = useSearchParams();
  return <span data-testid="probe">{params.toString()}</span>;
}

// page mounts one page at the route under the console's providers: the
// query cache, the locale, the router starting at the url, the session
// and the mode. The probe rides behind the page.
export function page(url: string, route: string, element: ReactElement): ReactNode {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <MemoryRouter initialEntries={[url]}>
          <SessionProvider>
            <ModeProvider>
              <Routes>
                <Route path={route} element={<>{element}<Probe /></>} />
              </Routes>
            </ModeProvider>
          </SessionProvider>
        </MemoryRouter>
      </LocaleProvider>
    </QueryClientProvider>
  );
}

// A Call is one request the stand-in saw.
export interface Call {
  method: string;
  path: string;
}

// stubGateway stands in for the gateway's API: every call is recorded, and
// answered as JSON by the table — an empty object where it has none. The
// caller's afterEach unstubs the globals.
export function stubGateway(answer: (path: string, method: string) => unknown): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL, init?: RequestInit): Promise<Response> => {
      const path = String(input).replace(/^https?:\/\/[^/]+/, "");
      const method = init?.method ?? "GET";
      calls.push({ method, path });
      return new Response(JSON.stringify(answer(path, method) ?? {}), { headers: { "content-type": "application/json" } });
    }),
  );
  return calls;
}
