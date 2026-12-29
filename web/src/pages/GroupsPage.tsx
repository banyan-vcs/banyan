// GroupsPage.tsx — the groups surface (docs/design/data-model.md §15):
// every group with its members (the assignment table joined against the
// registry), creation pointing at the /new page, and deletion (write
// rank — dropping a group unlabels its repos, nothing else).
import { queryKeys } from "../api/queryKeys";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import type { ReactNode } from "react";
import { deleteGroup, listGroups, partitionByGroup } from "../api/groups";
import { listRepos } from "../api/repos";
import { repoHref } from "../repo";
import { can, useMode } from "../mode";
import { useT } from "../i18n";
import { Empty, ErrorBox, Spinner, whenStr } from "../components/ui";

export function GroupsPage(): ReactNode {
  const t = useT();
  const mode = useMode();
  const qc = useQueryClient();
  const groups = useQuery({
    queryKey: queryKeys.groups,
    queryFn: listGroups,
    retry: false,
  });
  const repos = useQuery({
    queryKey: queryKeys.repos,
    queryFn: listRepos,
  });
  const del = useMutation({
    mutationFn: (name: string) => deleteGroup(name),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: queryKeys.groups });
      qc.invalidateQueries({ queryKey: queryKeys.repos });
    },
  });

  if (groups.isPending) return <Spinner />;
  if (groups.isError) return <ErrorBox error={groups.error} />;

  const list = groups.data.groups ?? [];
  const assignments = groups.data.repoGroups ?? {};
  const parts = partitionByGroup(repos.data?.repos ?? [], assignments, list);

  return (
    <>
      <div className="sec-label">
        <span className="no">{t("workspace")}</span>
        <span className="name">{t("Groups")}</span>
      </div>
      <p className="muted">
        {t(
          "a group is an organizational container: it folders the repository list and gates nothing — names and URLs stay untouched. Repositories take the label at creation or from their settings page."
        )}
      </p>
      {can(mode, "groups") && (
        <p className="pad">
          <Link className="btn" to="/new?kind=group">
            {t("new group")}
          </Link>
        </p>
      )}
      {list.length === 0 && <Empty>{t("no groups yet.")}</Empty>}
      {list.length > 0 && (
        <table>
          <thead>
            <tr>
              <th>{t("group")}</th>
              <th>{t("repositories")}</th>
              <th>{t("created")}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {parts.groups.map(({ info, repos: members }) => (
              <tr key={info.name}>
                <td>
                  <Link to={`/groups/${encodeURIComponent(info.name)}`}>
                    <strong>{info.name}</strong>
                  </Link>
                  {info.description && <span className="muted"> — {info.description}</span>}
                </td>
                <td>
                  {members.length === 0 && <span className="muted">—</span>}
                  {members.map((r) => (
                    <Link key={r.id} to={repoHref(r.id, assignments[r.id])} className="rowlink">
                      {r.id}
                    </Link>
                  ))}
                </td>
                <td className="muted">
                  {info.createdBy} · {whenStr(info.createdAt)}
                </td>
                <td>
                  <button
                    className="btn ghost danger"
                    disabled={del.isPending}
                    onClick={() => {
                      if (window.confirm(t("delete group {0}? its repositories keep their names — the label just goes away.", info.name)))
                        del.mutate(info.name);
                    }}
                  >
                    {t("delete")}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}
