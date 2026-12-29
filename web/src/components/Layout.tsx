// Layout.tsx — the application chrome: a light top bar (brand, the "+"
// create menu, the avatar whose click/right-click opens the account
// menu) over the collapsible sidebar. The sidebar is contextual, one
// group at a time: on the workspace pages it carries the three global
// destinations (repositories, groups, merge requests — one-key
// shortcuts, narrowed by the deployment's capabilities); inside
// /r/<repo> it carries only that repository's navigation (Members among
// the first-class items), and the way back out is the breadcrumb atop
// the content (group / repo, the merge-request pages appending their
// section and iid); under /r/<repo>/settings and /settings it carries
// the settings areas' own sections (the brand link leads back out). Under
// /r/<repo>/-/subtrees/<dir> it carries that directory's own destinations
// (docs/design/subtree-parity.md §6) and the breadcrumb names the directory;
// the repository's own pages stay a click away, up that trail.
// The fold control lives at the sidebar's bottom edge, next to
// the tagline; "[" folds it to an icon rail from anywhere.
import { Link, Outlet, useLocation, useNavigate } from "react-router-dom";
import { useEffect, useState, type ReactNode } from "react";
import { BASE_URL } from "../api/client";
import { useT } from "../i18n";
import { useSession } from "../session";
import { can, useMode } from "../mode";
import { parseSubtreeSplat, subtreeBase } from "../subtree";
import { BranchesIcon, CodeIcon, GroupsIcon, HistoryIcon, KeyIcon, MembersIcon, MergeIcon, OverviewIcon, RepositoriesIcon, SettingsIcon, SubtreesIcon, TokensIcon, UserIcon } from "./icons";
import { NewMenu } from "./NewMenu";
import { UserMenu } from "./UserMenu";
import { CommandPalette } from "./CommandPalette";

const SIDEBAR_KEY = "banyan.sidebar";

function storedCollapsed(): boolean {
  try {
    return localStorage.getItem(SIDEBAR_KEY) === "1";
  } catch {
    return false;
  }
}

/** decodeSegments — a pathname as the router would have decoded its
 * params; a segment that does not decode stays as it is. */
function decodeSegments(path: string): string {
  return path
    .split("/")
    .map((s) => {
      try {
        return decodeURIComponent(s);
      } catch {
        return s;
      }
    })
    .join("/");
}

export function Layout(): ReactNode {
  const { info } = useSession();
  const mode = useMode();
  const t = useT();
  const [collapsed, setCollapsed] = useState(storedCollapsed);
  // A GitLab-provider session wears GitLab's palette (styles.less body.gitlab)
  useEffect(() => {
    document.body.classList.toggle("gitlab", info?.provider?.kind === "gitlab");
  }, [info?.provider?.kind]);
  const nav = useNavigate();
  const loc = useLocation();
  const [paletteOpen, setPaletteOpen] = useState(false);

  useEffect(() => {
    try {
      if (collapsed) localStorage.setItem(SIDEBAR_KEY, "1");
      else localStorage.removeItem(SIDEBAR_KEY);
    } catch {
      /* storage unavailable — the fold still works for this view */
    }
  }, [collapsed]);

  // The repo the page sits in, from the path: two-level /r/<group>/<project>
  // (the project is the physical id) or legacy one-level /r/<name>. The
  // known page segments distinguish the shapes — segment two is a page
  // name exactly when the path is one-level.
  const segs = loc.pathname.match(/^\/r\/([^/]+)(?:\/([^/]+))?/);
  const PAGE_SEGS = new Set(["tree", "history", "branches", "subtrees", "members", "settings", "-"]);
  const twoLevel = !!segs?.[2] && !PAGE_SEGS.has(segs[2]);
  const group = twoLevel ? segs[1] : "";
  const repo = twoLevel ? segs[2] : segs?.[1] || "";
  const base = `/r/${group ? group + "/" : ""}${repo}`;
  const at = (path: string): boolean => loc.pathname === path;
  const under = (prefix: string): boolean => loc.pathname === prefix || loc.pathname.startsWith(prefix + "/");

  const workspaceNav = [
    { to: "/", label: t("Repositories"), icon: RepositoriesIcon, hint: "R", active: at("/"), enabled: true },
    { to: "/groups", label: t("Groups"), icon: GroupsIcon, hint: "G", active: under("/groups"), enabled: can(mode, "groups") },
    { to: "/merge_requests", label: t("Merge Requests"), icon: MergeIcon, hint: "M", active: under("/merge_requests"), enabled: can(mode, "mergeRequests") },
  ].filter((n) => n.enabled);

  // The repository settings area's own pages (General, Branch Protection) —
  // same contextual swap as the account settings: /r/<repo>/settings*
  // carries this group instead of the repository navigation; the breadcrumb
  // atop the content is the way back out.
  const inRepoSettings = repo !== "" && loc.pathname.startsWith(base + "/settings");
  const repoSettingsNav = [
    { to: `${base}/settings`, label: t("General"), icon: SettingsIcon, enabled: true, active: at(`${base}/settings`) },
    { to: `${base}/settings/branch-protection`, label: t("Branch Protection"), icon: BranchesIcon, enabled: true, active: under(`${base}/settings/branch-protection`) },
  ];

  const repoNav = [
    { to: base, label: t("Overview"), icon: OverviewIcon, enabled: true, active: at(base) },
    { to: `${base}/tree`, label: t("Code"), icon: CodeIcon, enabled: can(mode, "code"), active: under(`${base}/tree`) || under(`${base}/blame`) },
    { to: `${base}/history`, label: t("Commits"), icon: HistoryIcon, enabled: can(mode, "history"), active: under(`${base}/history`) || under(`${base}/commit`) },
    { to: `${base}/branches`, label: t("Branches"), icon: BranchesIcon, enabled: can(mode, "branches"), active: under(`${base}/branches`) },
    { to: `${base}/-/merge_requests`, label: t("Merge Requests"), icon: MergeIcon, enabled: can(mode, "mergeRequests"), active: under(`${base}/-/merge_requests`) },
    { to: `${base}/members`, label: t("Members"), icon: MembersIcon, enabled: can(mode, "groups"), active: under(`${base}/members`) },
    { to: `${base}/subtrees`, label: t("Subtrees"), icon: SubtreesIcon, enabled: can(mode, "subtrees"), active: under(`${base}/subtrees`) },
    { to: `${base}/settings`, label: t("Settings"), icon: SettingsIcon, enabled: can(mode, "settings"), active: under(`${base}/settings`) },
  ].filter((n) => n.enabled);

  // A directory's pages (/r/<repo>/-/subtrees/<dir>/…) carry that
  // directory's own destinations; the location is read off the path the
  // same way the router reads it for the pages (subtree.ts).
  const subtreeAt = base + "/-/subtrees";
  const subtree = repo !== "" && loc.pathname.startsWith(subtreeAt + "/") ? parseSubtreeSplat(decodeSegments(loc.pathname.slice(subtreeAt.length))) : null;
  const scope = subtree ? subtreeBase(base, subtree.sub) : "";
  const subtreeNav = [
    { to: `${scope}/tree`, label: t("Code"), icon: CodeIcon, enabled: can(mode, "code"), active: under(`${scope}/tree`) || under(`${scope}/blame`) },
    { to: `${scope}/history`, label: t("Commits"), icon: HistoryIcon, enabled: can(mode, "history"), active: under(`${scope}/history`) },
    { to: `${scope}/branches`, label: t("Branches"), icon: BranchesIcon, enabled: can(mode, "branches"), active: under(`${scope}/branches`) },
    { to: `${scope}/merge_requests`, label: t("Merge Requests"), icon: MergeIcon, enabled: can(mode, "mergeRequests"), active: under(`${scope}/merge_requests`) },
  ].filter((n) => n.enabled);

  // The settings area's own sections — the account menu's "Settings" lands
  // here. One group at a time still: /settings carries this list instead of
  // the workspace trio; the top bar's brand is the way back out (and R/G/M
  // keep working — the keyboard handler below consults workspaceNav
  // regardless of which group is on display).
  const settingsNav = [
    { to: "/settings/profile", label: t("Profile"), icon: UserIcon, enabled: true, active: under("/settings/profile") },
    { to: "/settings/ssh-keys", label: t("SSH Keys"), icon: KeyIcon, enabled: can(mode, "sshKeys"), active: under("/settings/ssh-keys") },
    { to: "/settings/tokens", label: t("Access Tokens"), icon: TokensIcon, enabled: can(mode, "tokens"), active: under("/settings/tokens") },
  ].filter((n) => n.enabled);
  const inSettings = under("/settings");

  // One-key navigation + the fold: plain keys only, never while typing in
  // a form field or the editor, never with a modifier held (browser
  // shortcuts stay the browser's). The R/G/M keys stay global even on
  // repository pages, where the workspace menu is not shown — a hidden
  // capability shouldn't stop working because the page changed.
  useEffect(() => {
    const onKey = (e: KeyboardEvent): void => {
      // ⌘K / Ctrl+K toggles the palette — ahead of the plain-key guard,
      // which bails on any modifier (browser shortcuts stay the browser's)
      if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.repeat && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPaletteOpen((v) => !v);
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey || e.repeat) return;
      const t = e.target as HTMLElement | null;
      if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT" || t.isContentEditable)) return;
      if (e.key === "[") {
        setCollapsed((v) => !v);
        return;
      }
      const hit = workspaceNav.find((n) => n.hint.toLowerCase() === e.key.toLowerCase());
      if (hit) nav(hit.to);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [nav, workspaceNav]);

  const item = (to: string, label: string, icon: () => ReactNode, active: boolean, hint?: string): ReactNode => (
    <Link to={to} className={"side-item" + (active ? " active" : "")} title={collapsed ? label : undefined}>
      {icon()}
      {!collapsed && label}
      {!collapsed && hint && <span className="kbd">{hint}</span>}
    </Link>
  );

  const collapseBtn = (
    <button
      className="side-collapse"
      onClick={() => setCollapsed((v) => !v)}
      title={collapsed ? t("expand the sidebar ( [ )") : t("fold to icons ( [ )")}
      aria-label={collapsed ? t("expand sidebar") : t("collapse sidebar")}
    >
      <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" aria-hidden="true">
        {collapsed ? <path d="M6 3.5 10.5 8 6 12.5" /> : <path d="M10 3.5 5.5 8 10 12.5" />}
      </svg>
    </button>
  );

  return (
    <div className="shell">
      <header className="topbar">
        <Link to="/" className="brand">
          <img src={`${BASE_URL}avatar.png`} alt="" width="24" height="24" />
          <span className="brand-name">
            banyan<i className="brand-dot">°</i>
          </span>
        </Link>
        <span className="spacer" />
        <NewMenu />
        <UserMenu />
      </header>
      <div className="shell-body">
        <aside className={"sidebar" + (collapsed ? " collapsed" : "")}>
          <nav className="side-nav">
            <button
              className={"cmdk" + (collapsed ? " cmdk-compact" : "")}
              onClick={() => setPaletteOpen(true)}
              title={t("Search or jump to… (⌘K)")}
              aria-label={t("Search or jump to…")}
            >
              <svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" aria-hidden="true">
                <circle cx="7" cy="7" r="4.5" />
                <path d="m10.5 10.5 3.5 3.5" />
              </svg>
              {!collapsed && <span>{t("Search or jump to…")}</span>}
              {!collapsed && <kbd>⌘K</kbd>}
            </button>
            {inSettings ? (
              <div className="side-group">
                {!collapsed && <div className="side-title">{t("Settings")}</div>}
                {settingsNav.map((n) => item(n.to, n.label, n.icon, n.active))}
              </div>
            ) : inRepoSettings ? (
              <div className="side-group">
                {!collapsed && (
                  <div className="side-title">
                    {group ? `${group} / ${repo}` : repo} · {t("Settings")}
                  </div>
                )}
                {repoSettingsNav.map((n) => item(n.to, n.label, n.icon, n.active))}
              </div>
            ) : subtree ? (
              <div className="side-group">
                {!collapsed && (
                  <div className="side-title">
                    {group ? `${group} / ${repo}` : repo} · {subtree.sub}
                  </div>
                )}
                {subtreeNav.map((n) => item(n.to, n.label, n.icon, n.active))}
              </div>
            ) : repo === "" ? (
              <div className="side-group">{workspaceNav.map((n) => item(n.to, n.label, n.icon, n.active, n.hint))}</div>
            ) : (
              <div className="side-group">
                {!collapsed && <div className="side-title">{group ? `${group} / ${repo}` : repo}</div>}
                {repoNav.map((n) => item(n.to, n.label, n.icon, n.active))}
              </div>
            )}
          </nav>
          <div className="side-bottom">
            {!collapsed && <div className="side-foot">{t("banyan · the tree becomes a forest")}</div>}
            {collapseBtn}
          </div>
        </aside>
        <main>
          <div className="content-inner">
            {repo !== "" && (
              <div className="crumb-top">
                {group && (
                  <>
                    <Link to={`/groups/${encodeURIComponent(group)}`}>{group}</Link>
                    {" / "}
                  </>
                )}
                {/* The merge-request pages carry their section in the trail:
                    group / repo / Merge Requests / !iid — the deepest stop is
                    the "here" one; every other repo page ends at the repo. A
                    directory's pages insert the directory after the repo
                    (its own tree is where that link lands). */}
                {(() => {
                  const mr = subtree
                    ? subtree.page === "merge_requests"
                      ? { to: `${scope}/merge_requests`, iid: subtree.rest }
                      : null
                    : (() => {
                        const m = loc.pathname.match(/\/-\/merge_requests(?:\/(\d+))?$/);
                        return m ? { to: `${base}/-/merge_requests`, iid: m[1] || "" } : null;
                      })();
                  return (
                    <>
                      <Link to={base} className={subtree || mr ? undefined : "crumb-here"}>
                        {repo}
                      </Link>
                      {subtree && (
                        <>
                          {" / "}
                          <Link to={`${scope}/tree`} className={mr ? undefined : "crumb-here"}>
                            {subtree.sub}
                          </Link>
                        </>
                      )}
                      {mr && (
                        <>
                          {" / "}
                          <Link to={mr.to} className={mr.iid ? undefined : "crumb-here"}>
                            {t("Merge Requests")}
                          </Link>
                          {mr.iid && (
                            <>
                              {" / "}
                              <span className="crumb-here">!{mr.iid}</span>
                            </>
                          )}
                        </>
                      )}
                    </>
                  );
                })()}
              </div>
            )}
            <Outlet />
          </div>
        </main>
      </div>
      {paletteOpen && <CommandPalette onClose={() => setPaletteOpen(false)} />}
    </div>
  );
}
