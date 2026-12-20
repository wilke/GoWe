package runtimearg

import (
	"strings"
	"testing"
)

func TestMountAndBindValue(t *testing.T) {
	tests := []struct {
		p           string
		mount, bind bool // accepted
	}{
		{"/opt/x", true, true},
		{"/opt/a:b", true, false},
		{"/opt/x,source=/etc", false, false},
		{`/opt/"x`, false, false},
		{"/opt/x\ny", false, false},
		{"/opt/x\ry", false, false},
		{"/opt/x\x00", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.p, func(t *testing.T) {
			if got := MountValue(tt.p) == nil; got != tt.mount {
				t.Errorf("MountValue(%q) accepted = %v, want %v", tt.p, got, tt.mount)
			}
			if got := BindValue(tt.p) == nil; got != tt.bind {
				t.Errorf("BindValue(%q) accepted = %v, want %v", tt.p, got, tt.bind)
			}
		})
	}
}

func TestImage(t *testing.T) {
	for ref, ok := range map[string]bool{
		"alpine": true, "/x/y.sif": true, "docker://a": false, "shock://h/node/x": false, "SHOCK://h": false, "a/b://c": false, "docker.io/library/debian:stable-slim": true,
		"ubuntu@sha256:0123abcd": true, "gpu/predict.sif": true,
		"": false, "--privileged": false, "-v": false,
		"alpine --privileged": false, "alpine\t-v": false, "alpine\n": false, "a\x00b": false, "a\x7fb": false, "a\u00a0b": false,
		"../x.sif": false, "a/../../x.sif": false, "a/../x.sif": true, "/a/../x.sif": true,
	} {
		if got := Image(ref) == nil; got != ok {
			t.Errorf("Image(%q) accepted = %v, want %v", ref, got, ok)
		}
	}
}

func TestApptainerEnvErrorNamesOnlyTheVariable(t *testing.T) {
	for _, kv := range []string{`TOKEN="s3cret-value"`, "TOKEN=s3cret-value\x00"} {
		_, err := ApptainerEnv(kv)
		if err == nil {
			t.Fatalf("ApptainerEnv(%q): expected an error", kv)
		}
		if strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "TOKEN") {
			t.Errorf("error %q must name the variable and not its value", err)
		}
	}
}

func TestApptainerEnv(t *testing.T) {
	tests := []struct {
		kv, want string
		ok       bool
	}{
		{"A=1", "A=1", true},
		{"A=a,b", "A=a,b", true},
		{"A=x\"y", "A=x\"y", true},
		{"A=k=v", "A=k=v", true},
		{"A=k=v,B=2", `"A=k=v,B=2"`, true},
		{`A=k=v"q`, `"A=k=v""q"`, true},
		{"A=k=v\nn", "\"A=k=v\nn\"", true},
		{`A="quoted"`, "", false},
		{"A=\x00", "", false},
	}
	for _, tt := range tests {
		got, err := ApptainerEnv(tt.kv)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("ApptainerEnv(%q) = %q, %v; want %q, ok %v", tt.kv, got, err, tt.want, tt.ok)
		}
	}
}
