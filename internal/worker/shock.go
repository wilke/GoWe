package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Shock staging (shock://). A worker holds no Shock credential of its own:
// a task's Shock requests carry the credential that came with the task
// (StagerOverrides.StorageCredential, a service identity's own Shock secret,
// when present, else StagerOverrides.HTTPCredential; both attached by the
// scheduler); a task that
// uses Shock without one is refused (no anonymous Shock traffic). Requests
// go only to the hosts on --shock-host. Uploads happen only for a submission
// whose output_destination is shock://host.

// Values of the gowe_role attribute of an uploaded Shock node.
const (
	shockRoleOutput       = "output"
	shockRoleIntermediate = "intermediate"
)

// validateShockSettings refuses Shock settings that would send data or a
// credential where the operator did not allow it: --stage-out shock://
// (uploads without a task's credential), --shock-use-http with a host that
// is not a loopback IP address, and an --http-credentials entry for an
// allowed Shock host (a worker-wide Shock credential by another name).
func validateShockSettings(cfg Config) error {
	for _, mode := range []string{cfg.StageOut, cfg.Stager.StageOutMode} {
		if staging.IsShockLocation(mode) {
			return fmt.Errorf("--stage-out %s is refused: Shock uploads go only to a submission's output_destination (shock://host), with the submitter's credential; list the host with --shock-host instead", mode)
		}
	}
	sc := cfg.Stager.Shock
	if sc.UseHTTP {
		for _, h := range sc.Hosts {
			if !shockHostIsLoopback(h) {
				return fmt.Errorf("--shock-use-http is allowed only when every --shock-host entry is a loopback IP address (127.0.0.0/8, [::1]); %q is not: the task's credential would cross the network unencrypted", h)
			}
		}
	}
	for key := range cfg.Stager.HTTP.Credentials {
		for _, h := range sc.Hosts {
			if credentialKeyCoversHost(key, h) {
				return fmt.Errorf("--http-credentials entry %q covers the Shock host %q (--shock-host): a worker holds no Shock credential of its own; remove the entry", key, h)
			}
		}
	}
	return nil
}

// shockHostIsLoopback reports whether a --shock-host entry ("host" or
// "host:port") is a loopback IP address literal. A name, even "localhost",
// is not.
func shockHostIsLoopback(entry string) bool {
	host := entryHostname(entry)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// entryHostname returns the lower-cased host name of "host", "host:port",
// "[v6]" or "[v6]:port", without brackets.
func entryHostname(entry string) string {
	e := strings.ToLower(entry)
	if h, _, err := net.SplitHostPort(e); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(e, "["), "]")
}

// credentialKeyCoversHost reports whether an --http-credentials key (a host,
// host:port or "*.domain" pattern, see HTTPStager.lookupCredential) would
// apply to the Shock host entry, whatever the port.
func credentialKeyCoversHost(key, shockHost string) bool {
	name := entryHostname(shockHost)
	k := strings.ToLower(key)
	if strings.HasPrefix(k, "*.") {
		return strings.HasSuffix(name, k[1:])
	}
	return entryHostname(k) == name
}

// taskOutputDestination returns the task's output destination ("" = none).
func taskOutputDestination(task *model.Task) string {
	if task.RuntimeHints == nil {
		return ""
	}
	return task.RuntimeHints.OutputDestination
}

// hasShockDestination reports whether the task's outputs go to Shock.
func hasShockDestination(task *model.Task) bool {
	return staging.IsShockLocation(taskOutputDestination(task))
}

// shockRefusal returns why the task must fail before anything runs: a
// shock:// output destination or input this worker cannot serve (no Shock
// stager, a host not on --shock-host, a malformed location), a legacy task
// with a shock:// destination (it could only upload without the task's
// credential), a task that uses Shock and carries no credential (no
// anonymous Shock traffic), and a task carrying a storage credential whose
// host (StorageCredentialHost) is missing or not on --shock-host, or whose
// Shock destination or any Shock input names another host (the storage
// credential is bound to that one host; the per-task stager refuses any
// other host too, see stagerWithOverrides). nil when the task has nothing to
// do with Shock.
func (w *Worker) shockRefusal(task *model.Task) error {
	storageCred := taskStorageCredential(task.RuntimeHints)
	storageHost := taskStorageCredentialHost(task.RuntimeHints)
	if storageCred != "" {
		if storageHost == "" {
			return errors.New("the task carries a storage credential without the Shock host it is bound to (storage_host): it is never used")
		}
		if w.shock != nil && !w.shock.HostAllowed(storageHost) {
			return fmt.Errorf("the storage credential is bound to Shock host %q, which is not on this worker's --shock-host list", storageHost)
		}
	}
	// otherHost reports whether a Shock host the task names is not the one
	// its storage credential is bound to.
	otherHost := func(host string) bool {
		return storageCred != "" && w.shock != nil && !w.shock.SameHost(host, storageHost)
	}

	usesShock := false
	if dest := taskOutputDestination(task); staging.IsShockLocation(dest) {
		usesShock = true
		if !task.HasTool() {
			return fmt.Errorf("output_destination %s: a legacy _base_command task cannot upload to Shock", dest)
		}
		if !strings.HasPrefix(dest, "shock://") {
			return fmt.Errorf("output_destination %s: write the scheme in lower case (shock://)", dest)
		}
		host, err := staging.ShockDestinationHost(dest)
		if err != nil {
			return fmt.Errorf("output_destination: %w", err)
		}
		if w.shock == nil {
			return fmt.Errorf("output_destination %s needs Shock staging, which this worker does not have (start it with --shock-host %s)", dest, host)
		}
		if !w.shock.HostAllowed(host) {
			return fmt.Errorf("output_destination host %q is not on this worker's --shock-host list", host)
		}
		if otherHost(host) {
			return fmt.Errorf("output_destination host %q is not the Shock host %q the task's storage credential is bound to", host, storageHost)
		}
	}

	// A container image stored as a Shock node is fetched with the task's
	// credential: a Shock location like an input.
	if task.RuntimeHints != nil && task.RuntimeHints.Image != nil {
		usesShock = true
		host := task.RuntimeHints.Image.Host
		if w.shock == nil {
			return fmt.Errorf("container image on Shock host %q: this worker has no Shock staging (start it with --shock-host %s)", host, host)
		}
		if !w.shock.HostAllowed(host) {
			return fmt.Errorf("container image: Shock host %q is not on this worker's --shock-host list", host)
		}
		if otherHost(host) {
			return fmt.Errorf("container image: Shock host %q is not the Shock host %q the task's storage credential is bound to", host, storageHost)
		}
	}
	// So is each fetch dataset.
	for _, ds := range task.RuntimeHints.FetchDatasets() {
		usesShock = true
		if w.shock == nil {
			return fmt.Errorf("fetch dataset %q on Shock host %q: this worker has no Shock staging (start it with --shock-host %s)", ds.ID, ds.Host, ds.Host)
		}
		if !w.shock.HostAllowed(ds.Host) {
			return fmt.Errorf("fetch dataset %q: Shock host %q is not on this worker's --shock-host list", ds.ID, ds.Host)
		}
		if otherHost(ds.Host) {
			return fmt.Errorf("fetch dataset %q: Shock host %q is not the Shock host %q the task's storage credential is bound to", ds.ID, ds.Host, storageHost)
		}
	}

	var refusal error
	walkJobLocations(task.Job, func(loc string) {
		if refusal != nil || !staging.IsShockLocation(loc) {
			return
		}
		usesShock = true
		shown := loc // never a query in a message
		if i := strings.IndexAny(shown, "?#"); i >= 0 {
			shown = shown[:i]
		}
		if !strings.HasPrefix(loc, "shock://") {
			refusal = fmt.Errorf("input %s: write the scheme in lower case (shock://)", shown)
			return
		}
		if w.shock == nil {
			refusal = fmt.Errorf("input %s is a shock:// location, and this worker has no Shock staging (start it with --shock-host)", shown)
			return
		}
		host, _, err := staging.ParseShockLocation(loc, w.shock.DefaultHost())
		if err != nil {
			refusal = fmt.Errorf("input: %w", err)
			return
		}
		if !w.shock.HostAllowed(host) {
			refusal = fmt.Errorf("input %s: Shock host %q is not on this worker's --shock-host list", shown, host)
			return
		}
		if otherHost(host) {
			refusal = fmt.Errorf("input %s: Shock host %q is not the Shock host %q the task's storage credential is bound to", shown, host, storageHost)
		}
	})
	if refusal != nil {
		return refusal
	}
	if usesShock && taskShockToken(task.RuntimeHints) == "" {
		return errors.New("the task has a shock:// output destination, input, container image or fetch dataset but no credential: Shock is never used anonymously (the submission needs the submitter's token, or a service identity's storage_token)")
	}
	return nil
}

// shockCleanupTimeout bounds the deletion of the Shock nodes a failed
// attempt uploaded (all of them together).
const shockCleanupTimeout = 30 * time.Second

// deleteShockUploads deletes, best effort, the Shock nodes this attempt
// uploaded (their locations) when it does not end in SUCCESS, with the
// task's Shock credential (the one that uploaded them), bounded by
// shockCleanupTimeout (also after ctx ended). A failure is logged at WARN
// with the node id only.
func (w *Worker) deleteShockUploads(ctx context.Context, task *model.Task, locations []string) {
	token := taskShockToken(task.RuntimeHints)
	if w.shock == nil || len(locations) == 0 || token == "" {
		return
	}
	st := w.shock.WithToken(token)
	if cred := taskStorageCredential(task.RuntimeHints); cred != "" {
		st = w.shock.WithTokenForHost(cred, taskStorageCredentialHost(task.RuntimeHints))
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shockCleanupTimeout)
	defer cancel()
	for _, loc := range locations {
		host, nodeID, err := staging.ParseShockLocation(loc, w.shock.DefaultHost())
		if err != nil {
			continue
		}
		if err := st.DeleteNode(dctx, host, nodeID, staging.StageOptions{}); err != nil {
			w.logger.Warn("could not delete a Shock node uploaded by a failed attempt", "task_id", task.ID, "node_id", nodeID)
			continue
		}
		w.logger.Info("deleted a Shock node uploaded by a failed attempt", "task_id", task.ID, "node_id", nodeID)
	}
}

// walkJobLocations calls fn with every "location" and "path" string of the
// File and Directory objects in v (records, arrays, listings and
// secondaryFiles included).
func walkJobLocations(v any, fn func(string)) {
	switch val := v.(type) {
	case map[string]any:
		if class, _ := val["class"].(string); class == "File" || class == "Directory" {
			for _, key := range []string{"location", "path"} {
				if s, ok := val[key].(string); ok && s != "" {
					fn(s)
				}
			}
		}
		for _, item := range val {
			walkJobLocations(item, fn)
		}
	case []any:
		for _, item := range val {
			walkJobLocations(item, fn)
		}
	}
}

// addShockUploadMetadata adds to meta what a Shock upload of the task's
// output records: the node attributes submission_id, step_id and gowe_role
// (task_id and relpath come from the stager), and the node expiration of an
// intermediate output (RuntimeHints.OutputExpiration, set by the scheduler).
func addShockUploadMetadata(task *model.Task, meta map[string]string) {
	role := shockRoleOutput
	if task.RuntimeHints != nil && task.RuntimeHints.OutputExpiration != "" {
		role = shockRoleIntermediate
		meta[staging.ShockExpirationKey] = task.RuntimeHints.OutputExpiration
	}
	meta["submission_id"] = task.SubmissionID
	meta["step_id"] = task.StepID
	meta["gowe_role"] = role
}
