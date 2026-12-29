// HistoryPage.tsx — branch history with cursor paging (from=<last oid>) and
// an optional path filter ("/a/b" keeps commits whose subtree changed).
// Under /-/subtrees/<dir> it is the directory's view that is walked and the
// path is the directory's (docs/design/subtree-parity.md §5); a commit it
// lists is still the repository's own object, and its page the repository's.
import { queryKeys } from "../api/queryKeys";
import { useInfiniteQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { api, qs } from "../api/client";
import type { LogResponse } from "../api/types";
import { ErrorBox, Spinner, shortOid, whenStr } from "../components/ui";
import { Avatar } from "../components/Avatar";
import { useRepoBase, useRepoId, useSub } from "../repo";
import { useT } from "../i18n";

const PAGE = 30;

export function HistoryPage(): ReactNode {
  const t = useT();
  const { ref: routeRef = "" } = useParams();
  const repo = useRepoId();
  const base = useRepoBase();
  const sub = useSub();
  const [params, setParams] = useSearchParams();
  // The ref rides ?ref= so branch names with slashes share cleanly (the
  // :ref path param could never match them).
  const branch = params.get("ref") || routeRef;
  const pathFilter = params.get("path") || "";

  const history = useInfiniteQuery({
    queryKey: queryKeys.log(repo, branch, pathFilter, sub),
    queryFn: ({ pageParam }) =>
      api<LogResponse>(`/api/v1/log${qs({ repo, rev: branch, path: pathFilter, limit: PAGE, from: pageParam, sub })}`),
    initialPageParam: "",
    getNextPageParam: (last) =>
      last.entries.length === PAGE ? last.entries[last.entries.length - 1].oid : undefined,
  });
  const entries = history.data?.pages.flatMap((p) => p.entries) || [];

  return (
    <>
      <h1>
        {t("Commits")}{branch ? <> · <code>{branch}</code></> : null}
      </h1>
      <form
        className="path-filter"
        onSubmit={(e) => {
          e.preventDefault();
          const input = (e.currentTarget.elements.namedItem("path") as HTMLInputElement).value.trim();
          const next = new URLSearchParams(params);
          if (input) next.set("path", input);
          else next.delete("path");
          setParams(next, { replace: true });
        }}
      >
        <input name="path" placeholder={t("filter by path (e.g. /a/b — only commits touching that subtree)")} defaultValue={pathFilter} />
        <button className="btn ghost" type="submit">
          {t("filter")}
        </button>
      </form>
      {history.isPending && <Spinner />}
      {history.isError && <ErrorBox error={history.error} />}
      {history.isSuccess && entries.length === 0 && (
        <p className="muted pad">
          {t("no commits")}
          {pathFilter ? t(" touching {0}", pathFilter) : ""}.
        </p>
      )}
      {entries.length > 0 && (
        <div className="graph-tl">
          {entries.map((e) => (
            <div key={e.oid} className={"g-item" + (e.parents > 1 ? " merge" : "")}>
              <Link className="g-subject" to={`${base}/commit/${e.oid}`}>{e.subject}</Link>
              <div className="g-meta">
                <Avatar name={e.author} size={16} />
                <span className="g-author">{e.author}</span>
                <span>{whenStr(e.when)}</span>
                {e.parents > 1 && <span>{t("merge")}</span>}
                <Link className="g-oid" to={`${base}/commit/${e.oid}`}>{shortOid(e.oid)}</Link>
              </div>
            </div>
          ))}
        </div>
      )}
      {history.hasNextPage && (
        <p className="pad">
          <button className="btn ghost" onClick={() => history.fetchNextPage()} disabled={history.isFetchingNextPage}>
            {history.isFetchingNextPage ? t("loading…") : t("load more")}
          </button>
        </p>
      )}
    </>
  );
}
