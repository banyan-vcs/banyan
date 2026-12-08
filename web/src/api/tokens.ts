import { api } from "./client";
import type { TokenInfo } from "./types";

export interface MintResponse {
  token: string;
  hash: string;
  scope: string;
  expires: number;
}

export const listMyTokens = (): Promise<{ tokens: TokenInfo[] | null }> =>
  api<{ tokens: TokenInfo[] | null }>("/api/v1/auth/tokens");

export const listAllTokens = (): Promise<{ tokens: TokenInfo[] | null }> =>
  api<{ tokens: TokenInfo[] | null }>("/api/v1/auth/tokens?all=1");

export const mintToken = (body: { name: string; scope: string; expires_days: number }): Promise<MintResponse> =>
  api<MintResponse>("/api/v1/auth/tokens", { method: "POST", body: JSON.stringify(body) });

export const revokeToken = (hash: string): Promise<unknown> =>
  api(`/api/v1/auth/tokens/${hash}`, { method: "DELETE" });
