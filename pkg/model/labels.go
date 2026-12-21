package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Worker labels (gowe-worker --label / --exclusive-label) and the labels a
// task requires (gowe:Execution.labels). One grammar and one matching rule
// for every party: the parser, the scheduler, the store's checkout (SQL and
// Go) and the worker.
//
// A label is "key=value"; key and value each match labelPartPattern (lower
// case). The keys "host" and every key starting with "gowe" are reserved. A
// worker and a task carry at most MaxLabels labels, with unique keys. The
// canonical form of a set is its labels sorted and joined with ",": the only
// form stored for a task (RuntimeHints.Labels).

// MaxLabels is the largest number of labels a worker or a task may carry.
const MaxLabels = 6

var labelPartPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidateLabel checks one label against the grammar.
func ValidateLabel(label string) error {
	key, value, ok := strings.Cut(label, "=")
	if !ok {
		return fmt.Errorf("label %q: must be key=value", label)
	}
	if !labelPartPattern.MatchString(key) {
		return fmt.Errorf("label %q: key must match %s", label, labelPartPattern)
	}
	if !labelPartPattern.MatchString(value) {
		return fmt.Errorf("label %q: value must match %s", label, labelPartPattern)
	}
	if key == "host" || strings.HasPrefix(key, "gowe") {
		return fmt.Errorf("label %q: key %q is reserved", label, key)
	}
	return nil
}

// NormalizeLabels validates a label list (grammar, at most MaxLabels, unique
// keys) and returns it sorted. nil or empty gives nil.
func NormalizeLabels(labels []string) ([]string, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	if len(labels) > MaxLabels {
		return nil, fmt.Errorf("at most %d labels, got %d", MaxLabels, len(labels))
	}
	keys := make(map[string]bool, len(labels))
	for _, l := range labels {
		if err := ValidateLabel(l); err != nil {
			return nil, err
		}
		key, _, _ := strings.Cut(l, "=")
		if keys[key] {
			return nil, fmt.Errorf("label key %q given more than once", key)
		}
		keys[key] = true
	}
	out := slices.Clone(labels)
	slices.Sort(out)
	return out, nil
}

// CanonicalLabels validates a label list as NormalizeLabels and returns its
// canonical form ("" for none).
func CanonicalLabels(labels []string) (string, error) {
	norm, err := NormalizeLabels(labels)
	if err != nil {
		return "", err
	}
	return strings.Join(norm, ","), nil
}

// ValidateWorkerLabels checks a worker's route and exclusive labels: each
// list as NormalizeLabels, and every exclusive label also a route label.
// It returns both lists sorted (nil when empty).
func ValidateWorkerLabels(route, exclusive []string) ([]string, []string, error) {
	r, err := NormalizeLabels(route)
	if err != nil {
		return nil, nil, fmt.Errorf("route_labels: %w", err)
	}
	x, err := NormalizeLabels(exclusive)
	if err != nil {
		return nil, nil, fmt.Errorf("exclusive_labels: %w", err)
	}
	for _, l := range x {
		if !slices.Contains(r, l) {
			return nil, nil, fmt.Errorf("exclusive label %q is not among the route labels", l)
		}
	}
	return r, x, nil
}

// AcceptedSets returns the canonical label strings of the tasks a worker with
// route labels route and exclusive labels exclusive accepts: every subset S
// of its route labels with exclusive ⊆ S. The empty set ("") is among them
// only when the worker has no exclusive label, so a worker without labels
// accepts exactly {""} and an exclusive worker never takes a task without
// labels. An exclusive label missing from route counts as a route label
// (exclusive implies label). At most 2^MaxLabels strings for valid input.
func AcceptedSets(route, exclusive []string) []string {
	all := slices.Clone(route)
	for _, x := range exclusive {
		if !slices.Contains(all, x) {
			all = append(all, x)
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	if len(all) > MaxLabels {
		// Never from a validated worker; bound the enumeration (fail closed:
		// only the full set).
		return []string{strings.Join(all, ",")}
	}
	var out []string
	for mask := 0; mask < 1<<len(all); mask++ {
		var set []string
		ok := true
		for i, l := range all {
			in := mask&(1<<i) != 0
			if !in && slices.Contains(exclusive, l) {
				ok = false
				break
			}
			if in {
				set = append(set, l)
			}
		}
		if ok {
			out = append(out, strings.Join(set, ","))
		}
	}
	slices.Sort(out)
	return out
}

// LabelsAccepted reports whether a worker with route and exclusive labels
// takes a task whose canonical required labels are taskLabels: the same rule
// as AcceptedSets, which the checkout applies in SQL.
func LabelsAccepted(taskLabels string, route, exclusive []string) bool {
	return slices.Contains(AcceptedSets(route, exclusive), taskLabels)
}

// LabelSet splits a canonical label string into its labels (nil for "").
func LabelSet(canonical string) []string {
	if canonical == "" {
		return nil
	}
	return strings.Split(canonical, ",")
}

// MissingLabels returns the labels of want that the canonical label string
// have does not contain (nil when it contains all of them).
func MissingLabels(have string, want []string) []string {
	set := LabelSet(have)
	var missing []string
	for _, l := range want {
		if !slices.Contains(set, l) {
			missing = append(missing, l)
		}
	}
	return missing
}

// SameStepLabels reports whether every step of a and b (matched by id)
// requires the same worker labels (StepHints.Labels), with the same step
// ids. A workflow row stored by a server that did not know
// gowe:Execution.labels has the same text, hence the same content hash, as
// a fresh parse but no labels: registration dedup treats such a row as no
// hit.
func SameStepLabels(a, b *Workflow) bool {
	if len(a.Steps) != len(b.Steps) {
		return false
	}
	labels := make(map[string]string, len(a.Steps))
	for _, st := range a.Steps {
		labels[st.ID] = stepHintLabels(st)
	}
	for _, st := range b.Steps {
		l, ok := labels[st.ID]
		if !ok || l != stepHintLabels(st) {
			return false
		}
	}
	return true
}

func stepHintLabels(st Step) string {
	if st.Hints == nil {
		return ""
	}
	return st.Hints.Labels
}
