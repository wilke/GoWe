package staging

import "testing"

func TestParseShockImageRef(t *testing.T) {
	const node = "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
	tests := []struct {
		ref      string
		wantHost string
		ok       bool
	}{
		{"shock://shock.example.org/node/" + node, "shock.example.org", true},
		{"shock://Shock.Example.ORG/node/" + node, "shock.example.org", true},
		{"shock://shock.example.org:443/node/" + node, "shock.example.org", true},
		{"shock://shock.example.org:7445/node/" + node, "shock.example.org:7445", true},
		{"shock://127.0.0.1:7445/node/" + node, "127.0.0.1:7445", true},
		{"shock://[::1]:7445/node/" + node, "[::1]:7445", true},

		{"SHOCK://shock.example.org/node/" + node, "", false},
		{"Shock://shock.example.org/node/" + node, "", false},
		{"shock://" + node, "", false},
		{"shock:///node/" + node, "", false},
		{"shock://node/" + node, "", false},
		{"shock://shock.example.org/node/" + node + "/", "", false},
		{"shock://shock.example.org/node/" + node + "?download", "", false},
		{"shock://shock.example.org/node/" + node + "#x", "", false},
		{"shock://user@shock.example.org/node/" + node, "", false},
		{"shock://user:pw@shock.example.org/node/" + node, "", false},
		{"shock://shock.example.org/node/0F6C8C1E-2D0A-4F3B-9C55-1A2B3C4D5E6F", "", false},
		{"shock://shock.example.org/node/not-a-uuid", "", false},
		{"shock://shock.example.org/x/node/" + node, "", false},
		{"shock://shock%2eexample.org/node/" + node, "", false},
		{"shock://shock.example.org/nodes/" + node, "", false},
		{"shock://shock.example.org:0/node/" + node, "", false},
		{"docker://alpine", "", false},
		{"alpine", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			host, id, err := ParseShockImageRef(tt.ref)
			if (err == nil) != tt.ok {
				t.Fatalf("ParseShockImageRef(%q) err = %v, want ok = %v", tt.ref, err, tt.ok)
			}
			if tt.ok && (host != tt.wantHost || id != node) {
				t.Errorf("got host %q node %q, want %q %q", host, id, tt.wantHost, node)
			}
		})
	}
}

func TestIsShockImageRef(t *testing.T) {
	for ref, want := range map[string]bool{
		"shock://h/node/x": true, "SHOCK://x": true, "Shock://": true,
		"shock:/x": false, "alpine": false, "docker://shock://x": false, "": false,
	} {
		if got := IsShockImageRef(ref); got != want {
			t.Errorf("IsShockImageRef(%q) = %v, want %v", ref, got, want)
		}
	}
}
