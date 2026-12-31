// repoadmin.go — `repo force-push` and `repo placement`: two settings of
// one repository that anyone with a stake in it reads and an administrator
// turns. Each prints the setting as it stands; a flag changes it and
// prints what was kept.
package cli

import (
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// onOff is a switch as a line says it.
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func newRepoForcePushCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var on, off bool
	cmd := &cobra.Command{
		Use:   "force-push [repo] [--on | --off]",
		Short: "the repository's force-push switch, turned by --on or --off",
		Long: `Off — the default — keeps the subtree rollback guard: a push that
would rewind a directory timeline is refused. On lets it through and
rebuilds the woven views (docs/gateway/git-compat.md §6a). It takes
effect at once. A branch rule's --force-push is one branch's setting;
this one is the repository's. Anyone who may read the repository sees it;
turning it takes a service administrator.

Without a flag the switch is printed as it stands.`,
		Args: cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			if on && off {
				return &usageError{"repo force-push: --on and --off disagree"}
			}
			if !on && !off {
				var res apitypes.ForcePushResponse
				return r.callJSON(out, http.MethodGet, r.repoPath("/force-push"), nil, &res, func() {
					fmt.Fprintf(out.stdout, "force push %s\n", onOff(res.Enabled))
				})
			}
			req := apitypes.SetForcePushRequest{Enabled: on}
			return r.callJSON(out, http.MethodPut, r.repoPath("/force-push"), req, nil, func() {
				fmt.Fprintf(out.stdout, "force push %s\n", onOff(on))
			})
		}),
	}
	cmd.Flags().BoolVar(&on, "on", false, "let rewind-shaped subtree pushes through")
	cmd.Flags().BoolVar(&off, "off", false, "keep the rollback guard (the default)")
	return cmd
}

func newRepoPlacementCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var replicas int
	cmd := &cobra.Command{
		Use:   "placement [repo] [--replicas <n>]",
		Short: "on how many storage nodes the repository's packs are kept",
		Long: `The replica target of one repository (docs/storage/ha.md §6): on
how many storage nodes its packs are kept. It is a target — a cluster
with fewer nodes than the target keeps as many as it has. 0 is the
cluster's default, and where every repository starts. Anyone who may
read the repository sees the target; changing it takes a service
administrator.

Without --replicas the target is printed as it stands.`,
		Args: cobra.MaximumNArgs(1),
	}
	// RunE is set apart: it reads the flag off the command it belongs to.
	cmd.RunE = apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
		r, err := r.scoped(args)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("replicas") {
			if replicas < 0 {
				return &usageError{fmt.Sprintf("repo placement: --replicas %d (want 0, the cluster's default, or more)", replicas)}
			}
			req := apitypes.SetPlacementRequest{Replicas: int32(replicas)}
			return r.callJSON(out, http.MethodPut, r.repoPath("/placement"), req, nil, func() {
				fmt.Fprintln(out.stdout, replicasLine(replicas))
			})
		}
		var res apitypes.PlacementResponse
		return r.callJSON(out, http.MethodGet, r.repoPath("/placement"), nil, &res, func() {
			fmt.Fprintln(out.stdout, replicasLine(int(res.Replicas)))
		})
	})
	cmd.Flags().IntVar(&replicas, "replicas", 0, "keep the repository's packs on this many storage nodes; 0 is the cluster's default")
	return cmd
}

// replicasLine is the target as a line says it: 0 is the cluster's default.
func replicasLine(n int) string {
	if n == 0 {
		return "replicas 0 (the cluster's default)"
	}
	return fmt.Sprintf("replicas %d", n)
}
