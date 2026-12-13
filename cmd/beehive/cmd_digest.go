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
			if _, err := git.New(root).Run(cmd.Context(), "cat-file", "-e", d.Base+"^{commit}"); err != nil {
				return fmt.Errorf("digest: stamp base %s is not a commit in this repo", d.Base)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "DIGEST.md ok: base=%s items=%d pending=%d\n", d.Base, len(d.Items), len(d.Pending()))
			return nil
		},
	})
	return c
}
