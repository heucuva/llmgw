package cmd

import (
	"cmp"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

var keysListCmd = cobra.Command{
	Use:   "list",
	Short: "List owners, key names, lifetimes and expiration status",
	Args:  cobra.NoArgs,
	RunE:  listKeys,
}

func init() {
	keyCommands.register(keysListCmd, addKeyUserFlag)
}

func listKeys(cmd *cobra.Command, args []string) error {
	store, username, err := openUserKeyStore(cmd)
	if err != nil {
		return err
	}

	entries, err := store.List()
	if err != nil {
		return err
	}

	out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(out, "USERNAME\tNAME\tCREATED (UTC)\tDURATION\tEXPIRES (UTC)\tSTATUS")
	now := time.Now()
	for _, entry := range entries {
		if username != "" && entry.Username != username {
			continue
		}

		info := entry.Metadata(now)
		expires := "never"
		if !info.Expires.IsZero() {
			expires = info.Expires.Format(time.RFC3339)
		}

		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\n",
			cmp.Or(info.Username, "-"),
			info.Name,
			info.Created.Format(time.RFC3339),
			info.Duration,
			expires,
			info.Status)
	}

	return out.Flush()
}
