package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/pkg/model"
	"github.com/spf13/cobra"
)

// Queue pause commands (#458): hold worker tasks that are not yet handed out,
// for the server, a worker group or a worker, and stop new submissions.

const queueAPIPath = "/api/v1/admin/queue"

// queuePollInterval is the time between two reads of pause --wait (tests
// shorten it).
var queuePollInterval = 5 * time.Second

func newAdminQueueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Pause or resume the queue, a worker group, a worker or new submissions",
		Long: `Pauses the hand-out of worker tasks, for the whole server, one worker group or
one worker, or stops new submissions. Running tasks and services go on; tasks
of the local, server-side container and BV-BRC executors are not paused.

The server, group and submission switches survive a server restart. The pause
of a batch worker ends when the worker stops: it registers as a new worker.
Server admins only.`,
	}
	cmd.AddCommand(newAdminQueueStatusCmd(), newAdminQueuePauseCmd(), newAdminQueueResumeCmd())
	return cmd
}

func newAdminQueueStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show what is paused and how many tasks run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := getQueueStatus()
			if err != nil {
				return err
			}
			printQueueStatus(cmd.OutOrStdout(), st)
			return nil
		},
	}
}

// queueScopeFlags are the scope flags of pause and resume (none: server).
type queueScopeFlags struct {
	group, worker string
	submissions   bool
}

func (f *queueScopeFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.group, "group", "", `Only this worker group (the default group is "default")`)
	cmd.Flags().StringVar(&f.worker, "worker", "", "Only the worker with this id")
	cmd.Flags().BoolVar(&f.submissions, "submissions", false, "New submissions, and restarts of failed ones, instead of worker tasks")
	cmd.MarkFlagsMutuallyExclusive("group", "worker", "submissions")
}

// request returns the change the flags name and how to call its scope.
func (f *queueScopeFlags) request(cmd *cobra.Command, paused bool) (model.QueuePauseRequest, string, error) {
	req := model.QueuePauseRequest{Scope: model.QueueScopeServer, Paused: paused}
	switch {
	case cmd.Flags().Changed("group"):
		if err := groupacl.ValidateGroupName(f.group); err != nil {
			return req, "", fmt.Errorf("--group: %w", err)
		}
		req.Scope, req.Name = model.QueueScopeGroup, f.group
		return req, "worker group " + f.group, nil
	case cmd.Flags().Changed("worker"):
		if f.worker == "" {
			return req, "", errors.New("--worker: worker id is empty")
		}
		req.Scope, req.Name = model.QueueScopeWorker, f.worker
		return req, "worker " + f.worker, nil
	case f.submissions:
		req.Scope = model.QueueScopeSubmissions
		return req, "new submissions", nil
	}
	return req, "the whole server", nil
}

func newAdminQueuePauseCmd() *cobra.Command {
	var (
		scope   queueScopeFlags
		wait    bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "pause",
		Short: "Stop handing out worker tasks (or, with --submissions, accepting submissions)",
		Long: `Stops handing out worker tasks of the whole server, or with --group or
--worker of one worker group or one worker. Running tasks and services go on.
Queued tasks and steps wait and are not failed for missing workers while the
server or their group is paused. A paused worker gives no such protection: to
stop all workers of a group, pause the group.

With --submissions no submission is created or restarted (HTTP 503, server
admins included); running submissions go on.

--wait returns when no batch task runs in the scope any more. Services are not
waited for. On a timeout the command fails and the pause stays.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			req, what, err := scope.request(cmd, true)
			switch {
			case err != nil:
				return err
			case wait && scope.submissions:
				return errors.New("--wait cannot be combined with --submissions")
			case !wait && cmd.Flags().Changed("timeout"):
				return errors.New("--timeout needs --wait")
			case timeout < 0:
				return errors.New("--timeout must not be negative")
			}
			st, err := setQueue(req)
			if err != nil {
				return fmt.Errorf("pause %s: %w", what, err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Paused: %s\n", what)
			if !wait {
				printQueueStatus(out, st)
				return nil
			}
			return waitQueueDrained(out, cmd.ErrOrStderr(), req, what, st, timeout)
		},
	}
	scope.register(cmd)
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait until no batch task runs in the scope")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "With --wait: give up after this time (0 = never)")
	return cmd
}

func newAdminQueueResumeCmd() *cobra.Command {
	var scope queueScopeFlags
	var force bool
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Hand out worker tasks (or, with --submissions, accept submissions) again",
		Long: `Ends the pause of the whole server, or with --group, --worker or --submissions
that one. Each pause is ended on its own: a group stays paused while the
server is.

Start the workers first. A resume of the server or of a group is refused while no
batch worker is online on the server, or no worker of the group: waiting steps
with a container image would at once run on the server's default executor or
fail, and others may be failed for missing workers. --force resumes anyway.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			req, what, err := scope.request(cmd, false)
			if err != nil {
				return err
			}
			req.Force = force
			st, err := setQueue(req)
			if err != nil {
				return fmt.Errorf("resume %s: %w", what, err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Resumed: %s\n", what)
			if st.OnlineBatchWorkers != nil && *st.OnlineBatchWorkers == 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: no batch worker of %s takes tasks now (none is online, or each is paused itself): batch tasks wait, and may be failed when none is online.\n", what)
			}
			printQueueStatus(out, st)
			return nil
		},
	}
	scope.register(cmd)
	cmd.Flags().BoolVar(&force, "force", false, "Resume the server or a group although no worker is online for it")
	return cmd
}

func getQueueStatus() (*model.QueueStatus, error) {
	resp, err := client.Get(queueAPIPath)
	if err != nil {
		return nil, err
	}
	return parseQueueStatus(resp)
}

func setQueue(req model.QueuePauseRequest) (*model.QueueStatus, error) {
	resp, err := client.Put(queueAPIPath, req)
	if err != nil {
		return nil, err
	}
	return parseQueueStatus(resp)
}

func parseQueueStatus(resp *apiResponse) (*model.QueueStatus, error) {
	var st model.QueueStatus
	if err := json.Unmarshal(resp.Data, &st); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	return &st, nil
}

// queueScopeRunning is the number of batch tasks running in the scope of req,
// and whether that scope is (still) paused.
func queueScopeRunning(st *model.QueueStatus, req model.QueuePauseRequest) (running int, paused bool) {
	switch req.Scope {
	case model.QueueScopeGroup:
		for _, g := range st.Groups {
			if g.Group == req.Name {
				return g.Running, true
			}
		}
		return 0, false
	case model.QueueScopeWorker:
		for _, w := range st.Workers {
			if w.ID == req.Name {
				return w.Running, true
			}
		}
		return 0, false
	}
	return st.Running.Total, st.Server.Paused
}

// waitQueueDrained polls until two reads in a row, the first of them st (the
// answer to the pause), show no running batch task in the scope of req. It
// fails when the scope is no longer paused, on a refusal by the server and
// after timeout (0: never). A server that cannot be reached is asked again.
func waitQueueDrained(out, errOut io.Writer, req model.QueuePauseRequest, what string, st *model.QueueStatus, timeout time.Duration) error {
	start := time.Now()
	last, zeros := -1, 0
	for {
		if st != nil {
			n, paused := queueScopeRunning(st, req)
			if !paused {
				return fmt.Errorf("%s is no longer paused (resumed, or the worker is gone)", what)
			}
			if n != last {
				fmt.Fprintf(out, "%s: %d running batch task(s)\n", what, n)
				last = n
			}
			if zeros++; n > 0 {
				zeros = 0
			}
			if zeros == 2 {
				fmt.Fprintf(out, "Drained: %s\n", what)
				return nil
			}
		}
		if timeout > 0 && time.Since(start)+queuePollInterval > timeout {
			return fmt.Errorf("%s not drained after %s; it stays paused", what, timeout)
		}
		time.Sleep(queuePollInterval)
		var err error
		if st, err = getQueueStatus(); err != nil {
			if code := httpStatus(err); code != 0 && code < http.StatusInternalServerError {
				return err
			}
			fmt.Fprintf(errOut, "queue status not read, trying again: %v\n", err)
			st, zeros = nil, 0
		}
	}
}

func printQueueStatus(out io.Writer, st *model.QueueStatus) {
	line := func(label, on, off string, sw model.QueueSwitch) {
		text := off
		if sw.Paused {
			text = on
		}
		fmt.Fprintf(out, "%-13s %s%s\n", label, text, queueChange(sw))
	}
	line("Server:", "PAUSED", "running", st.Server)
	line("Submissions:", "STOPPED", "accepted", st.Submissions)
	for _, g := range st.Groups {
		fmt.Fprintf(out, "Group %s: PAUSED, %d running%s\n", g.Group, g.Running, queueChange(g.QueueSwitch))
	}
	for _, w := range st.Workers {
		fmt.Fprintf(out, "Worker %s (%s, group %s, %s): PAUSED, %d running%s\n", w.ID, w.Name, w.Group, w.State, w.Running, queueChange(w.QueueSwitch))
	}
	fmt.Fprintf(out, "Running batch tasks: %d", st.Running.Total)
	if st.Running.OtherExecutors > 0 {
		fmt.Fprintf(out, " (and %d of other executors, which are not paused)", st.Running.OtherExecutors)
	}
	fmt.Fprintln(out)
}

// queueChange says who changed a switch last and when, "" for never.
func queueChange(sw model.QueueSwitch) string {
	if sw.ChangedAt == nil {
		return ""
	}
	return fmt.Sprintf(" (by %s, %s)", orDash(sw.ChangedBy), sw.ChangedAt.UTC().Format(time.RFC3339))
}
