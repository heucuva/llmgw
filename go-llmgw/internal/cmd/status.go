package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/heucuva/go-llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) status() *cobra.Command {
	var asJSON bool
	var watch time.Duration
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show gateway traffic, latency, tokens and capacity",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch < 0 {
				return errors.New("--watch interval cannot be negative")
			}

			chat, err := application.listenerClient(cmd)
			if err != nil {
				return err
			}

			for {
				if err := chat.readStatus(cmd.Context(), cmd.OutOrStdout(), asJSON); err != nil || watch == 0 {
					return err
				}

				select {
				case <-cmd.Context().Done():
					return nil
				case <-time.After(watch):
				}
			}
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the full snapshot as JSON")
	if application.chat == nil {
		cmd.Flags().String("api-key-file", "", "Read the listener token from a private text file instead of prompting")
		cmd.Flags().DurationVar(&watch, "watch", 0, "Repeat in the shell at this interval (e.g. 5s)")
	}

	return cmd
}

func (application *app) listenerClient(cmd *cobra.Command) (*conversation, error) {
	if application.chat != nil {
		return application.chat, nil
	}

	config, err := gateway.Load(application.path)
	if err != nil {
		return nil, err
	}

	chat := newConversation(config)
	if config.APIKeys != nil {
		chat.token, err = clientToken(cmd)
	}

	return chat, err
}

func (chat *conversation) readSnapshot(ctx context.Context, path string, result any) error {
	settings := chat.settings.WithDefaults()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.ProbeTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chat.baseURL+"/"+path, nil)
	if err != nil {
		return err
	}

	resource, _, _ := strings.Cut(path, "/")
	response, err := chat.send(req)
	if err != nil {
		return fmt.Errorf("read gateway %s: %w", resource, err)
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway %s: HTTP %d", resource, response.StatusCode)
	}

	if err := json.NewDecoder(io.LimitReader(response.Body, int64(settings.EventBytes))).Decode(result); err != nil {
		return fmt.Errorf("invalid gateway %s response", resource)
	}

	return nil
}

func (chat *conversation) readStatus(ctx context.Context, out io.Writer, asJSON bool) error {
	var status gateway.Status
	if err := chat.readSnapshot(ctx, "status", &status); err != nil {
		return err
	}

	if len(status.History) == 0 {
		return errors.New("invalid gateway status response")
	}

	if asJSON {
		return json.NewEncoder(out).Encode(status)
	}

	return writeStatus(out, status)
}

func writeStatus(out io.Writer, status gateway.Status) error {
	if status.Change.State != "" {
		fmt.Fprintln(out, cleanText(profileNotice(status.Change)))
		if status.Change.State == "pending" || status.Change.State == "failed" {
			fmt.Fprintln(out, "Approve in the web console or type reload in the serve terminal.")
		}
	}

	fmt.Fprintf(out, "Gateway up %s | %d active | %d completed | %d failed | %d canceled\n",
		time.Duration(status.UptimeSeconds)*time.Second,
		status.Active,
		status.Completed,
		status.Failed,
		status.Canceled)
	fmt.Fprintf(out, "Latency: %.1f ms mean | %.1f ms p95 | %.1f ms first output\n",
		status.MeanMS,
		status.P95MS,
		status.FirstOutputMS)
	fmt.Fprintf(out, "Reported tokens: %d in | %d out | %.1f tok/s\n",
		status.InputTokens,
		status.OutputTokens,
		status.OutputRate)
	fmt.Fprintf(out, "Capacity: %d busy responses | %d planner recoveries\n",
		status.GatewayBusy,
		status.CapacityRecoveries)
	fmt.Fprintf(out, "Reservations blocked: %d full | %d timed out | %d queue disabled | %d inactive\n",
		status.QueueFull,
		status.QueueTimeout,
		status.QueueDisabled,
		status.PoolInactive)
	fmt.Fprintf(out, "File cache: %d hits | %d misses | %d native conversions | %d merged reads\n\n",
		status.ReadsCached,
		status.ReadsMissed,
		status.ReadsNative,
		status.ReadsMerged)

	table := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "MODEL\tSLOTS USED\tAVAILABLE\tCALLS\tMEAN\tOUT\tREASONING WARN/STOP\tPOOLS")
	for _, model := range status.Models {
		fmt.Fprintf(table, "%s\t%d/%d\t%d\t%d\t%.1fms\t%d\t%d/%d\t%s\n",
			cleanText(model.Name),
			model.Active,
			model.Active+model.Available,
			model.Available,
			model.Calls,
			model.MeanMS,
			model.Output,
			model.ReasoningWarnings,
			model.ReasoningStops,
			cleanText(strings.Join(model.Pools, ", ")))
	}

	fmt.Fprintln(table, "\nPOOL\tACTIVE\tAVAILABLE\tQUEUED\tFULL\tTIMEOUT\tDISABLED\tINACTIVE")
	for _, pool := range status.Pools {
		fmt.Fprintf(table, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
			cleanText(pool.Name),
			pool.Active,
			pool.Available,
			pool.Queued,
			pool.QueueFull,
			pool.QueueTimeout,
			pool.QueueDisabled,
			pool.PoolInactive)
	}

	return table.Flush()
}
