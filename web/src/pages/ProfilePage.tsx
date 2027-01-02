// ProfilePage.tsx — the settings area's Profile section (/settings/profile):
// the appearance section (the theme lives here now — the three states are
// explicit choices, no cycling), the language section (the bilingual
// console's other three-state control: auto / 中文 / English), the linked
// external identities, and the password change (server-managed accounts;
// config-file accounts get the explaining refusal). The account's
// credentials live in their own sections — SSH Keys and Access Tokens —
// behind the settings sidebar. Everything here is per-user, never
// repo-scoped.
import { queryKeys } from "../api/queryKeys";
import { useEffect, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useSearchParams } from "react-router-dom";
import { changePassword, getUserAvatar, putMyAvatar } from "../api/users";
import { api, BASE_URL } from "../api/client";
import { useLocale, useT, type Locale, type LocaleChoice } from "../i18n";
import { effectiveDark, setTheme, storedTheme, type ThemeChoice } from "../theme";
import { useSession } from "../session";
import { useMode } from "../mode";
import { Avatar } from "../components/Avatar";
import { ErrorBox } from "../components/ui";
import { PRESET_AVATARS } from "../components/presetAvatars";
import { useMutationError } from "../useMutationError";

const CHOICES: { value: ThemeChoice; label: string; hint: string }[] = [
  { value: "auto", label: "auto", hint: "day or night, whatever the OS says" },
  { value: "light", label: "day", hint: "the monochrome: black primary on white" },
  { value: "dark", label: "night", hint: "warm-dark surfaces, the yellow primary" },
];

function AppearanceSection(): ReactNode {
  const t = useT();
  // The choice is local state mirrored to localStorage + html[data-theme];
  // a system-scheme flip while "auto" is chosen re-renders the hint only.
  const [choice, setChoice] = useState<ThemeChoice>(storedTheme);
  const [sysDark, setSysDark] = useState(effectiveDark);
  useEffect(() => {
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = (): void => setSysDark(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);
  return (
    <section>
      <h2>{t("Appearance")}</h2>
      <div className="theme-picker">
        {CHOICES.map((c) => (
          <button
            key={c.value}
            className={"btn" + (choice === c.value ? "" : " ghost")}
            onClick={() => {
              setTheme(c.value);
              setChoice(c.value);
            }}
          >
            {t(c.label)}
          </button>
        ))}
      </div>
      <p className="muted">
        {choice === "auto"
          ? t("following the system — currently {0}", sysDark ? t("night") : t("day"))
          : t(CHOICES[choice === "light" ? 1 : 2].hint)}
      </p>
    </section>
  );
}

/** The language's own choices: "auto" translates with the UI; 中文 /
 * English always wear their native names regardless of the current
 * locale — the standard convention for language pickers. */
const LANG_CHOICES: { value: LocaleChoice; label: string }[] = [
  { value: "auto", label: "auto" },
  { value: "zh", label: "中文" },
  { value: "en", label: "English" },
];

function LanguageSection(): ReactNode {
  const t = useT();
  const { choice, locale, setChoice } = useLocale();
  const native = (l: Locale): string => (l === "zh" ? "中文" : "English");
  return (
    <section>
      <h2>{t("Language")}</h2>
      <div className="theme-picker">
        {LANG_CHOICES.map((c) => (
          <button
            key={c.value}
            className={"btn" + (choice === c.value ? "" : " ghost")}
            onClick={() => setChoice(c.value)}
          >
            {c.value === "auto" ? t(c.label) : c.label}
          </button>
        ))}
      </div>
      <p className="muted">
        {choice === "auto"
          ? t("following the browser — currently {0}", native(locale))
          : native(locale)}
      </p>
    </section>
  );
}

/** AvatarSection: the account's custom face (the v2 design's avatar spec —
 * docs/design/merge-requests.md §review). The default is the name's first
 * character, rendered client-side; a replacement arrives two ways — an
 * upload (the picker resizes to a 64px round-trip JPEG before it leaves
 * the browser; the wire cap is 4000 chars) or one of the 24 presets from
 * the visual design, which stores the SVG as the same data: URL an upload
 * stores, so the two are mutually exclusive by construction: one column,
 * one face. Clearing returns the initial. Exported for its test. */
export function AvatarSection(): ReactNode {
  const t = useT();
  const { info: session } = useSession();
  const qc = useQueryClient();
  const me = session?.user || "";
  // the gallery's selected state reads the same cached row the mutation
  // writes below — one query key, no second source of truth
  const av = useQuery({
    queryKey: queryKeys.avatar(me),
    queryFn: () => getUserAvatar(me),
    enabled: me !== "",
    staleTime: 5 * 60 * 1000,
    retry: false,
  });
  const [error, onError, clearError, setError] = useMutationError();
  const put = useMutation({
    mutationFn: (avatarUrl: string) => putMyAvatar(avatarUrl),
    onSuccess: (_r, avatarUrl) => {
      clearError();
      qc.setQueryData(queryKeys.avatar(session?.user || ""), { user: session?.user || "", avatarUrl });
      qc.invalidateQueries({ queryKey: queryKeys.avatar(session?.user || "") });
    },
    onError,
  });
  // resizeToAvatar rounds an image file down to a 64×64 JPEG data URL —
  // small enough that the base64 string fits the cap with room to spare.
  const resizeToAvatar = (file: File, done: (dataUrl: string) => void, fail: (why: string) => void): void => {
    const img = new Image();
    const url = URL.createObjectURL(file);
    img.onload = (): void => {
      try {
        const canvas = document.createElement("canvas");
        canvas.width = 64;
        canvas.height = 64;
        const ctx = canvas.getContext("2d");
        if (!ctx) throw new Error("no 2d context");
        ctx.drawImage(img, 0, 0, 64, 64);
        done(canvas.toDataURL("image/jpeg", 0.85));
      } catch (e) {
        fail(e instanceof Error ? e.message : String(e));
      } finally {
        URL.revokeObjectURL(url);
      }
    };
    img.onerror = (): void => {
      URL.revokeObjectURL(url);
      fail(t("not a readable image"));
    };
    img.src = url;
  };
  return (
    <section>
      <h2>{t("Avatar")}</h2>
      <p className="muted">
        {t("the default is your name's first character; an upload or a preset replaces it everywhere (a failed load falls back to the initial).")}
      </p>
      <div className="avatar-row">
        <Avatar name={session?.user || "?"} size={34} />
        <label className="btn ghost">
          {t("upload (resized to 64px)")}
          <input
            type="file"
            accept="image/*"
            style={{ display: "none" }}
            onChange={(e) => {
              const f = e.target.files?.[0];
              e.target.value = "";
              if (!f) return;
              resizeToAvatar(
                f,
                (dataUrl) => {
                  if (dataUrl.length > 4000) {
                    setError(t("still too large after resizing — try a simpler image"));
                    return;
                  }
                  put.mutate(dataUrl);
                },
                (why) => setError(why),
              );
            }}
          />
        </label>
        <button className="btn ghost" onClick={() => put.mutate("")} disabled={put.isPending}>
          {t("clear (back to the initial)")}
        </button>
      </div>
      <div className="pav-cap">{t("or pick one of the 24 presets — same effect as an upload, one face at a time")}</div>
      <div className="pav-grid">
        {PRESET_AVATARS.map((p) => {
          const sel = (av.data?.avatarUrl || "") === p.url;
          return (
            <button
              key={p.id}
              type="button"
              className={"pav-item" + (sel ? " sel" : "")}
              title={t(p.title)}
              aria-pressed={sel}
              disabled={put.isPending}
              onClick={() => put.mutate(p.url)}
            >
              <img src={p.url} alt="" />
            </button>
          );
        })}
      </div>
      {error && <ErrorBox error={error} raw />}
    </section>
  );
}

/** LinkedAccountsSection: the identity providers the gateway fronts (the
 * feishu and wecom entries of /api/mode). A bound one shows the provider's name for
 * the person and an unbind button — the gateway's DELETE, with the
 * session's own credential; an unbound one links to /api/auth/<id>/link,
 * the authorization round trip whose callback joins the person to this
 * account (docs/web/web-layer.md §2a). That callback lands back here with
 * ?sso=linked|taken|failed|signin: said once, then wiped off the URL.
 * Exported for its test. */
export function LinkedAccountsSection(): ReactNode {
  const t = useT();
  const { info: session } = useSession();
  const mode = useMode();
  const qc = useQueryClient();
  const [params, setParams] = useSearchParams();
  const providers = mode.providers.filter((p) => p.kind === "feishu" || p.kind === "wecom");
  const [error, onError, clearError, setError] = useMutationError();
  const [notice, setNotice] = useState<string | null>(null);
  const outcome = params.get("sso");
  useEffect(() => {
    if (!outcome) return;
    clearError();
    setNotice(null);
    if (outcome === "linked") setNotice(t("the identity is linked to this account."));
    else if (outcome === "taken") setError(t("that identity belongs to another account already."));
    else if (outcome === "signin") setError(t("the session that started the linking is gone — sign in and try again."));
    else setError(t("the linking did not go through — try again."));
    // Wiped off the URL once said: a refresh does not say it again.
    params.delete("sso");
    setParams(params, { replace: true });
  }, [outcome, params, setParams, t, clearError, setError]);
  const unbind = useMutation({
    mutationFn: (provider: string) =>
      api(`/api/v1/auth/sso/identities/${encodeURIComponent(provider)}`, { method: "DELETE" }),
    onSuccess: () => {
      clearError();
      qc.invalidateQueries({ queryKey: queryKeys.session });
    },
    onError,
  });
  if (providers.length === 0) return null;
  return (
    <section>
      <h2>{t("Linked accounts")}</h2>
      <p className="muted">
        {t("sign in with an external identity instead of a password; one account holds one identity per provider.")}
      </p>
      {notice && <div className="ok-box">{notice}</div>}
      {error && <ErrorBox error={error} raw />}
      <ul className="linked-list">
        {providers.map((p) => {
          const bound = session?.identities?.find((i) => i.provider === p.id);
          return (
            <li key={p.id}>
              <span className="linked-provider">{p.label}</span>
              {bound ? (
                <>
                  <span className="muted">{t("linked as {0}", bound.name || "?")}</span>
                  <button className="btn ghost" disabled={unbind.isPending} onClick={() => unbind.mutate(p.id)}>
                    {t("unlink")}
                  </button>
                </>
              ) : (
                <a className="btn" href={`${BASE_URL}api/auth/${encodeURIComponent(p.id)}/link`}>
                  {t("link {0}", p.label)}
                </a>
              )}
            </li>
          );
        })}
      </ul>
    </section>
  );
}

/** PasswordSection: the server-managed account's self-service. The current
 * credential is re-verified server-side; config-file accounts answer with
 * the explaining refusal (their passwords are not managed here). On
 * success the session's stored credential is stale — the banner says so
 * and the next API call routes to the login page (the password change is
 * the one action that logs you out). */
function PasswordSection(): ReactNode {
  const t = useT();
  const { info: session } = useSession();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [error, onError, clearError] = useMutationError();
  const [done, setDone] = useState(false);
  const change = useMutation({
    mutationFn: () => changePassword(current, next),
    onSuccess: () => {
      setDone(true);
      clearError();
      setCurrent("");
      setNext("");
    },
    onError: (e) => {
      setDone(false);
      onError(e);
    },
  });
  return (
    <section>
      <h2>{t("Password")}</h2>
      {session?.mustChange && (
        <ErrorBox error={t("your password was reset by an administrator — choose a new one to continue.")} raw />
      )}
      <p className="muted">{t("changing the password ends this session — log in again with the new one.")}</p>
      {error && <ErrorBox error={error} raw />}
      {done && <div className="ok-box">{t("password changed — log in again.")}</div>}
      <form
        className="mint-form"
        onSubmit={(e) => {
          e.preventDefault();
          change.mutate();
        }}
      >
        <input type="password" placeholder={t("current password")} value={current} onChange={(e) => setCurrent(e.target.value)} />
        <input type="password" placeholder={t("new password (8+ characters)")} value={next} onChange={(e) => setNext(e.target.value)} />
        <button className="btn" type="submit" disabled={change.isPending || current === "" || next === ""}>
          {t("change password")}
        </button>
      </form>
    </section>
  );
}

export function ProfilePage(): ReactNode {
  const t = useT();
  return (
    <>
      <div className="sec-label">
        <span className="no">{t("settings")}</span>
        <span className="name">{t("Profile")}</span>
      </div>
      <AvatarSection />
      <AppearanceSection />
      <LanguageSection />
      <LinkedAccountsSection />
      <PasswordSection />
    </>
  );
}
