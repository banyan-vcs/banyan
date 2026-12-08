import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { useState, type ReactNode } from "react";
import { api } from "../api/client";
import { suggestName, type ImportJob } from "../api/imports";
import { repoHref, useRepoGroups } from "../repo";
import { useSession } from "../session";
import { useT } from "../i18n";
import { Empty, ErrorBox, Pill, Spinner } from "./ui";
import { useMutationError } from "../useMutationError";

/** ImportForm — the old imports page's form: one URL, one credential; the
 * gateway fetches every ref server-side and the imported repo is a
 * first-class banyan repository. */
export function ImportForm(): ReactNode {
  const t = useT();
  const { info } = useSession();
  const qc = useQueryClient();
  const [url, setUrl] = useState("");
  const [name, setName] = useState("");
  const [mode, setMode] = useState(info?.provider ? "session" : "token");
  const [token, setToken] = useState("");
  const [error, onError, clearError] = useMutationError();

  const create = useMutation({
    mutationFn: () =>
      api<{ id: string }>("/api/imports", {
        method: "POST",
        body: JSON.stringify({
          url: url.trim(),
          name: name.trim() || suggestName(url),
          auth: mode === "token" ? { mode: "token", token } : { mode: "session" },
        }),
      }),
    onSuccess: () => {
      clearError();
      setUrl("");
      setToken("");
      setName("");
      qc.invalidateQueries({ queryKey: ["imports"] });
    },
    onError,
  });
  const onUrlChange = (v: string): void => {
    setUrl(v);
    if (name === "" || name === suggestName(url)) setName(suggestName(v));
  };
  return (
    <form
      className="import-form"
      onSubmit={(e) => {
        e.preventDefault();
        if (url.trim()) create.mutate();
      }}
    >
      <input
        className="import-url"
        placeholder={t("https://github.com/owner/repo (or any git http URL)")}
        value={url}
        onChange={(e) => onUrlChange(e.target.value)}
      />
      <select value={mode} onChange={(e) => setMode(e.target.value)}>
        {info?.provider ? <option value="session">{t("my {0} login", info.provider.id)}</option> : null}
        <option value="token">{t("private token")}</option>
      </select>
      {mode === "token" && (
        <input type="password" placeholder={t("github / gitlab token")} value={token} onChange={(e) => setToken(e.target.value)} />
      )}
      <input placeholder={t("target name")} value={name} onChange={(e) => setName(e.target.value)} />
      <button className="btn" type="submit" disabled={create.isPending || !url.trim()}>
        {create.isPending ? t("starting…") : t("import")}
      </button>
      {error && <span className="muted import-error">{error}</span>}
    </form>
  );
}

/** ImportJobs — the job list (running jobs poll). */
export function ImportJobs(): ReactNode {
  const t = useT();
  const groups = useRepoGroups();
  const jobs = useQuery({
    queryKey: ["imports"],
    queryFn: () => api<{ imports: ImportJob[] }>("/api/imports"),
    refetchInterval: (query) =>
      (query.state.data?.imports || []).some((j) => j.status === "running") ? 3000 : false,
  });
  if (jobs.isPending) return <Spinner />;
  if (jobs.isError) return <ErrorBox error={jobs.error} />;
  if (jobs.data.imports.length === 0) return <Empty>{t("nothing imported yet.")}</Empty>;
  return (
    <table>
      <thead>
        <tr>
          <th>{t("repository")}</th>
          <th>{t("source")}</th>
          <th>{t("refs")}</th>
          <th>{t("status")}</th>
          <th>{t("started")}</th>
        </tr>
      </thead>
      <tbody>
        {jobs.data.imports.map((j) => (
          <tr key={j.id}>
            <td>
              {j.status === "succeeded" ? <Link to={repoHref(j.repo, groups[j.repo])}>{j.repo}</Link> : j.repo}
              {j.defaultBranch && <Pill>{j.defaultBranch}</Pill>}
            </td>
            <td className="muted mono">{j.sourceUrl}</td>
            <td className="muted">{j.refs || "—"}</td>
            <td>
              {j.status === "running" && <Pill>{t("running")}</Pill>}
              {j.status === "succeeded" && <Pill tone="ok">{t("done")}</Pill>}
              {j.status === "failed" && <span className="muted import-error">{j.error || t("failed")}</span>}
            </td>
            <td className="muted">{new Date(j.startedAt * 1000).toISOString().slice(0, 16).replace("T", " ")}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}
