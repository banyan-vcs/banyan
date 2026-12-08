import { api, qs } from "./client";
import type { SubtreeListing, SubtreeRule } from "./types";

export const listSubtrees = (repo: string): Promise<SubtreeListing> =>
  api<SubtreeListing>(`/api/v1/subtrees${qs({ repo })}`);

export const listSubtreeRules = (repo: string): Promise<{ rules: SubtreeRule[] }> =>
  api<{ rules: SubtreeRule[] }>(`/api/v1/repos/${encodeURIComponent(repo)}/subtree-access`);

export const putSubtreeRule = (repo: string, r: { path: string; users: string[] }): Promise<unknown> =>
  api(`/api/v1/repos/${encodeURIComponent(repo)}/subtree-access`, { method: "PUT", body: JSON.stringify(r) });

export const deleteSubtreeRule = (repo: string, path: string): Promise<unknown> =>
  api(`/api/v1/repos/${encodeURIComponent(repo)}/subtree-access?path=${encodeURIComponent(path)}`, { method: "DELETE" });
