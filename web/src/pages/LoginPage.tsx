// LoginPage.tsx — local form (banyan's own auth) plus one button per
// configured OAuth provider (GitHub / GitLab instances); errors arrive via
// ?error= from the OAuth callback. In the gitlab profile GitLab owns the
// identity, so only provider buttons show.
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useSearchParams } from "react-router-dom";
import { useEffect, useState, type ReactNode } from "react";
import { BASE_URL } from "../api/client";
import { useT } from "../i18n";
import { useMode } from "../mode";
import { ErrorBox } from "../components/ui";
import { useMutationError } from "../useMutationError";

export function LoginPage(): ReactNode {
  const t = useT();
  const nav = useNavigate();
  const qc = useQueryClient();
  const [params] = useSearchParams();
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [error, onError, clearError] = useMutationError(params.get("error"));
  const mode = useMode();
  const localForm = mode.profile !== "gitlab";
  useEffect(() => {
    // Palette preview: a GitLab provider wears GitLab's purple before login.
    if (mode.providers.some((p) => p.kind === "gitlab") && mode.profile === "gitlab") {
      document.body.classList.add("gitlab");
    }
  }, [mode]);
  const login = useMutation({
    mutationFn: async () => {
      const resp = await fetch(`${BASE_URL}api/login`, {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user, password }),
      });
      if (!resp.ok) {
        const body = (await resp.json().catch(() => ({}))) as { error?: string };
        throw new Error(body.error || t("wrong user or password"));
      }
    },
    onSuccess: () => {
      // the session query is cached as null until its staleTime lapses;
      // refetch it so the top bar shows the user right away
      qc.invalidateQueries({ queryKey: queryKeys.session });
      nav(params.get("back") || "/", { replace: true });
    },
    onError,
  });

  return (
    <div className="login-page">
      <div className="login-split">
        <div className="login-hero">
          {/* the site's constant-dark sky: stars and nebula live in CSS, and
              a shooting star crosses it now and then */}
          <i className="shoot" aria-hidden="true" />
          <p className="login-wordmark">banyan<i>°</i></p>
          <p className="login-tag">{t("one tree, a forest of timelines — every directory owns its commit history.")}</p>
          <div className="login-keys">
            <b>R</b> {t("repositories")} · <b>G</b> {t("groups")} · <b>M</b> {t("merge requests")}
            <br />
            <b>⌘K</b> {t("jump to anything")} · <b>[</b> {t("fold the sidebar")}
          </div>
        </div>
        <div className="login-form">
          <h1>{t("log in to banyan")}</h1>
          <p className="muted">{t("every page shows the repositories and branches this account can see — the same view git gets.")}</p>
          {error && <ErrorBox error={error} raw />}
          {localForm && (
            <form
              onSubmit={(e) => {
                e.preventDefault();
                clearError();
                login.mutate();
              }}
            >
              <input placeholder={t("user")} value={user} onChange={(e) => setUser(e.target.value)} autoFocus />
              <input placeholder={t("password")} type="password" value={password} onChange={(e) => setPassword(e.target.value)} />
              <button className="btn" type="submit" disabled={login.isPending}>
                {login.isPending ? t("checking…") : t("log in")}
              </button>
            </form>
          )}
          {mode.providers.map((p) => (
            <a key={p.id} className="btn ghost sso" href={`${BASE_URL}api/auth/${p.id}`}>
              {t("continue with {0}", p.label)}
            </a>
          ))}
        </div>
      </div>
    </div>
  );
}
