package model

import (
	"slices"
	"strings"
	"testing"
)

func TestValidateLabel(t *testing.T) {
	long := strings.Repeat("a", 63)
	tests := []struct {
		label string
		ok    bool
	}{
		{"role=loader", true},
		{"zone=us-east.1_a", true},
		{"0=0", true},
		{long + "=" + long, true},
		{long + "a=v", false},
		{"role", false},
		{"=v", false},
		{"k=", false},
		{"Role=a", false},
		{"role=A", false},
		{"-role=a", false},
		{"role=-a", false},
		{"ro le=a", false},
		{"role=a=b", false},
		{"role=a,b", false},
		{"host=x", false},
		{"gowe=x", false},
		{"gowe.queue=x", false},
		{"hosts=x", true},
		{"xgowe=x", true},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			if err := ValidateLabel(tt.label); (err == nil) != tt.ok {
				t.Errorf("ValidateLabel(%q) = %v, want ok=%v", tt.label, err, tt.ok)
			}
		})
	}
}

func TestCanonicalLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels []string
		want   string
		ok     bool
	}{
		{"none", nil, "", true},
		{"empty", []string{}, "", true},
		{"sorted", []string{"zone=x", "role=a"}, "role=a,zone=x", true},
		{"six", []string{"a=1", "b=1", "c=1", "d=1", "e=1", "f=1"}, "a=1,b=1,c=1,d=1,e=1,f=1", true},
		{"seven", []string{"a=1", "b=1", "c=1", "d=1", "e=1", "f=1", "g=1"}, "", false},
		{"duplicate key", []string{"role=a", "role=b"}, "", false},
		{"duplicate label", []string{"role=a", "role=a"}, "", false},
		{"invalid", []string{"role=a", "Bad"}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CanonicalLabels(tt.labels)
			if (err == nil) != tt.ok || got != tt.want {
				t.Errorf("CanonicalLabels(%v) = %q, %v; want %q ok=%v", tt.labels, got, err, tt.want, tt.ok)
			}
		})
	}
}

func TestValidateWorkerLabels(t *testing.T) {
	tests := []struct {
		name             string
		route, exclusive []string
		ok               bool
	}{
		{"none", nil, nil, true},
		{"route only", []string{"zone=x", "role=a"}, nil, true},
		{"exclusive in route", []string{"zone=x", "role=a"}, []string{"role=a"}, true},
		{"exclusive not in route", []string{"zone=x"}, []string{"role=a"}, false},
		{"exclusive without route", nil, []string{"role=a"}, false},
		{"invalid route", []string{"host=a"}, nil, false},
		{"invalid exclusive", []string{"role=a"}, []string{"role=a", "role=b"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, x, err := ValidateWorkerLabels(tt.route, tt.exclusive)
			if (err == nil) != tt.ok {
				t.Fatalf("ValidateWorkerLabels = %v, want ok=%v", err, tt.ok)
			}
			if err == nil && (!slices.IsSorted(r) || !slices.IsSorted(x)) {
				t.Errorf("not sorted: %v %v", r, x)
			}
		})
	}
}

func TestAcceptedSets(t *testing.T) {
	tests := []struct {
		name             string
		route, exclusive []string
		want             []string
	}{
		{"no labels", nil, nil, []string{""}},
		{"one label", []string{"role=a"}, nil, []string{"", "role=a"}},
		{"two labels", []string{"zone=x", "role=a"}, nil, []string{"", "role=a", "role=a,zone=x", "zone=x"}},
		{"exclusive one", []string{"role=a"}, []string{"role=a"}, []string{"role=a"}},
		{"exclusive of two", []string{"role=a", "zone=x"}, []string{"role=a"}, []string{"role=a", "role=a,zone=x"}},
		{"exclusive both", []string{"role=a", "zone=x"}, []string{"zone=x", "role=a"}, []string{"role=a,zone=x"}},
		{"exclusive implies route", nil, []string{"role=a"}, []string{"role=a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AcceptedSets(tt.route, tt.exclusive); !slices.Equal(got, tt.want) {
				t.Errorf("AcceptedSets(%v, %v) = %q, want %q", tt.route, tt.exclusive, got, tt.want)
			}
		})
	}
	t.Run("six labels give 64 canonical sets", func(t *testing.T) {
		route := []string{"f=1", "e=1", "d=1", "c=1", "b=1", "a=1"}
		got := AcceptedSets(route, nil)
		if len(got) != 64 {
			t.Fatalf("len = %d, want 64", len(got))
		}
		for _, s := range got {
			c, err := CanonicalLabels(LabelSet(s))
			if err != nil || c != s {
				t.Errorf("set %q is not canonical (%q, %v)", s, c, err)
			}
		}
	})
}

func TestLabelsAccepted(t *testing.T) {
	route, exclusive := []string{"role=a", "zone=x"}, []string{"role=a"}
	tests := []struct {
		task string
		want bool
	}{
		{"", false},
		{"role=a", true},
		{"role=a,zone=x", true},
		{"zone=x", false},
		{"role=b", false},
		{"zone=x,role=a", false}, // not canonical: fails closed
		{"role=a,role=a", false},
	}
	for _, tt := range tests {
		t.Run(tt.task, func(t *testing.T) {
			if got := LabelsAccepted(tt.task, route, exclusive); got != tt.want {
				t.Errorf("LabelsAccepted(%q) = %v, want %v", tt.task, got, tt.want)
			}
		})
	}
}

func TestMissingLabels(t *testing.T) {
	if got := MissingLabels("role=a,zone=x", []string{"role=a"}); got != nil {
		t.Errorf("MissingLabels = %v, want nil", got)
	}
	if got := MissingLabels("", []string{"role=a"}); !slices.Equal(got, []string{"role=a"}) {
		t.Errorf("MissingLabels = %v", got)
	}
}
