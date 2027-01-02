package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/spf13/cobra"
)

func (application *app) status() *cobra.Command {
	var asJSON, costs bool
	var watch time.Duration
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show gateway traffic, latency, tokens, costs and capacity",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch < 0 {
				return errors.New("--watch interval cannot be negative")
			}

			chat, err := application.listenerClient(cmd)
			if err != nil {
				return err
			}

			settings := chat.settings.WithDefaults()
			interval := watch
			if application.chat == nil && !cmd.Flags().Changed("watch") {
				interval = time.Duration(settings.StatusWatch)
			}

			jsonOutput := asJSON || !cmd.Flags().Changed("json") && *settings.StatusJSON
			costsOnly := costs || !cmd.Flags().Changed("costs") && *settings.StatusCosts
			for {
				if err := chat.readStatus(cmd.Context(), cmd.OutOrStdout(), jsonOutput, costsOnly); err != nil || interval == 0 {
					return err
				}

				select {
				case <-cmd.Context().Done():
					return nil
				case <-time.After(interval):
				}
			}
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the selected snapshot as JSON")
	cmd.Flags().BoolVar(&costs, "costs", false, "Show estimated costs by model and line item")
	if application.chat == nil {
		clientTokenFlags(cmd)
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

func (chat *conversation) readStatus(ctx context.Context, out io.Writer, asJSON, costs bool) error {
	var status gateway.Status
	if err := chat.readSnapshot(ctx, "status", &status); err != nil {
		return err
	}

	if len(status.History) == 0 {
		return errors.New("invalid gateway status response")
	}

	if costs {
		if asJSON {
			return json.NewEncoder(out).Encode(status.Costs)
		}

		return writeCosts(out, status.Costs)
	}

	if asJSON {
		return json.NewEncoder(out).Encode(status)
	}

	if chat.showSetup {
		fmt.Fprintln(out, "System workflow: setup (disabled) - /setup to run once")
	}

	return writeStatus(out, status)
}

func costAmount(amount float64, tokens, unpriced, missing int64) string {
	if tokens == 0 && missing > 0 {
		return "unavailable"
	}

	if tokens > 0 && tokens == unpriced {
		return "unpriced"
	}

	if amount > 0 && amount < 0.01 {
		return strconv.FormatFloat(amount, 'g', 4, 64)
	}

	return fmt.Sprintf("%.2f", amount)
}

func costSummary(report *gateway.CostReport) string {
	summary := fmt.Sprintf("Estimated cost (%s) since %s: %s",
		cleanText(report.Currency),
		time.Unix(report.Since, 0).UTC().Format("2006-01-02 15:04 UTC"),
		costAmount(report.Estimated, report.Tokens, report.UnpricedTokens, report.MissingUsage))
	if report.MonthlyBudget > 0 {
		summary += fmt.Sprintf(" / %.2f monthly budget", report.MonthlyBudget)
	}

	if report.UnpricedTokens > 0 || report.MissingUsage > 0 {
		summary += fmt.Sprintf(" | %d unpriced tokens | %d calls without usage", report.UnpricedTokens, report.MissingUsage)
	}

	return summary
}

func writeCosts(out io.Writer, report *gateway.CostReport) error {
	if report == nil {
		_, err := fmt.Fprintln(out, "Cost tracking is disabled. Set costs.enabled to true in the gateway profile.")
		return err
	}

	fmt.Fprintln(out, costSummary(report))
	table := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "MODEL\tCALLS\tNO USAGE\tTOKENS\tUNPRICED\tESTIMATE")
	for _, model := range report.Models {
		fmt.Fprintf(table, "%s\t%d\t%d\t%d\t%d\t%s\n",
			cleanText(model.Name),
			model.Calls,
			model.MissingUsage,
			model.Tokens,
			model.UnpricedTokens,
			costAmount(model.Estimated, model.Tokens, model.UnpricedTokens, model.MissingUsage))
	}

	fmt.Fprintln(table, "\nMODEL\tLINE ITEM\tTOKENS\tUNPRICED\tESTIMATE")
	for _, model := range report.Models {
		for _, line := range model.Lines {
			fmt.Fprintf(table, "%s\t%s\t%d\t%d\t%s\n",
				cleanText(model.Name),
				cleanText(strings.ReplaceAll(line.Item, "_", " ")),
				line.Tokens,
				line.UnpricedTokens,
				costAmount(line.Estimated, line.Tokens, line.UnpricedTokens, 0))
		}
	}

	return table.Flush()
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
	if status.Costs != nil {
		fmt.Fprintln(out, costSummary(status.Costs))
	}
	if ops := status.Operations; ops != nil {
		fmt.Fprintf(out, "UTC month: %d attempts | %.6f %s estimated | %.6f held | %d budget alerts | ledger unavailable: %t\n",
			ops.Month.Calls, ops.Month.Estimated, ops.Currency, ops.Month.Held, len(ops.Alerts), ops.Unavailable)
	}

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
		fmt.Fprintf(table, "%s\t%d/%s\t%s\t%d\t%.1fms\t%d\t%d/%d\t%s\n",
			cleanText(model.Name),
			model.Active,
			model.Available.Add(units.Slots(model.Active)),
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
		fmt.Fprintf(table, "%s\t%d\t%s\t%d\t%d\t%d\t%d\t%d\n",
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
