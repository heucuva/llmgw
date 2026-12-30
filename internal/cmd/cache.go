package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) cache() *cobra.Command {
	var asJSON, documents bool
	var view, contents string
	cmd := &cobra.Command{
		Use:     "cache",
		Aliases: []string{"files"},
		Short:   "Browse stored documents and cached file ranges for this listener key",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			chat, err := application.listenerClient(cmd)
			if err != nil {
				return err
			}

			if chat.token == nil {
				return errors.New("file cache access requires listener API key authentication")
			}

			settings := chat.settings.WithDefaults()
			asJSON := asJSON || !cmd.Flags().Changed("json") && *settings.CacheJSON
			documents := documents || !cmd.Flags().Changed("documents") && *settings.CacheDocuments
			var rows []gateway.CacheNamespace
			if err := chat.readSnapshot(cmd.Context(), "cache", &rows); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			prefix := view
			if cmd.Flags().Changed("contents") {
				prefix = contents
			}

			if prefix == "" {
				if cmd.Flags().Changed("contents") || cmd.Flags().Changed("view") {
					return errors.New("specify a cache reference or unique prefix")
				}

				if documents {
					var items []gateway.CacheDocument
					for _, row := range rows {
						items = append(items, row.Items...)
					}

					if asJSON {
						return json.NewEncoder(out).Encode(items)
					}

					return writeDocuments(out, items)
				}

				if asJSON {
					return json.NewEncoder(out).Encode(rows)
				}

				return writeCache(out, rows)
			}

			var ref string
			var document bool
			for _, row := range rows {
				for _, item := range row.Items {
					if !item.Details || !strings.HasPrefix(item.Label, prefix) {
						continue
					}

					if ref != "" {
						return errors.New("ambiguous cache entry; specify a longer reference")
					}

					ref, document = item.Label, true
				}

				for _, file := range row.Ranges {
					if !strings.HasPrefix(file.Ref, prefix) {
						continue
					}

					if ref != "" {
						return errors.New("ambiguous cache entry; specify a longer reference")
					}

					ref = file.Ref
				}
			}

			if ref == "" || strings.ContainsAny(ref, "/?#") {
				return errors.New("cache entry unavailable or expired")
			}

			if document && contents != "" {
				var transcript gateway.DocumentContents
				if err := chat.readSnapshot(cmd.Context(), "cache/"+ref+"?view=contents", &transcript); err != nil {
					return err
				}

				if transcript.Text == "" {
					return errors.New("gateway did not return document contents")
				}

				if asJSON {
					return json.NewEncoder(out).Encode(transcript)
				}

				_, err := fmt.Fprintln(out, strings.TrimSuffix(cleanText(transcript.Text), "\n"))
				return err
			}

			if document {
				var summary gateway.DocumentSummary
				if err := chat.readSnapshot(cmd.Context(), "cache/"+ref, &summary); err != nil {
					return err
				}

				if asJSON {
					return json.NewEncoder(out).Encode(summary)
				}

				_, err := fmt.Fprintf(out, "%s | %s | %d rounds | %d planner messages | %d component messages\n%d/%d completed components | %d pending calls | %d lookups\n",
					cleanText(summary.Kind),
					cleanText(summary.API),
					summary.Rounds,
					summary.Messages,
					summary.ComponentMessages,
					summary.Completed,
					summary.Components,
					summary.Pending,
					summary.Lookups)
				return err
			}

			var preview gateway.CachePreview
			if err := chat.readSnapshot(cmd.Context(), "cache/"+ref, &preview); err != nil {
				return err
			}

			if asJSON {
				return json.NewEncoder(out).Encode(preview)
			}

			_, err = fmt.Fprintln(out, cleanText(preview.Text))
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the inventory or preview as JSON")
	cmd.Flags().BoolVar(&documents, "documents", false, "List retained planner documents, including history without file ranges")
	cmd.Flags().StringVar(&view, "view", "", "Show a document summary or cached text by unique reference or prefix")
	cmd.Flags().StringVar(&contents, "contents", "", "Show a document transcript or cached file text by unique reference or prefix")
	cmd.MarkFlagsMutuallyExclusive("documents", "view", "contents")
	if application.chat == nil {
		cmd.Flags().String("api-key-file", "", "Read the listener token from a private text file instead of prompting")
	}

	return cmd
}

func writeDocuments(out io.Writer, items []gateway.CacheDocument) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(out, "No stored documents.")
		return err
	}

	table := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "DOCUMENT\tSTATE\tBYTES\tRANGES\tLAST ACCESSED\tEXPIRES")
	for _, item := range items {
		state := cleanText(item.State)
		if item.Checkpoint {
			state = "checkpoint / " + state
		}

		fmt.Fprintf(table, "%s\t%s\t%d\t%d\t%s\t%s\n",
			cleanText(item.Label),
			state,
			item.Bytes,
			item.Ranges,
			item.Accessed.Local().Format(time.RFC3339),
			item.Expires.Local().Format(time.RFC3339))
	}

	return table.Flush()
}

func writeCache(out io.Writer, rows []gateway.CacheNamespace) error {
	table := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	count := 0
	for _, row := range rows {
		fmt.Fprintf(out, "%s / %s: %d documents | %d encrypted bytes | %d ranges\n",
			cleanText(row.Username),
			cleanText(row.Key),
			row.Documents,
			row.Bytes,
			len(row.Ranges))
		for _, file := range row.Ranges {
			if count == 0 {
				fmt.Fprintln(table, "REF\tLINES\tBYTES\tEXPIRES\tSTATE\tPATH")
			}

			state := "handoff"
			if file.Saved {
				state = "snapshot"
			}

			fmt.Fprintf(table, "%s\t%d-%d\t%d\t%s\t%s\t%s\n",
				cleanText(file.Ref),
				file.Start,
				file.End,
				file.Bytes,
				file.Expires.Local().Format(time.RFC3339),
				state,
				cleanText(file.Path))
			count++
		}
	}

	if count == 0 {
		fmt.Fprintln(out, "No cached file ranges. Use cache --documents to list stored planner documents.")
	}

	return table.Flush()
}
