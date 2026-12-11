package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestServiceReason(t *testing.T) {
	long := strings.Repeat("é", 400)
	code := func(n int) *int { return &n }
	// The shapes below are the messages the worker (internal/worker/
	// service.go, serviceadopt.go) and the server (store.ServiceMissingStderr,
	// store.ForceReleasedStderr, server.ServiceStoppedWithoutCancel) write.
	tests := []struct {
		name, detail, stderr string
		exitCode             *int
		secrets              []string
		want                 string
	}{
		{"detail wins", " health check failed ", "boom", code(1), nil, "health check failed"},
		{"nothing", "", "\n\n", nil, nil, ""},
		{"exited: last line of the log tail", "",
			"INFO starting vLLM 0.6\nINFO loading weights\nRuntimeError: CUDA out of memory\n\n", code(1), nil,
			"exit code 1: RuntimeError: CUDA out of memory"},
		{"exited: tail starting with the truncation marker", "",
			"... [truncated] ...\nment of a cut line\nTraceback (most recent call last):\nValueError: bad config\n", code(2), nil,
			"exit code 2: ValueError: bad config"},
		{"exited: only the marker and a fragment", "", "... [truncated] ...\nfragment", code(3), nil,
			"exit code 3: fragment"},
		{"exited: nothing on stderr", "", "service exited with code 137 and wrote nothing to stderr", code(137), nil,
			"service exited with code 137 and wrote nothing to stderr"},
		{"exit code 0 gets no prefix", "", "bye", code(0), nil, "bye"},
		{"start timeout with tail", "",
			"service did not become ready within 600 s (last health check: connection refused)\nservice stderr (tail):\nINFO loading\nINFO still loading\n",
			code(-1), nil, "service did not become ready within 600 s (last health check: connection refused): INFO still loading"},
		{"start timeout without tail", "", "service did not become ready within 600 s", code(143), nil,
			"exit code 143: service did not become ready within 600 s"},
		{"foreign listener with truncated tail", "",
			"another process holds port 20001\nservice stderr (tail):\n... [truncated] ...\nxx\nlistening on 0.0.0.0:20001\n", code(143), nil,
			"exit code 143: another process holds port 20001: listening on 0.0.0.0:20001"},
		{"adopted service: log path", "",
			"exit code unknown: the service was adopted after a worker restart\nservice stderr log on the worker host: /work/task_1/stderr.log",
			code(-1), nil, "exit code unknown: the service was adopted after a worker restart"},
		{"worker shutdown", "", "worker shut down; service stopped; SIGKILL was needed after the grace period", code(137), nil,
			"exit code 137: worker shut down; service stopped; SIGKILL was needed after the grace period"},
		{"stopped on request", "", "service stopped on request", code(0), nil, "service stopped on request"},
		{"stopped without a cancel (server line appended)", "", "model server exited\nservice stopped by its worker without a cancel", code(1), nil,
			"exit code 1: service stopped by its worker without a cancel"},
		{"missing from heartbeat", "", "service is no longer running on its worker (not in the worker's heartbeat)", nil, nil,
			"service is no longer running on its worker (not in the worker's heartbeat)"},
		{"force-released", "",
			"force-released by admin: the worker did not confirm that the service stopped; its process and GPUs may still be in use; the worker will be told to stop it on its next heartbeat",
			nil, nil,
			"force-released by admin: the worker did not confirm that the service stopped; its process and GPUs may still be in use; the worker will be told to stop it on its next heartbeat"},
		{"masked", "", "token abcdefgh1234 used", nil, []string{"abcdefgh1234"}, "token [REDACTED] used"},
		{"short value not masked", "", "pw abc used", nil, []string{"abc"}, "pw abc used"},
		{"control characters", "a\tb‮c", "", nil, nil, "a b c"},
		{"cut", long, "", nil, nil, strings.Repeat("é", MaxServiceReasonRunes-3) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceReason(tt.detail, tt.stderr, tt.exitCode, tt.secrets)
			if got != tt.want {
				t.Errorf("ServiceReason = %q, want %q", got, tt.want)
			}
			if utf8.RuneCountInString(got) > MaxServiceReasonRunes {
				t.Errorf("reason longer than %d runes", MaxServiceReasonRunes)
			}
		})
	}
}

func TestServiceURL(t *testing.T) {
	tests := []struct {
		scheme, host string
		port         int
		want         string
	}{
		{"https", "node1", 443, "https://node1:443"},
		{"", "node1", 8000, "http://node1:8000"},
		{"http", "2001:db8::1", 8000, "http://[2001:db8::1]:8000"},
		{"http", "", 8000, ""},
		{"http", "node1", 0, ""},
	}
	for _, tt := range tests {
		if got := ServiceURL(tt.scheme, tt.host, tt.port); got != tt.want {
			t.Errorf("ServiceURL(%q, %q, %d) = %q, want %q", tt.scheme, tt.host, tt.port, got, tt.want)
		}
	}
}

func TestRuntimeHintsSecretValues(t *testing.T) {
	h := &RuntimeHints{
		Secrets: map[string]string{"A": "secret-a-value"},
		StagerOverrides: &StagerOverrides{
			HTTPCredential:    &HTTPCredential{Token: "tok", Password: "pw", HeaderValue: "hv"},
			StorageCredential: "storage",
		},
	}
	got := strings.Join(h.SecretValues(), ",")
	if got != "secret-a-value,tok,pw,hv,storage" {
		t.Errorf("SecretValues = %q", got)
	}
	if (*RuntimeHints)(nil).SecretValues() != nil {
		t.Error("nil hints must give nil")
	}
	// Exactly what ScrubSecrets removes.
	h.ScrubSecrets()
	if v := h.SecretValues(); len(v) != 0 {
		t.Errorf("after ScrubSecrets: %v", v)
	}
}
