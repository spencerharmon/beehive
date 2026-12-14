package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/spencerharmon/beehive/internal/digest"
	"github.com/spencerharmon/beehive/internal/git"
	"github.com/spencerharmon/beehive/internal/repo"
)

func digestCmd() *cobra.Command {
	c := &cobra.Command{Use: "digest", Short: "hive digest (DIGEST.md) tools"}
	c.AddCommand(&cobra.Command{
		Use:   "verify",
		Short: "validate DIGEST.md: stamp, base commit, item ids (the digest task's Check)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := findRoot()
			if err != nil {
				return err
			}
			b, err := os.ReadFile(filepath.Join(root, repo.DigestFile))
			if err != nil {
				return err
			}
			d, err := digest.Parse(string(b))
			if err != nil {
				return err
			}
			g := git.New(root)
			hasCommit := func(sha string) bool {
				_, err := g.Run(cmd.Context(), "cat-file", "-e", sha+"^{commit}")
				return err == nil
			}
			if !hasCommit(d.Base) {
				return fmt.Errorf("digest: stamp base %s is not a commit in this repo", d.Base)
			}
			if errs := digest.Check(d, digest.HiveResolver(root, hasCommit)); len(errs) > 0 {
				for _, e := range errs {
					fmt.Fprintln(cmd.ErrOrStderr(), "  -", e)
				}
				return fmt.Errorf("digest: %d problem(s); fix them and re-run", len(errs))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "DIGEST.md ok: base=%s items=%d pending=%d\n", d.Base, len(d.Items), len(d.Pending()))
			return nil
		},
	})
	return c
}
