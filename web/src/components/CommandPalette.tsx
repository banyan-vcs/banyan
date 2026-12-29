// CommandPalette.tsx — the ⌘K jump palette (the ui-v3 mockup's screen 02):
// one input over a dimmed, blurred page; three groups — go to (repositories
// by name, groups, the merge-request list), open merge requests, commands
// (new repository, switch theme). Everything rides the queries the pages
// already populate, so opening it is instant after the first visit.
// Keyboard: ↑↓ move · ↵ run · esc close; the selection carries a 3px
// accent bar and the night palette wears the yellow glow ring.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { queryKeys } from "../api/queryKeys";
import { listGitlabNames, listRepos } from "../api/repos";
import { listGroups } from "../api/groups";
import { listAllMergeRequests } from "../api/mergerequests";
import { repoHref } from "../repo";
import { can, useMode } from "../mode";
import { useT } from "../i18n";
import { setTheme, storedTheme, type ThemeChoice } from "../theme";
import { GroupsIcon, MergeIcon, RepositoriesIcon, SettingsIcon } from "./icons";

interface Entry {
  group: string; // i18n'd group title this entry renders under
  text: string; // lowercase-searchable haystack
  label: ReactNode;
  sub?: string; // right-aligned mono hint (the target path, "!iid · repo")
  icon: () => ReactNode;
  run: () => void;
}

const THEME_ORDER: ThemeChoice[] = ["auto", "light", "dark"];

export function CommandPalette({ onClose }: { onClose: () => void }): ReactNode {
  const t = useT();
  const nav = useNavigate();
  const mode = useMode();
  const [q, setQ] = useState("");
  const [sel, setSel] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const selRef = useRef<HTMLButtonElement>(null);

  const repos = useQuery({ queryKey: queryKeys.repos, queryFn: listRepos });
  const names = useQuery({
    queryKey: queryKeys.gitlabNames,
    queryFn: listGitlabNames,
    retry: false,
    staleTime: 60_000,
  });
  const groups = useQuery({
    queryKey: queryKeys.groups,
    queryFn: listGroups,
    retry: false,
    enabled: can(mode, "groups"),
  });
  const mrs = useQuery({
    queryKey: queryKeys.mergeRequestsAll("open"),
    queryFn: () => listAllMergeRequests("open"),
    enabled: can(mode, "mergeRequests"),
  });

  const display = (id: string): string => names.data?.names?.[id] || id;

  const themeLabel = (): string => {
    const cur = storedTheme();
    const names: Record<ThemeChoice, string> = { auto: t("auto"), light: t("day"), dark: t("night") };
    return names[cur];
  };

  const entries = useMemo<Entry[]>(() => {
    const go: Entry[] = [];
    const assignments = groups.data?.repoGroups ?? {};
    const list = [...(repos.data?.repos ?? [])].sort((a, b) => (b.updatedAt ?? 0) - (a.updatedAt ?? 0));
    for (const r of list.slice(0, 8)) {
      const g = assignments[r.id];
      const name = display(r.id);
      go.push({
        group: t("go to"),
        text: `${g ? g + "/" : ""}${name}`.toLowerCase(),
        label: g ? (
          <>
            <span className="p-grp">{g}/</span>
            {name}
          </>
        ) : (
          name
        ),
        sub: g ? `${g}/${name}` : `/r/${name}`,
        icon: RepositoriesIcon,
        run: () => nav(repoHref(r.id, g)),
      });
    }
    if (can(mode, "groups")) {
      go.push({
        group: t("go to"),
        text: t("Groups").toLowerCase(),
        label: t("Groups"),
        sub: "/groups",
        icon: GroupsIcon,
        run: () => nav("/groups"),
      });
    }
    if (can(mode, "mergeRequests")) {
      go.push({
        group: t("go to"),
        text: t("Merge Requests").toLowerCase(),
        label: t("Merge Requests"),
        sub: "/merge_requests",
        icon: MergeIcon,
        run: () => nav("/merge_requests"),
      });
    }
    const mrGroup: Entry[] = (mrs.data ?? []).slice(0, 6).map((m) => ({
      group: t("Merge Requests"),
      text: `!${m.iid} ${m.title} ${m.repo}`.toLowerCase(),
      label: `!${m.iid} ${m.title}`,
      sub: `${display(m.repo)} · !${m.iid}`,
      icon: MergeIcon,
      run: () => nav(`${repoHref(m.repo)}/-/merge_requests/${m.iid}`),
    }));
    const cmds: Entry[] = [
      {
        group: t("commands"),
        text: t("new repository").toLowerCase(),
        label: t("new repository"),
        sub: "/new",
        icon: RepositoriesIcon,
        run: () => nav("/new"),
      },
      {
        group: t("commands"),
        text: t("switch the theme").toLowerCase(),
        label: t("switch the theme ({0})", themeLabel()),
        icon: SettingsIcon,
        run: () => {
          const next = THEME_ORDER[(THEME_ORDER.indexOf(storedTheme()) + 1) % THEME_ORDER.length];
          setTheme(next);
        },
      },
    ];
    return [...go, ...mrGroup, ...cmds];
  }, [repos.data, names.data, groups.data, mrs.data, mode, t, nav]);

  const needle = q.trim().toLowerCase();
  const visible = entries.filter((e) => e.text.includes(needle));

  useEffect(() => {
    inputRef.current?.focus();
  }, []);
  useEffect(() => {
    setSel(0);
  }, [needle]);
  useEffect(() => {
    // jsdom ships no scrollIntoView — the optional call keeps tests honest
    selRef.current?.scrollIntoView?.({ block: "nearest" });
  }, [sel]);

  // group boundaries render only when the group has visible entries; the
  // flat visible[] order is what ↑↓ walks
  let lastGroup = "";
  let idx = -1;

  const runAt = (i: number): void => {
    const e = visible[i];
    if (!e) return;
    onClose();
    e.run();
  };

  return (
    <>
      <div className="dim-layer" onClick={onClose} />
      <div
        className="palette"
        role="dialog"
        aria-label={t("Search or jump to…")}
        onKeyDown={(e) => {
          if (e.key === "Escape") {
            e.preventDefault();
            onClose();
          } else if (e.key === "ArrowDown") {
            e.preventDefault();
            setSel((v) => Math.min(v + 1, visible.length - 1));
          } else if (e.key === "ArrowUp") {
            e.preventDefault();
            setSel((v) => Math.max(v - 1, 0));
          } else if (e.key === "Enter") {
            e.preventDefault();
            runAt(sel);
          }
        }}
      >
        <div className="p-in">
          <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" aria-hidden="true">
            <circle cx="7" cy="7" r="4.5" />
            <path d="m10.5 10.5 3.5 3.5" />
          </svg>
          <input
            ref={inputRef}
            value={q}
            placeholder={t("Search or jump to…")}
            onChange={(e) => setQ(e.target.value)}
            aria-label={t("Search or jump to…")}
          />
          <kbd>esc</kbd>
        </div>
        <div className="p-scroll">
          {visible.length === 0 && <div className="p-empty">{t("nothing matches")}</div>}
          {visible.map((e) => {
            idx += 1;
            const i = idx;
            const head = e.group !== lastGroup;
            lastGroup = e.group;
            return (
              <div key={`${e.group}:${i}:${e.text}`}>
                {head && <div className="g-title">{e.group}</div>}
                <button
                  ref={i === sel ? selRef : undefined}
                  className={"p-item" + (i === sel ? " sel" : "")}
                  onClick={() => runAt(i)}
                  onMouseEnter={() => setSel(i)}
                >
                  <span className="p-ico">{e.icon()}</span>
                  <span>{e.label}</span>
                  {e.sub && <span className="p-sub">{e.sub}</span>}
                </button>
              </div>
            );
          })}
        </div>
        <div className="p-foot">
          <span>{t("{0} results", String(visible.length))}</span>
          <span className="p-keys">
            <span>↑↓</span>
            <span>↵</span>
            <span>esc</span>
          </span>
        </div>
      </div>
    </>
  );
}
