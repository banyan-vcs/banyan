// TokensSection.tsx — the personal access tokens block, the settings
// area's Access Tokens section: mint (plaintext shown exactly once), list
// your own, and — when the account is an admin — list and revoke anyone's.
// Scopes are ceilings, never bypasses (docs/gateway/authorization.md §8).
// The page heading lives in TokensPage; this section carries the tables.
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { useState } from "react";
import { listAllTokens, listMyTokens, mintToken, revokeToken, type MintResponse } from "../api/tokens";
import type { TokenInfo } from "../api/types";
import { useT } from "../i18n";
import { useSession } from "../session";
import { ErrorBox, Spinner, whenStr } from "./ui";
import { useMutationError } from "../useMutationError";

export function parseExpiresDays(raw: string): number | null {
  const s = raw.trim();
  if (s === "") return 0;
  if (!/^\d+$/.test(s)) return null;
  return Number.parseInt(s, 10);
}

export function TokensSection(): ReactNode {
  const t = useT();
  const { info } = useSession();
  const qc = useQueryClient();
  const [name, setName] = useState("");
  const [scope, setScope] = useState("write");
  const [days, setDays] = useState("30");
  const [error, onError, clearError, setError] = useMutationError();
  const [minted, setMinted] = useState<MintResponse | null>(null);

  const mine = useQuery({
    queryKey: queryKeys.tokensMine,
    queryFn: listMyTokens,
    retry: false,
  });
  const all = useQuery({
    queryKey: queryKeys.tokensAll,
    queryFn: listAllTokens,
    retry: false,
  });

  const mint = useMutation({
    mutationFn: (expiresDays: number) => mintToken({ name, scope, expires_days: expiresDays }),
    onSuccess: (res) => {
      setMinted(res);
      setName("");
      clearError();
      qc.invalidateQueries({ queryKey: queryKeys.tokens });
    },
    onError,
  });
  const revoke = useMutation({
    mutationFn: (hash: string) => revokeToken(hash),
    onSuccess: () => qc.invalidateQueries({ queryKey: queryKeys.tokens }),
    onError,
  });

  const table = (toks: TokenInfo[], heading: string, showUser: boolean): ReactNode => (
    <section>
      <h3>{heading}</h3>
      {toks.length === 0 && <p className="muted pad">{t("none yet.")}</p>}
      {toks.length > 0 && (
        <table>
          <thead>
            <tr>
              {showUser && <th>{t("user")}</th>}
              <th>{t("name")}</th>
              <th>{t("scope")}</th>
              <th>{t("created")}</th>
              <th>{t("expires")}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {toks.map((tok) => (
              <tr key={tok.hash} className={tok.revoked ? "muted" : ""}>
                {showUser && <td>{tok.user}</td>}
                <td>{tok.name || <span className="muted">{t("(unnamed)")}</span>}</td>
                <td>
                  <span className={"pill" + (tok.scope === "admin" ? " warn" : "")}>{tok.scope}</span>
                </td>
                <td>{whenStr(tok.created)}</td>
                <td>{tok.expires ? whenStr(tok.expires) : t("never")}</td>
                <td>
                  {tok.revoked ? (
                    <span className="muted">{t("revoked")}</span>
                  ) : (
                    <button
                      className="btn ghost danger"
                      onClick={() => {
                        if (window.confirm(t("revoke {0} ({1})?", tok.name || tok.hash.slice(0, 8), tok.user))) revoke.mutate(tok.hash);
                      }}
                    >
                      {t("revoke")}
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );

  return (
    <section>
      <p className="muted">{t("scopes are ceilings, never bypasses: a write-scoped token can read, an admin-scoped token can mint — none of them escapes the policies above.")}</p>
      {error && <ErrorBox error={error} raw />}
      <form
        className="mint-form"
        onSubmit={(e) => {
          e.preventDefault();
          clearError();
          const expiresDays = parseExpiresDays(days);
          if (expiresDays === null) {
            setError(t("days must be a non-negative whole number (0 or blank = never expires)"));
            return;
          }
          mint.mutate(expiresDays);
        }}
      >
        <input placeholder={t("token name")} value={name} onChange={(e) => setName(e.target.value)} />
        <select value={scope} onChange={(e) => setScope(e.target.value)}>
          <option value="read">read</option>
          <option value="write">write</option>
          <option value="admin">admin</option>
        </select>
        <input className="days" placeholder={t("days")} value={days} onChange={(e) => setDays(e.target.value)} />
        <button className="btn" type="submit" disabled={mint.isPending}>
          {t("mint")}
        </button>
      </form>
      {minted && (
        <div className="minted-box">
          <strong>{t("copy it now — the plaintext is shown exactly once:")}</strong>
          <pre>{minted.token}</pre>
          <button
            className="btn ghost"
            onClick={() => {
              void navigator.clipboard?.writeText(minted.token);
            }}
          >
            {t("copy")}
          </button>
        </div>
      )}
      {mine.isPending && <Spinner />}
      {mine.isError && <ErrorBox error={mine.error} />}
      {mine.isSuccess && table((mine.data.tokens || []).filter((tok) => !tok.revoked).concat((mine.data.tokens || []).filter((tok) => tok.revoked)), t("Your Tokens · {0}", info?.user ?? ""), false)}
      {all.isSuccess && table(all.data.tokens || [], t("All Tokens (Admin)"), true)}
    </section>
  );
}
