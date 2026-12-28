// App.tsx — routes and providers. BASE_URL ("" or /-/banyan) is the router
// basename; every repo page lives under /r/:repo. Pages the deployment's
// capability list does not expose are gated to a note (the gitlab profile
// narrows the console to the subtree features). A directory's pages hang
// under /r/<repo>/-/subtrees/<dir> and are the repository's own, rendered
// inside the directory (docs/design/subtree-parity.md §6).
import { Navigate, Route, Routes, useNavigate, useParams, useLocation } from "react-router-dom";
import { useEffect, type ReactNode } from "react";
import { Layout } from "./components/Layout";
import { useT } from "./i18n";
import { can, useMode } from "./mode";
import { useSession } from "./session";
import { SubtreeProvider, useRepoBase } from "./repo";
import { parseSubtreeSplat, subtreeBase } from "./subtree";
import { BlamePage } from "./pages/BlamePage";
import { BranchProtectionPage } from "./pages/BranchProtectionPage";
import { BranchesPage } from "./pages/BranchesPage";
import { CommitPage } from "./pages/CommitPage";
import { GroupDetailPage } from "./pages/GroupDetailPage";
import { GroupsPage } from "./pages/GroupsPage";
import { HistoryPage } from "./pages/HistoryPage";
import { LoginPage } from "./pages/LoginPage";
import { MembersPage } from "./pages/MembersPage";
import { MergeRequestPage } from "./pages/MergeRequestPage";
import { MergeRequestsGlobalPage } from "./pages/MergeRequestsGlobalPage";
import { MergeRequestsPage } from "./pages/MergeRequestsPage";
import { NewPage } from "./pages/NewPage";
import { ProfilePage } from "./pages/ProfilePage";
import { ReposPage } from "./pages/ReposPage";
import { RepoHomePage } from "./pages/RepoHomePage";
import { SettingsPage } from "./pages/SettingsPage";
import { SSHKeysPage } from "./pages/SSHKeysPage";
import { SubtreesPage } from "./pages/SubtreesPage";
import { TokensPage } from "./pages/TokensPage";
import { TreePage } from "./pages/TreePage";

/** LegacyHistoryRef forwards pre-?ref= links (branch names in the path
 * segment) to the ?ref= form — shareable, slash-safe. */
function LegacyHistoryRef(): ReactNode {
  const { repo = "", ref = "" } = useParams();
  return <Navigate to={"/r/" + repo + "/history?ref=" + encodeURIComponent(ref)} replace />;
}

/** Gate renders children only when the deployment exposes the capability. */
function Gate({ capability, children }: { capability: string; children: ReactNode }): ReactNode {
  const mode = useMode();
  const t = useT();
  if (can(mode, capability)) return children;
  return (
    <>
      <h1>{t("Not in This Deployment")}</h1>
      <p className="muted">
        {t("this page is a standalone-console capability; this deployment (profile {0}) does not expose it.", mode.profile)}
      </p>
    </>
  );
}

/** mustChangeAllowed answers whether a pathname stays reachable behind
 * the admin-reset fence: only the profile (its password form) and the
 * login round-trip. Everything else — including token and SSH-key pages —
 * redirects there until a self-chosen password is set.
 */
export function mustChangeAllowed(pathname: string): boolean {
  return pathname === "/settings/profile" || pathname.startsWith("/login");
}

/** SubtreeRoutes — one directory's pages at /r/<repo>/-/subtrees/<path>:
 * the location splits into the directory, the page segment and what
 * follows it; the repository's own page renders inside the directory and
 * reads it through useSubtree. A URL that names the directory alone lands
 * on its tree; one that names no directory goes back to the repository's
 * subtree page. */
export function SubtreeRoutes(): ReactNode {
  const { "*": splat = "" } = useParams();
  const base = useRepoBase();
  const loc = parseSubtreeSplat(splat);
  if (loc.sub === "/") return <Navigate to={`${base}/subtrees`} replace />;
  if (loc.page === "") return <Navigate to={`${subtreeBase(base, loc.sub)}/tree`} replace />;
  return (
    <SubtreeProvider value={loc}>
      {loc.page === "tree" && (
        <Gate capability="code">
          <TreePage />
        </Gate>
      )}
      {loc.page === "history" && (
        <Gate capability="history">
          <HistoryPage />
        </Gate>
      )}
      {loc.page === "branches" && (
        <Gate capability="branches">
          <BranchesPage />
        </Gate>
      )}
      {loc.page === "blame" && (
        <Gate capability="code">
          <BlamePage />
        </Gate>
      )}
      {loc.page === "merge_requests" && (
        <Gate capability="mergeRequests">{loc.rest === "" ? <MergeRequestsPage /> : <MergeRequestPage />}</Gate>
      )}
    </SubtreeProvider>
  );
}

export function AppRoutes(): ReactNode {
  const nav = useNavigate();
  const loc = useLocation();
  const { info: session, loading } = useSession();
  // API 401s route to the login page in-router (keeps the return target,
  // never reloads, and cannot loop on the login page itself).
  useEffect(() => {
    const on401 = (e: Event): void => {
      const back = (e as CustomEvent<{ back: string }>).detail?.back || "/";
      if (!back.startsWith("/login")) nav(`/login?back=${encodeURIComponent(back)}`);
    };
    window.addEventListener("banyan:unauthorized", on401);
    return () => window.removeEventListener("banyan:unauthorized", on401);
  }, [nav]);
  // The admin-reset fence: a reset-but-unchanged account may only reach
  // the password page (mint faces also bounce server-side). This guard
  // sits AFTER every hook — a conditional early return above them would
  // change the hook count between renders and crash React (#300, caught
  // live on the demo stack).
  if (!loading && session?.mustChange && !mustChangeAllowed(loc.pathname)) {
    return <Navigate to="/settings/profile" replace />;
  }
  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      <Route element={<Layout />}>
        <Route path="/" element={<ReposPage />} />
        <Route path="/new" element={<NewPage />} />
        <Route path="/groups" element={<Gate capability="groups"><GroupsPage /></Gate>} />
        <Route path="/groups/:name" element={<Gate capability="groups"><GroupDetailPage /></Gate>} />
        <Route path="/merge_requests" element={<Gate capability="mergeRequests"><MergeRequestsGlobalPage /></Gate>} />
        <Route path="/r/:repo" element={<RepoHomePage />} />
        <Route path="/r/:repo/tree" element={<Gate capability="code"><TreePage /></Gate>} />
        <Route path="/r/:repo/tree/*" element={<Gate capability="code"><TreePage /></Gate>} />
        <Route path="/r/:repo/history" element={<Gate capability="history"><HistoryPage /></Gate>} />
        <Route
          path="/r/:repo/history/:ref"
          element={<LegacyHistoryRef />}
        />
        <Route path="/r/:repo/commit/:oid" element={<Gate capability="history"><CommitPage /></Gate>} />
        <Route path="/r/:repo/blame/*" element={<Gate capability="code"><BlamePage /></Gate>} />
        <Route path="/r/:repo/-/merge_requests" element={<Gate capability="mergeRequests"><MergeRequestsPage /></Gate>} />
        <Route path="/r/:repo/-/merge_requests/:iid" element={<Gate capability="mergeRequests"><MergeRequestPage /></Gate>} />
        <Route path="/r/:repo/branches" element={<Gate capability="branches"><BranchesPage /></Gate>} />
        <Route path="/r/:repo/subtrees" element={<SubtreesPage />} />
        <Route path="/r/:repo/-/subtrees/*" element={<SubtreeRoutes />} />
        <Route path="/r/:repo/members" element={<Gate capability="groups"><MembersPage /></Gate>} />
        <Route path="/r/:repo/settings" element={<Gate capability="settings"><SettingsPage /></Gate>} />
        <Route path="/r/:repo/settings/branch-protection" element={<Gate capability="settings"><BranchProtectionPage /></Gate>} />
        {/* the grouped shape (docs/design/data-model.md §15): /r/<group>/<project> —
            the project segment is the physical id; react-router's static
            segments outrank the legacy param routes, so both shapes coexist */}
        <Route path="/r/:group/:project" element={<RepoHomePage />} />
        <Route path="/r/:group/:project/tree" element={<Gate capability="code"><TreePage /></Gate>} />
        <Route path="/r/:group/:project/tree/*" element={<Gate capability="code"><TreePage /></Gate>} />
        <Route path="/r/:group/:project/history" element={<Gate capability="history"><HistoryPage /></Gate>} />
        <Route path="/r/:group/:project/commit/:oid" element={<Gate capability="history"><CommitPage /></Gate>} />
        <Route path="/r/:group/:project/blame/*" element={<Gate capability="code"><BlamePage /></Gate>} />
        <Route path="/r/:group/:project/-/merge_requests" element={<Gate capability="mergeRequests"><MergeRequestsPage /></Gate>} />
        <Route path="/r/:group/:project/-/merge_requests/:iid" element={<Gate capability="mergeRequests"><MergeRequestPage /></Gate>} />
        <Route path="/r/:group/:project/branches" element={<Gate capability="branches"><BranchesPage /></Gate>} />
        <Route path="/r/:group/:project/subtrees" element={<SubtreesPage />} />
        <Route path="/r/:group/:project/-/subtrees/*" element={<SubtreeRoutes />} />
        <Route path="/r/:group/:project/members" element={<Gate capability="groups"><MembersPage /></Gate>} />
        <Route path="/r/:group/:project/settings" element={<Gate capability="settings"><SettingsPage /></Gate>} />
        <Route path="/r/:group/:project/settings/branch-protection" element={<Gate capability="settings"><BranchProtectionPage /></Gate>} />
        <Route path="/settings" element={<Navigate to="/settings/profile" replace />} />
        <Route path="/settings/profile" element={<ProfilePage />} />
        <Route path="/settings/ssh-keys" element={<Gate capability="sshKeys"><SSHKeysPage /></Gate>} />
        <Route path="/settings/tokens" element={<Gate capability="tokens"><TokensPage /></Gate>} />
        <Route path="*" element={<Navigate to="/" replace />} />
      </Route>
    </Routes>
  );
}
