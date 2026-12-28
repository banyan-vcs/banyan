// BlamePage.tsx — blame a file at a ref: GET /api/v1/blame returns
// --line-porcelain output byte-pinned against git blame. Under
// /-/subtrees/<dir> the file is the directory's and the ref its view's
// (docs/design/subtree-parity.md §5).
import { queryKeys } from "../api/queryKeys";
import { useQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { apiText, qs } from "../api/client";
import { parseBlame } from "../api/blame";
import { BlameView } from "../components/BlameView";
import { ErrorBox, Spinner } from "../components/ui";
import { useRepoId, useScopeBase, useSubtree } from "../repo";
import { useT } from "../i18n";

export function BlamePage(): ReactNode {
  const t = useT();
  const { "*": splat = "" } = useParams();
  const repo = useRepoId();
  const base = useScopeBase();
  const subtree = useSubtree();
  const sub = subtree ? subtree.sub : "";
  const [params] = useSearchParams();
  const path = (subtree ? subtree.rest : splat).replace(/^\/+/, "");
  const ref = params.get("ref") || "";

  const blame = useQuery({
    queryKey: queryKeys.blame(repo, ref, path, sub),
    queryFn: () => apiText(`/api/v1/blame${qs({ repo, rev: ref, path, sub })}`),
    enabled: ref !== "" && path !== "",
    retry: false,
  });

  return (
    <>
      <h1>
        {t("Blame")} · <code>{path}</code>
        {ref ? <span className="muted"> @ {ref}</span> : null}
      </h1>
      <p className="pad">
        <Link to={`${base}/tree/${path}${ref ? `?ref=${encodeURIComponent(ref)}` : ""}`}>{t("← back to the file")}</Link>
      </p>
      {blame.isPending && <Spinner />}
      {blame.isError && <ErrorBox error={blame.error} />}
      {blame.isSuccess && <BlameView lines={parseBlame(blame.data)} />}
    </>
  );
}
