import { lazy, Suspense, type ReactNode } from "react";
import type { MergeRequestDiscussion, MergeRequestView } from "../api/mergerequests";
import { useT } from "../i18n";
import { Avatar } from "./Avatar";
import { ErrorBox, Spinner } from "./ui";

const MergeRequestTimeline = lazy(() => import("./MergeRequestDiscussion").then((m) => ({ default: m.MergeRequestTimeline })));

export type MergeRequestAction = "approve" | "unapprove" | "merge" | "close" | "reopen";

export interface MergeRequestOverviewTabProps {
  repo: string;
  iid: string;
  view0: MergeRequestView | undefined;
  discussion: MergeRequestDiscussion | undefined;
  me: string;
  open: boolean;
  approvedByMe: boolean;
  approvalsNeeded: number;
  approvalsMet: boolean;
  blocking: string[];
  blocked: boolean;
  actPending: boolean;
  onAct: (what: MergeRequestAction) => void;
  onInvalidate: () => void;
}

export function MergeRequestOverviewTab({
  repo,
  iid,
  view0,
  discussion,
  me,
  open,
  approvedByMe,
  approvalsNeeded,
  approvalsMet,
  blocking,
  blocked,
  actPending,
  onAct,
  onInvalidate,
}: MergeRequestOverviewTabProps): ReactNode {
  const t = useT();
  return (
    <>
      <div className="merge-request-overview">
        {/* the merge box is the decision centre: its left edge carries the
            verdict — green while it can merge, red on a conflict or an
            outstanding request for changes, plain once it is closed */}
        <section className={"merge-box" + (open ? (view0?.mergeable && !blocked ? " ok" : " conf") : "")}>
          <h3>{t("merge status")}</h3>
          {open ? (
            view0?.mergeable ? (
              blocked ? (
                <ErrorBox
                  error={t("request-changes outstanding from {0} — their re-review is the key, a push never dismisses it.", blocking.join(", "))}
                  raw
                />
              ) : (
                <p className="ok-text">{t("mergeable — no conflicts against {0}.", view0.target)}</p>
              )
            ) : (
              <ErrorBox
                error={`${t("conflicts: ")}${(view0?.conflicts || []).join(", ") || t("the branches conflict")}${t(" — resolve on the source side, the check is live.")}`}
                raw
              />
            )
          ) : (
            <p className="muted">{t(view0?.state || "closed")}.</p>
          )}
          {open && view0?.rule_level && (
            <p className="muted">
              {approvalsNeeded > 0
                ? t(
                    "target rule: direct push {0}, delete {1}, force push {2}, approvals {3}/{4}",
                    view0.rule_direct_push,
                    view0.rule_delete,
                    view0.rule_force_push ? t("on") : t("off"),
                    view0.approvals?.length ?? 0,
                    approvalsNeeded,
                  )
                : t(
                    "target rule: direct push {0}, delete {1}, force push {2}, no approvals needed",
                    view0.rule_direct_push,
                    view0.rule_delete,
                    view0.rule_force_push ? t("on") : t("off"),
                  )}
            </p>
          )}
          {open && (
            <p className="act-row">
              <button className="btn primary" disabled={!view0?.mergeable || !approvalsMet || blocked || actPending} onClick={() => onAct("merge")}>
                {t("merge")}
              </button>
              {me && me !== view0?.author && (
                approvedByMe ? (
                  <button className="btn ghost" disabled={actPending} onClick={() => onAct("unapprove")}>
                    {t("revoke my approval")}
                  </button>
                ) : (
                  <button className="btn" disabled={actPending} onClick={() => onAct("approve")}>
                    {t("approve")}
                  </button>
                )
              )}
              <button className="btn ghost" disabled={actPending} onClick={() => onAct("close")}>
                {t("close")}
              </button>
            </p>
          )}
          {view0?.state === "closed" && (
            <p className="act-row">
              <button className="btn" disabled={actPending} onClick={() => onAct("reopen")}>
                {t("reopen")}
              </button>
            </p>
          )}
        </section>
        <section className="merge-box">
          <h3>{t("approvals")}</h3>
          {(view0?.approvals || []).length === 0 ? (
            <p className="muted">
              {t("none yet")}
              {approvalsNeeded > 0 ? t(" — {0} needed", approvalsNeeded) : ""}.
            </p>
          ) : (
            <ul className="approval-list">
              {(view0?.approvals || []).map((u) => (
                <li key={u}>
                  <Avatar name={u} size={20} ring="ok" />
                  <span className="mono">{u}</span>
                </li>
              ))}
            </ul>
          )}
          {approvalsNeeded > 0 && (
            <p className="muted">
              {t("{0}/{1} — the author's own approval never counts.", (view0?.approvals || []).length, approvalsNeeded)}
            </p>
          )}
        </section>
      </div>
      {view0 && (
        <Suspense fallback={<Spinner />}>
          <MergeRequestTimeline
            repo={repo}
            iid={iid}
            mergeRequest={{
              author: view0.author,
              created_at: view0.created_at,
              state: view0.state,
              merged_by: view0.merged_by || undefined,
              updated_at: view0.updated_at,
            }}
            discussion={discussion}
            sourceTip={view0.source_tip}
            canAct={!!me}
            onInvalidate={onInvalidate}
          />
        </Suspense>
      )}
    </>
  );
}
