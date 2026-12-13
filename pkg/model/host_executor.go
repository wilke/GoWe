package model

// IsServerHostExecutor reports whether executor type t runs a task on the
// server host, as a process of the server account (local, container,
// apptainer, ...). Only worker (remote workers), bvbrc (the BV-BRC service)
// and subworkflow (a scheduler-internal proxy, never executed) do not. An
// unknown type counts as a server host executor (fail closed).
func IsServerHostExecutor(t ExecutorType) bool {
	switch t {
	case ExecutorTypeWorker, ExecutorTypeBVBRC, ExecutorTypeSubworkflow:
		return false
	}
	return true
}

// HostExecutorDenied is the reason a submitter is refused a server host
// executor (IsServerHostExecutor): at submission (403), at dispatch (the
// step fails, no task) and when a failed task would be queued again. Only
// server admins may use one, and the anonymous user for the types
// --anonymous-executors lists when anonymous access is enabled.
const HostExecutorDenied = "only server admins may run steps on the server host (executors other than worker and bvbrc); route the step to a worker (gowe:Execution.executor: worker)"
