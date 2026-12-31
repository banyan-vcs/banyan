// admin.go — `admin`: the operations surface, the IDL's AdminService
// (api/proto/banyan/v1/admin.proto): the storage nodes' health, the
// timelines and subtrees a repository stores, a repack of its pack
// fragments, and a snapshot of the metadata plane. nodes, repack and
// backup take a service administrator, which the server checks; the two
// inventories take read access to the repository. The repack and the
// backup finish when the server finishes — minutes on a large deployment
// — and ride the client without a timeout of its own.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func newAdminCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "admin",
		Short: "operations: nodes | timelines | subtrees | repack | backup",
		Long: `The operations surface: the storage nodes' health, the timelines
and subtrees a repository stores, a repack of its pack fragments
(docs/storage/indexing-packing.md §3.2), and an online snapshot of the
SQLite metadata plane (docs/storage/ha.md, its status note). nodes, repack and
backup answer a service administrator; timelines and subtrees answer
anyone who may read the repository.

repack and backup answer when the server is done — minutes on a large
deployment — and wait without a timeout of their own; the line on
stderr says so while they wait.`,
		RunE: familyRun(stderr,
			"admin: want nodes|timelines|subtrees|repack|backup",
			"admin: unknown subcommand %q"),
	}
	parent.AddCommand(
		newAdminNodesCmd(wsRoot, stdout, stderr),
		newAdminTimelinesCmd(wsRoot, stdout, stderr),
		newAdminSubtreesCmd(wsRoot, stdout, stderr),
		newAdminRepackCmd(wsRoot, stdout, stderr),
		newAdminBackupCmd(wsRoot, stdout, stderr),
	)
	return parent
}

func newAdminNodesCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "nodes",
		Short: "the storage nodes as the health table sees them",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			var res apitypes.ListClusterNodesResponse
			return r.callJSON(out, http.MethodGet, "/api/v1/cluster/nodes", nil, &res, func() {
				if !res.Cluster {
					fmt.Fprintln(out.stdout, "single-node deployment: no storage nodes to list")
					return
				}
				for _, n := range res.Nodes {
					fmt.Fprintf(out.stdout, "%s\t%s\t%s\n", n.Id, n.Addr, n.State)
				}
			})
		}),
	}
}

func newAdminTimelinesCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "timelines [repo]",
		Short: "a diagnostic view: every timeline the repository stores",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			var res apitypes.ListTimelinesResponse
			return r.callJSON(out, http.MethodGet, withQuery("/api/v1/timelines", url.Values{"repo": {r.repo}}), nil, &res, func() {
				for _, t := range res.Timelines {
					ref := ""
					if t.Ref != nil {
						ref = *t.Ref
					}
					fmt.Fprintf(out.stdout, "%s\t%s\t%s\t%s\n", t.Anchor, t.Name, short(t.Head), ref)
				}
			})
		}),
	}
}

func newAdminSubtreesCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "subtrees [repo]",
		Short: "the repository's directory timelines as a management listing",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			var res apitypes.ListSubtreesResponse
			return r.callJSON(out, http.MethodGet, withQuery("/api/v1/subtrees", url.Values{"repo": {r.repo}}), nil, &res, func() {
				for _, st := range res.Subtrees {
					mark := ""
					if st.Projected {
						mark = " (projected)"
					}
					fmt.Fprintf(out.stdout, "%s%s\n", st.Path, mark)
					for _, b := range st.Branches {
						subject, author := "", ""
						if b.Subject != nil {
							subject = *b.Subject
						}
						if b.Author != nil {
							author = *b.Author
						}
						fmt.Fprintf(out.stdout, "  %s\t%s\t%s\t%s\n", b.Name, short(b.Head), author, subject)
					}
				}
			})
		}),
	}
}

func newAdminRepackCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var minPacks string
	cmd := &cobra.Command{
		Use:   "repack [repo] [--min-packs <n>]",
		Short: "merge the repository's pack fragments",
		Long: `Merges the repository's pack fragments (docs/storage/indexing-packing.md
§3.2). --min-packs leaves the repository alone while it has fewer packs
than that; without it the server's default decides. The answer says what
changed: the pack count and the bytes before and after. On a large
repository this runs for minutes; the command waits.`,
		Args: cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			req := apitypes.RepackRequest{Repo: r.repo}
			if minPacks != "" {
				n, err := strconv.ParseUint(minPacks, 10, 31)
				if err != nil {
					return &usageError{fmt.Sprintf("admin repack: --min-packs %q (a pack count such as 10)", minPacks)}
				}
				req.Threshold = int32(n)
			}
			var res apitypes.RepackResult
			return r.callJSONLong(out, http.MethodPost, "/api/v1/repack", req, &res, func() {
				fmt.Fprintf(out.stdout, "packs %d → %d · objects %d · %s → %s · delta %s\n",
					int32Of(res.PacksBefore), int32Of(res.PacksAfter), int32Of(res.Objects),
					humanBytes(int64Of(res.BytesBefore)), humanBytes(int64Of(res.BytesAfter)), onOff(boolOf(res.Delta)))
			})
		}),
	}
	cmd.Flags().StringVar(&minPacks, "min-packs", "", "leave the repository alone while it has fewer packs than this; the server's default when left out")
	return cmd
}

// int32Of, int64Of and boolOf read the optional fields of a RepackResult,
// which the server fills as it measures.
func int32Of(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

func int64Of(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func boolOf(p *bool) bool {
	return p != nil && *p
}

func newAdminBackupCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "backup <path>",
		Short: "write an online snapshot of the SQLite metadata plane",
		Long: `Writes a snapshot of the metadata plane to a path on the server
(docs/storage/ha.md, its status note): the SQLite database copied whole while
readers and the writer keep running. A path that exists answers 409
CONFLICT_BACKUP_PATH: a snapshot is never overwritten. A deployment on
MySQL or PostgreSQL answers 409 as well: its backups belong to the
database's own tooling. The path is the server's, not this machine's.`,
		Args: cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			req := apitypes.BackupMetaRequest{Path: args[0]}
			var res apitypes.BackupMetaResponse
			return r.callJSONLong(out, http.MethodPost, "/api/v1/meta/backup", req, &res, func() {
				fmt.Fprintf(out.stdout, "backup %s: %s\n", res.Status, res.Path)
			})
		}),
	}
}
