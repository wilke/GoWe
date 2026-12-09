package main

import (
	"strings"
	"testing"
)

func TestCheckNoShockToken(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == shockTokenEnv {
				return v
			}
			return ""
		}
	}
	tests := []struct {
		name    string
		argv    bool
		envVal  string
		envVars map[string]string
		secrets map[string]string
		wantErr string // "" = accepted
	}{
		{name: "nothing set", envVars: map[string]string{"OTHER": "x"}},
		{name: "--shock-token on argv", argv: true, wantErr: "--shock-token is refused"},
		{name: "SHOCK_TOKEN in the environment", envVal: "tok", wantErr: "SHOCK_TOKEN must not be set"},
		{name: "SHOCK_TOKEN empty in the environment", envVal: "  "},
		{name: "SHOCK_TOKEN in --env", envVars: map[string]string{"SHOCK_TOKEN": ""}, wantErr: "--env/--env-file"},
		{name: "SHOCK_TOKEN in --secret", secrets: map[string]string{"SHOCK_TOKEN": "tok"}, wantErr: "--secret/--secret-file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkNoShockToken(tt.argv, env(tt.envVal), tt.envVars, tt.secrets)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "tok\"") {
				t.Errorf("error repeats the value: %v", err)
			}
		})
	}
}

func TestCheckShockInsecure(t *testing.T) {
	tests := []struct {
		name     string
		hosts    []string
		insecure bool
		useHTTP  bool
		wantErr  bool
	}{
		{name: "no --insecure", hosts: []string{"shock.example.org"}},
		{name: "no --insecure, loopback over https", hosts: []string{"127.0.0.1:7445"}},
		{name: "--insecure, no Shock hosts", insecure: true},
		{name: "--insecure with loopback IPs and --shock-use-http", hosts: []string{"127.0.0.1:7445", "[::1]:7445"}, insecure: true, useHTTP: true},
		{name: "--insecure with a loopback IP without --shock-use-http", hosts: []string{"127.0.0.1:7445"}, insecure: true, wantErr: true},
		{name: "--insecure with a name", hosts: []string{"127.0.0.1:7445", "shock.example.org"}, insecure: true, useHTTP: true, wantErr: true},
		{name: "--insecure with localhost", hosts: []string{"localhost:7445"}, insecure: true, wantErr: true},
		{name: "--insecure with a routable IP", hosts: []string{"10.0.0.5:7445"}, insecure: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkShockInsecure(tt.hosts, tt.insecure, tt.useHTTP)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "--insecure") || !strings.Contains(err.Error(), "--shock-host") {
				t.Fatalf("err = %v, want a refusal naming --insecure and --shock-host", err)
			}
		})
	}
	if err := checkShockInsecure([]string{"127.0.0.1:7445"}, true, false); err == nil || !strings.Contains(err.Error(), "--shock-use-http") {
		t.Errorf("loopback without --shock-use-http: err = %v, want it to name --shock-use-http", err)
	}
}

func TestShockLoopbackHTTPHosts(t *testing.T) {
	hosts := []string{"127.0.0.1:7445", "[::1]:7445", "shock.example.org", "localhost:7445"}
	if got := shockLoopbackHTTPHosts(hosts, false); len(got) != 0 {
		t.Errorf("https: warned for %v", got)
	}
	got := shockLoopbackHTTPHosts(hosts, true)
	if strings.Join(got, ",") != "127.0.0.1:7445,[::1]:7445" {
		t.Errorf("--shock-use-http: warned for %v, want the loopback IP entries", got)
	}
	for _, want := range []string{"any local process", "tool", "tokens"} {
		if !strings.Contains(shockLoopbackHTTPWarning, want) {
			t.Errorf("warning %q lacks %q", shockLoopbackHTTPWarning, want)
		}
	}
}

func TestParseShockHosts(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{
		{name: "none", in: nil, want: []string{}},
		{name: "lower-cased, order kept", in: []string{"Shock.Example.org", "127.0.0.1:7445"}, want: []string{"shock.example.org", "127.0.0.1:7445"}},
		{name: "IPv6", in: []string{"[::1]:7445"}, want: []string{"[::1]:7445"}},
		{name: "scheme refused", in: []string{"https://shock.example.org"}, wantErr: true},
		{name: "path refused", in: []string{"shock.example.org/node"}, wantErr: true},
		{name: "empty entry refused", in: []string{""}, wantErr: true},
		{name: "wildcard refused", in: []string{"*.example.org"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseShockHosts(tt.in)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "--shock-host") {
					t.Fatalf("err = %v, want an error naming --shock-host", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") || len(got) != len(tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
