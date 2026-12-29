// time.ts — compact relative time for workbench surfaces ("3h" / "3 时").
// Input is server-epoch SECONDS (the same convention whenStr formats
// absolutely); absent or zero (the empty-repo marker) answers "—".

export function timeAgo(
  unix: number | undefined,
  t: (key: string, ...args: (string | number)[]) => string,
  now = Date.now() / 1000,
): string {
  const s = unix || 0;
  if (!s) return "—";
  const d = Math.max(0, now - s);
  if (d < 60) return t("just now");
  const n = (k: number): string => String(Math.floor(k));
  if (d < 3600) return t("{0}m", n(d / 60));
  if (d < 86400) return t("{0}h", n(d / 3600));
  if (d < 7 * 86400) return t("{0}d", n(d / 86400));
  if (d < 30 * 86400) return t("{0}w", n(d / (7 * 86400)));
  if (d < 365 * 86400) return t("{0}mo", n(d / (30 * 86400)));
  return t("{0}y", n(d / (365 * 86400)));
}
