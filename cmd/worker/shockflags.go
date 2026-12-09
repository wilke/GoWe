package main

import (
	"errors"
	"fmt"
	"strings"
)

// shockTokenEnv names the environment variable that is REFUSED: a worker
// holds no Shock credential of its own. Shock staging uses only the
// credential that comes with each task (attached by the scheduler), sent only
// to the hosts on --shock-host.
const shockTokenEnv = "SHOCK_TOKEN"

const shockTokenReason = "a worker holds no Shock credential of its own; Shock staging uses the credential that comes with each task, sent only to the hosts on --shock-host"

// checkNoShockToken refuses every way of giving the worker a Shock
// credential: any use of --shock-token (argvSet, even with an empty value),
// a non-empty SHOCK_TOKEN in the environment, and SHOCK_TOKEN in --env /
// --env-file (envVars) or --secret / --secret-file (secrets), which would
// also put it into every tool. getenv is injected for testing.
func checkNoShockToken(argvSet bool, getenv func(string) string, envVars, secrets map[string]string) error {
	if argvSet {
		return errors.New("--shock-token is refused: " + shockTokenReason)
	}
	if strings.TrimSpace(getenv(shockTokenEnv)) != "" {
		return errors.New(shockTokenEnv + " must not be set: " + shockTokenReason + "; unset it")
	}
	if _, ok := envVars[shockTokenEnv]; ok {
		return errors.New(shockTokenEnv + " must not be set via --env/--env-file: " + shockTokenReason)
	}
	if _, ok := secrets[shockTokenEnv]; ok {
		return errors.New(shockTokenEnv + " must not be set via --secret/--secret-file: " + shockTokenReason)
	}
	return nil
}

// checkShockInsecure refuses --insecure with a --shock-host entry that is not
// a loopback IP address, and with a loopback entry without --shock-use-http
// (useHTTP): with TLS verification off the Shock client never sends the
// task's credential over https, so every task using such a host would fail.
func checkShockInsecure(hosts []string, insecure, useHTTP bool) error {
	if !insecure {
		return nil
	}
	for _, h := range hosts {
		if !stagingTokenHostIsLoopback(h) {
			return fmt.Errorf("--insecure cannot be combined with --shock-host entry %q: with TLS verification off the task's credential is never sent to Shock over https; drop --insecure, or list loopback IP addresses only", h)
		}
		if !useHTTP {
			return fmt.Errorf("--insecure with the loopback --shock-host entry %q needs --shock-use-http: without it Shock is reached over https with TLS verification off, where the task's credential is never sent; add --shock-use-http or drop --insecure", h)
		}
	}
	return nil
}

// shockLoopbackHTTPWarning is logged at WARN at start for each loopback
// --shock-host entry used with --shock-use-http.
const shockLoopbackHTTPWarning = "--shock-host lists a loopback address used with --shock-use-http: plain http to a loopback port has no server authentication, any local process (a tool included) that binds the port receives users' tokens"

// shockLoopbackHTTPHosts returns the --shock-host entries that get
// shockLoopbackHTTPWarning: every loopback entry when useHTTP is set.
func shockLoopbackHTTPHosts(hosts []string, useHTTP bool) []string {
	if !useHTTP {
		return nil
	}
	var out []string
	for _, h := range hosts {
		if stagingTokenHostIsLoopback(h) {
			out = append(out, h)
		}
	}
	return out
}

// parseShockHosts checks the --shock-host entries (same form as
// --staging-token-http-hosts: "host" or "host:port", ASCII names or
// bracketed IPv6) and returns them lower-cased, in order (the first is the
// default host).
func parseShockHosts(entries []string) ([]string, error) {
	hosts := make([]string, 0, len(entries))
	for _, e := range entries {
		if err := checkStagingTokenHTTPHost(e); err != nil {
			return nil, fmt.Errorf("--shock-host: %w", err)
		}
		hosts = append(hosts, strings.ToLower(e))
	}
	return hosts, nil
}
