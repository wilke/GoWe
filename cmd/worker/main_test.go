package main

import (
	"flag"
	"reflect"
	"strings"
	"testing"
)

func TestParseStagingTokenHTTPHosts(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		want    []string
		wantErr bool
	}{
		{"none", nil, []string{}, false},
		{"host", []string{"data.example.org"}, []string{"data.example.org"}, false},
		{"host and port", []string{"data.example.org:8443"}, []string{"data.example.org:8443"}, false},
		{"lower-cased", []string{"Data.Example.ORG"}, []string{"data.example.org"}, false},
		{"ipv4 with port", []string{"127.0.0.1:9000"}, []string{"127.0.0.1:9000"}, false},
		{"ipv6 in brackets", []string{"[::1]"}, []string{"[::1]"}, false},
		{"ipv6 in brackets with port", []string{"[::1]:9000"}, []string{"[::1]:9000"}, false},
		{"several", []string{"a.example.org", "b.example.org:443"}, []string{"a.example.org", "b.example.org:443"}, false},
		{"host with hyphen and digits", []string{"a-1.example.org:8443"}, []string{"a-1.example.org:8443"}, false},
		{"ipv4-mapped ipv6 in brackets", []string{"[::ffff:127.0.0.1]:9000"}, []string{"[::ffff:127.0.0.1]:9000"}, false},
		{"punycode name", []string{"xn--fles-6xa.example.org"}, []string{"xn--fles-6xa.example.org"}, false},
		{"localhost (a name, accepted)", []string{"localhost:9000"}, []string{"localhost:9000"}, false},

		{"empty", []string{""}, nil, true},
		{"empty among others", []string{"a.example.org", ""}, nil, true},
		{"scheme", []string{"https://data.example.org"}, nil, true},
		{"scheme without slashes", []string{"https:"}, nil, true},
		{"path", []string{"data.example.org/files"}, nil, true},
		{"user info", []string{"user@data.example.org"}, nil, true},
		{"space inside", []string{"data example.org"}, nil, true},
		{"leading space", []string{" data.example.org"}, nil, true},
		{"tab", []string{"data.example.org\t"}, nil, true},
		{"wildcard", []string{"*.example.org"}, nil, true},
		{"empty port", []string{"data.example.org:"}, nil, true},
		{"port not a number", []string{"data.example.org:https"}, nil, true},
		{"port with sign", []string{"data.example.org:+443"}, nil, true},
		{"port zero", []string{"data.example.org:0"}, nil, true},
		{"port too large", []string{"data.example.org:65536"}, nil, true},
		{"missing host", []string{":443"}, nil, true},
		{"ipv6 without brackets", []string{"::1"}, nil, true},
		{"not an address in brackets", []string{"[data.example.org]"}, nil, true},
		{"name in brackets with port", []string{"[a.example.org]:443"}, nil, true},
		{"ipv4 in brackets", []string{"[127.0.0.1]"}, nil, true},
		{"ipv4 in brackets with port", []string{"[127.0.0.1]:9000"}, nil, true},
		{"ipv6 with zone", []string{"[fe80::1%25eth0]"}, nil, true},
		{"unclosed bracket", []string{"[::1"}, nil, true},
		{"text after brackets", []string{"[::1]x"}, nil, true},
		{"ipv6 empty port", []string{"[::1]:"}, nil, true},
		{"port with leading zero", []string{"host:0443"}, nil, true},
		{"ipv6 port with leading zero", []string{"[::1]:09000"}, nil, true},
		{"trailing dot", []string{"host."}, nil, true},
		{"leading dot", []string{".host"}, nil, true},
		{"leading hyphen", []string{"-host"}, nil, true},
		{"trailing hyphen", []string{"host-"}, nil, true},
		{"empty label", []string{"a..b"}, nil, true},
		{"question mark", []string{"host?x"}, nil, true},
		{"hash", []string{"host#x"}, nil, true},
		{"percent", []string{"f%C4%B0les.example.org"}, nil, true},
		{"backslash", []string{`host\x`}, nil, true},
		{"asterisk inside", []string{"a*b.example.org"}, nil, true},
		{"space before port", []string{"host :443"}, nil, true},
		{"non-ascii (U+0130)", []string{"fİles.example.org"}, nil, true},
		{"non-ascii (Kelvin sign)", []string{"Key.example.org"}, nil, true},
		{"underscore", []string{"a_b.example.org"}, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStagingTokenHTTPHosts(tc.entries)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseStagingTokenHTTPHosts(%q) = %q, want an error", tc.entries, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStagingTokenHTTPHosts(%q): %v", tc.entries, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseStagingTokenHTTPHosts(%q) = %q, want %q", tc.entries, got, tc.want)
			}
		})
	}
}

// Loopback means an IP literal; "localhost" is a name.
func TestStagingTokenHostIsLoopback(t *testing.T) {
	tests := []struct {
		entry string
		want  bool
	}{
		{"127.0.0.1", true},
		{"127.0.0.1:9000", true},
		{"127.1.2.3:9000", true},
		{"[::1]", true},
		{"[::1]:9000", true},
		{"[::ffff:127.0.0.1]:9000", true},
		{"localhost", false},
		{"localhost:9000", false},
		{"data.example.org", false},
		{"10.0.0.1:9000", false},
		{"[::2]:9000", false},
	}
	for _, tc := range tests {
		if got := stagingTokenHostIsLoopback(tc.entry); got != tc.want {
			t.Errorf("stagingTokenHostIsLoopback(%q) = %v, want %v", tc.entry, got, tc.want)
		}
	}
}

// --insecure with a non-loopback entry is refused; the error names both
// flags.
func TestCheckStagingTokenInsecure(t *testing.T) {
	tests := []struct {
		name     string
		hosts    []string
		insecure bool
		wantErr  bool
	}{
		{"no --insecure", []string{"data.example.org"}, false, false},
		{"--insecure, no hosts", nil, true, false},
		{"--insecure, loopback entries only", []string{"127.0.0.1:9000", "[::1]:9000"}, true, false},
		{"--insecure, a host name", []string{"data.example.org"}, true, true},
		{"--insecure, localhost", []string{"localhost:9000"}, true, true},
		{"--insecure, loopback and a host name", []string{"127.0.0.1:9000", "data.example.org"}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStagingTokenInsecure(tc.hosts, tc.insecure)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("checkStagingTokenInsecure(%q, %v): %v", tc.hosts, tc.insecure, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkStagingTokenInsecure(%q, %v) = nil, want an error", tc.hosts, tc.insecure)
			}
			for _, name := range []string{"--insecure", "--staging-token-http-hosts"} {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %s", err, name)
				}
			}
		})
	}
}

// The flag is repeatable and comma-separated, and keeps empty entries so
// that they are refused rather than dropped.
func TestStagingTokenHTTPHostsFlag(t *testing.T) {
	var got []string
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.Var(&rawListFlag{values: &got}, "staging-token-http-hosts", "")
	if err := fs.Parse([]string{
		"--staging-token-http-hosts", "a.example.org,b.example.org:8443",
		"--staging-token-http-hosts=c.example.org",
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"a.example.org", "b.example.org:8443", "c.example.org"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("values = %q, want %q", got, want)
	}

	var withEmpty []string
	fs = flag.NewFlagSet("test", flag.ContinueOnError)
	fs.Var(&rawListFlag{values: &withEmpty}, "staging-token-http-hosts", "")
	if err := fs.Parse([]string{"--staging-token-http-hosts", "a.example.org,,b.example.org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := parseStagingTokenHTTPHosts(withEmpty); err == nil {
		t.Fatalf("entries %q accepted, want an error for the empty entry", withEmpty)
	}
}
