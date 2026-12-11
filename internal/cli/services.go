package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/me/gowe/pkg/model"
	"github.com/spf13/cobra"
)

func newServicesCmd() *cobra.Command {
	var (
		all    bool
		asJSON bool
		labels []string
		limit  int
	)
	cmd := &cobra.Command{
		Use:   "services",
		Short: "List long-running services (gowe:Service tasks) and the resources they hold",
		Long: `Lists the services you may see, newest first: those of your own submissions
and of the worker groups you manage (server admins: all). Without --all only
services whose task has not ended are shown. STATE is the service state the
server shows (starting, ready, unhealthy, stopping, lost, stopped), or the task
state while the service has not reported yet.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{}
			if all {
				q.Set("all", "true")
			}
			if limit != 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			for _, l := range labels {
				k, v, ok := strings.Cut(l, "=")
				if !ok || k == "" || v == "" {
					return fmt.Errorf("invalid --label %q: expected key=value with a non-empty key and value", l)
				}
				q.Add("label", k+":"+v)
			}
			path := "/api/v1/services"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			out := cmd.OutOrStdout()
			resp, err := client.Get(path)
			if err != nil {
				return fmt.Errorf("list services: %w", err)
			}
			if asJSON {
				return printRaw(out, resp.Data)
			}
			var body struct {
				Services []model.ServiceListEntry `json:"services"`
			}
			if err := json.Unmarshal(resp.Data, &body); err != nil {
				return fmt.Errorf("parse response: %w", err)
			}
			if len(body.Services) == 0 {
				fmt.Fprintln(out, "No services found.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TASK\tSTATE\tWORKFLOW\tOWNER\tGROUP\tENDPOINT\tGPUS\tCORES/RAM\tWORKER\tSINCE\tREASON")
			for _, e := range body.Services {
				// Every string may come from a worker or a submitter: no
				// control character may reach the terminal.
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					orDash(terminalSafe(e.TaskID)), orDash(terminalSafe(serviceStateText(e))),
					orDash(terminalSafe(e.WorkflowName)), orDash(terminalSafe(e.Owner)),
					orDash(terminalSafe(e.WorkerGroup)), orDash(terminalSafe(e.URL)),
					orDash(serviceGPUText(e.GPUs)), serviceChargeText(e),
					orDash(terminalSafe(e.WorkerName)), serviceSinceText(e), orDash(terminalSafe(e.Reason)))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Include ended services")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the raw JSON")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "Only services of submissions with this label (repeatable, key=value)")
	cmd.Flags().IntVar(&limit, "limit", 0, fmt.Sprintf("Maximum number of services (1-%d; default %d)", model.MaxServiceListLimit, model.DefaultServiceListLimit))
	return cmd
}

// serviceStateText is the shown service state, the task state while there
// is none, with " (stop requested)" for a stop request.
func serviceStateText(e model.ServiceListEntry) string {
	s := e.ServiceState
	if s == "" {
		s = string(e.TaskState)
	}
	if e.StopRequested && s != model.ServiceStateStopping {
		s += " (stop requested)"
	}
	return s
}

// serviceGPUText is the GPU indexes, comma-separated.
func serviceGPUText(gpus []model.ServiceGPU) string {
	idx := make([]string, len(gpus))
	for i, g := range gpus {
		idx[i] = strconv.Itoa(g.Index)
	}
	return strings.Join(idx, ",")
}

// serviceChargeText is "<cores>/<ram> MiB" as charged, "-" for an unknown part.
func serviceChargeText(e model.ServiceListEntry) string {
	cores, ram := "-", "-"
	if e.ChargedCores != nil {
		cores = strconv.Itoa(*e.ChargedCores)
	}
	if e.ChargedRamMB != nil {
		ram = strconv.FormatInt(*e.ChargedRamMB, 10) + " MiB"
	}
	return cores + "/" + ram
}

// serviceSinceText is "ready <time>" for a ready service, "ended <time>" for
// an ended one, else "queued <time>" (when the task was created).
func serviceSinceText(e model.ServiceListEntry) string {
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	switch {
	case e.EndedAt != nil:
		return "ended " + at(*e.EndedAt)
	case e.ReadyAt != nil:
		return "ready " + at(*e.ReadyAt)
	case !e.QueuedSince.IsZero():
		return "queued " + at(e.QueuedSince)
	default:
		return "-"
	}
}
