package groupacl

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A service identity (<name>@service.gowe) can be a user of a group but never
// its manager: refused on write (naming the entry), ignored with one WARN
// when a stored rule holds one (the rule's other fields still apply, start-up
// does not fail), and never a manager for IsManager / ManagedGroups.
func TestServiceIdentityNeverManager(t *testing.T) {
	ctx := context.Background()
	const svc = "model-router@service.gowe"
	const other = "other@service.gowe"

	t.Run("write refused, naming the entry", func(t *testing.T) {
		for _, name := range []string{svc, "Router@Service.GOWE"} {
			_, err := ValidateManagers([]string{"mgr", name})
			if err == nil || !strings.Contains(err.Error(), `"`+name+`"`) || !strings.Contains(err.Error(), "cannot be a worker group manager") {
				t.Errorf("ValidateManagers(%q) = %v, want the refusal naming it", name, err)
			}
		}
		if got, err := ValidateManagers([]string{"mgr"}); err != nil || !reflect.DeepEqual(got, []string{"mgr"}) {
			t.Errorf("ValidateManagers(mgr) = %v, %v", got, err)
		}
		// In users it stays allowed.
		if got, err := ValidateUsers([]string{svc}); err != nil || !reflect.DeepEqual(got, []string{svc}) {
			t.Errorf("ValidateUsers(%q) = %v, %v; want it allowed", svc, got, err)
		}
	})

	t.Run("stored entry ignored with one WARN", func(t *testing.T) {
		var logs bytes.Buffer
		p := New().WithAdmins(adminsOf("root"))
		p.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		gpu := gpm("gpu", []string{svc, "mgr"}, "alice", svc)
		gpu.Admins = true
		cpu := gpm("cpu", []string{other})
		if err := p.Reload(ctx, &memSource{defaultDeny: "true", rules: []*model.WorkerGroupPolicy{gpu, cpu}}); err != nil {
			t.Fatalf("Reload must not fail for a service manager: %v", err)
		}
		for _, c := range []struct {
			user, group string
			manager     bool
			allowed     bool
		}{
			// svc is a user of gpu, not its manager; admins: true still
			// applies; other, only listed as a manager of cpu, gets nothing.
			{svc, "gpu", false, true},
			{"mgr", "gpu", true, true},
			{"alice", "gpu", false, true},
			{"root", "gpu", false, true},
			{other, "cpu", false, false},
			{"mallory", "gpu", false, false},
		} {
			if got := p.IsManager(c.user, c.group); got != c.manager {
				t.Errorf("IsManager(%q, %q) = %v, want %v", c.user, c.group, got, c.manager)
			}
			if got := p.Allowed(c.user, c.group); got != c.allowed {
				t.Errorf("Allowed(%q, %q) = %v, want %v", c.user, c.group, got, c.allowed)
			}
		}
		if got := p.ManagedGroups(svc); got != nil {
			t.Errorf("ManagedGroups(%q) = %v, want nil", svc, got)
		}
		if got := p.ManagedGroups(other); got != nil {
			t.Errorf("ManagedGroups(%q) = %v, want nil", other, got)
		}
		out := logs.String()
		if n := strings.Count(out, "level=WARN"); n != 1 {
			t.Errorf("%d WARN lines, want 1:\n%s", n, out)
		}
		for _, want := range []string{"gpu: " + svc, "cpu: " + other} {
			if !strings.Contains(out, want) {
				t.Errorf("the WARN does not name %q:\n%s", want, out)
			}
		}

		// No WARN when nothing is ignored.
		logs.Reset()
		if err := p.Reload(ctx, &memSource{rules: testRules}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(logs.String(), "level=WARN") {
			t.Errorf("WARN without a service manager:\n%s", logs.String())
		}
	})

	t.Run("on the default group: ignored, not an error", func(t *testing.T) {
		p := New()
		p.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
		if err := p.Reload(ctx, &memSource{rules: []*model.WorkerGroupPolicy{gpm("default", []string{svc}, "alice")}}); err != nil {
			t.Errorf("Reload = %v, want nil (the only manager is ignored)", err)
		}
		if !p.Allowed("alice", "default") || p.IsManager(svc, "default") {
			t.Error("the default rule's users must apply and the service must not manage it")
		}
	})

	t.Run("a never-loaded or nil policy has no service manager", func(t *testing.T) {
		var nilPolicy *Policy
		if nilPolicy.IsManager(svc, "gpu") || New().IsManager(svc, "gpu") {
			t.Error("IsManager is true for a service identity")
		}
	})
}

// A service identity may use only a group whose rule lists it in users:
// never without rules (nil policy, never reloaded, no rules stored), never an
// unlisted group (the default group included, default-deny on or off), never
// as an admin of a group with admins: true. Humans and anonymous are
// unchanged. Check and DeniedReason name the rule and the group.
func TestServiceIdentityOnlyListedGroups(t *testing.T) {
	ctx := context.Background()
	const svc = "model-router@service.gowe"
	// The admin lookup claims svc too: it must not matter.
	isAdmin := func(u string) bool { return u == "root" || u == svc }
	load := func(src *memSource) func(t *testing.T) *Policy {
		return func(t *testing.T) *Policy {
			t.Helper()
			p := New().WithAdmins(isAdmin)
			if err := p.Reload(ctx, src); err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	none := func(*testing.T) *Policy { return nil }
	never := func(*testing.T) *Policy { return New().WithAdmins(isAdmin) }
	empty := &memSource{}
	listed := &memSource{rules: []*model.WorkerGroupPolicy{gp("llm", false, svc), gp("gpu", true, "alice")}}
	listedDeny := &memSource{defaultDeny: "true", rules: listed.rules}
	listedDefault := &memSource{rules: []*model.WorkerGroupPolicy{gp("default", false, svc)}}

	tests := []struct {
		name   string
		policy func(t *testing.T) *Policy
		user   string
		group  string
		want   bool
	}{
		{"nil policy: service denied", none, svc, "llm", false},
		{"nil policy: human allowed", none, "mallory", "llm", true},
		{"never reloaded: service denied", never, svc, "default", false},
		{"no rules: service denied in default", load(empty), svc, "default", false},
		{"no rules: service denied in a named group", load(empty), svc, "llm", false},
		{"no rules: human allowed", load(empty), "mallory", "llm", true},
		{"no rules: anonymous allowed", load(empty), "anonymous", "default", true},
		{"listed group: service allowed", load(listed), svc, "llm", true},
		{"unlisted group: service denied", load(listed), svc, "esmfold", false},
		{"unlisted group: human allowed", load(listed), "mallory", "esmfold", true},
		{"unlisted default group: service denied", load(listed), svc, "", false},
		{"unlisted default group: human allowed", load(listed), "mallory", "", true},
		{"admins: true, not listed: service denied", load(listed), svc, "gpu", false},
		{"admins: true: human admin allowed", load(listed), "root", "gpu", true},
		{"listed default group: service allowed", load(listedDefault), svc, "", true},
		{"default-deny, unlisted group: service denied", load(listedDeny), svc, "esmfold", false},
		{"default-deny, listed group: service allowed", load(listedDeny), svc, "llm", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.policy(t)
			if got := p.Allowed(tt.user, tt.group); got != tt.want {
				t.Errorf("Allowed(%q, %q) = %v, want %v", tt.user, tt.group, got, tt.want)
			}
			err := p.Check(tt.user, []string{tt.group})
			if (err == nil) != tt.want {
				t.Errorf("Check(%q, [%q]) = %v, want allowed %v", tt.user, tt.group, err, tt.want)
			}
			if err != nil && model.IsServiceUsername(tt.user) {
				want := DeniedReason(tt.user, tt.group)
				if err.Error() != want || !strings.Contains(want, "a service identity can use only worker groups whose rule lists it") ||
					!strings.Contains(want, `"`+normalizeGroup(tt.group)+`"`) {
					t.Errorf("Check error = %q, DeniedReason = %q; want the service identity's text naming the group", err, want)
				}
			}
		})
	}
}
