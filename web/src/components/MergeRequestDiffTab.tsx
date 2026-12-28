import { lazy, Suspense, type ReactNode } from "react";
import { toDiffViewFiles } from "../api/diffview";
import type { MergeRequestDiscussion, MergeRequestView } from "../api/mergerequests";
import { useT } from "../i18n";
import { ErrorBox, Spinner } from "./ui";

// The diff view (highlight.js grammars included) is the heaviest leaf in
// the bundle — it code-splits behind the changes tab, as does the editor
// the inline edit opens.
const MergeRequestDiff = lazy(() => import("./MergeRequestDiff").then((m) => ({ default: m.MergeRequestDiff })));
const MergeRequestFileEdit = lazy(() => import("./MergeRequestFileEdit").then((m) => ({ default: m.MergeRequestFileEdit })));
const MergeRequestReviewBar = lazy(() => import("./MergeRequestDiscussion").then((m) => ({ default: m.MergeRequestReviewBar })));

export interface MergeRequestDiffTabProps {
  repo: string;
  sub?: string; // the directory the request's branches are read at ("" — the repository's own)
  iid: string;
  view0: MergeRequestView | undefined;
  me: string;
  open: boolean;
  view: "split" | "unified";
  onViewChange: (v: "split" | "unified") => void;
  editingPath: string;
  onEdit: (path: string) => void;
  diffPending: boolean;
  diffError: unknown;
  diffData: string | undefined;
  discussion: MergeRequestDiscussion | undefined;
  commentPending: boolean;
  commentError: unknown;
  onComment: (a: { body: string; path?: string; side?: "old" | "new"; line?: number; parentID?: number }) => void;
  onInvalidate: () => void;
}

export function MergeRequestDiffTab({
  repo,
  sub,
  iid,
  view0,
  me,
  open,
  view,
  onViewChange,
  editingPath,
  onEdit,
  diffPending,
  diffError,
  diffData,
  discussion,
  commentPending,
  commentError,
  onComment,
  onInvalidate,
}: MergeRequestDiffTabProps): ReactNode {
  const t = useT();
  if (view0?.state !== "open") {
    return <p className="muted pad">{t("the request is {0} — the change view is the stored record above.", t(view0?.state || "closed"))}</p>;
  }
  if (!view0?.merge_base) {
    return <p className="muted pad">{t("unrelated histories — no merge base to diff against.")}</p>;
  }
  return (
    <>
      {diffPending && <Spinner />}
      {!!diffError && <ErrorBox error={diffError} />}
      {editingPath && view0 && (
        <Suspense fallback={<Spinner label={t("loading editor…")} />}>
          <MergeRequestFileEdit
            repo={repo}
            sub={sub}
            branch={view0.source}
            base={view0.source_tip}
            path={editingPath}
            defaultMessage={`update ${editingPath} via merge request !${iid}`}
            onDone={() => {
              onEdit("");
              onInvalidate();
            }}
          />
        </Suspense>
      )}
      {diffData && (
        <Suspense fallback={<Spinner />}>
          <MergeRequestDiff
            files={toDiffViewFiles(diffData)}
            view={view}
            onViewChange={onViewChange}
            onEdit={me ? onEdit : undefined}
            editingPath={editingPath}
            comments={discussion?.comments}
            sourceTip={view0?.source_tip}
            canComment={!!me && open && !commentPending}
            onComment={
              me
                ? (body, path, side, line, parentID) =>
                    onComment({ body, path, side, line, parentID })
                : undefined
            }
          />
        </Suspense>
      )}
      {!!commentError && (
        <ErrorBox error={commentError instanceof Error ? commentError : String(commentError)} />
      )}
      {me && open && view0 && (
        <Suspense fallback={null}>
          <MergeRequestReviewBar repo={repo} iid={iid} me={me} author={view0.author} onInvalidate={onInvalidate} />
        </Suspense>
      )}
    </>
  );
}
