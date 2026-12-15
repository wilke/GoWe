package worker

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/secondaryfiles"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

// resolveJobSecondaryFiles applies the workflow-level secondaryFiles
// patterns the server could not apply (RuntimeHints.SecondaryFilesInputs:
// it may not look at those files) to the job inputs they name, after
// stage-in, on the worker's own file system, with the server's resolver
// (secondaryfiles.ResolveForValueStat; an expression pattern gets the job
// as inputs, as the tool's own secondaryFiles processing does, and one
// that cannot be evaluated adds nothing). A companion already in the job
// is not added twice; a basename that is not a plain file name is
// refused. Only a plain (non-expression) pattern that is required fails
// the task when its file is missing, with the message of the tool's own
// secondaryFiles check; anything else missing is skipped.
func resolveJobSecondaryFiles(job map[string]any, entries []model.SecondaryFilesInput, cwlDir string) error {
	for _, e := range entries {
		val, ok := job[e.Input]
		if !ok || val == nil {
			continue
		}
		schemas := make([]cwl.SecondaryFileSchema, len(e.Patterns))
		for i, p := range e.Patterns {
			schemas[i] = cwl.SecondaryFileSchema{Pattern: p.Pattern, Required: p.Required}
		}
		name := e.Input
		var resolved any
		if e.Field == "" {
			resolved = resolveSecondaryValue(val, schemas, cwlDir, job)
			job[e.Input] = resolved
		} else {
			rec, ok := val.(map[string]any)
			if !ok || rec[e.Field] == nil {
				continue
			}
			resolved = resolveSecondaryValue(rec[e.Field], schemas, cwlDir, job)
			cp := make(map[string]any, len(rec))
			for k, v := range rec {
				cp[k] = v
			}
			cp[e.Field] = resolved
			job[e.Input] = cp
			name += "." + e.Field
		}
		// A companion an expression pattern named gets the same basename
		// check as the job had before stage-in.
		if err := checkJobBasenames(e.Input, job[e.Input]); err != nil {
			return err
		}
		if required := requiredPlainPatterns(schemas); len(required) > 0 {
			if err := secondaryfiles.ValidateInput(name, cwl.ToolInputParam{SecondaryFiles: required}, resolved, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveSecondaryValue(val any, schemas []cwl.SecondaryFileSchema, cwlDir string, job map[string]any) any {
	return dedupeSecondaryFiles(secondaryfiles.ResolveForValueStat(val, schemas, cwlDir, job, os.Stat))
}

// requiredPlainPatterns returns the patterns that are no expression and
// are required (required absent or true); an expression pattern or
// required value is never a reason to fail here.
func requiredPlainPatterns(schemas []cwl.SecondaryFileSchema) []cwl.SecondaryFileSchema {
	var out []cwl.SecondaryFileSchema
	for _, s := range schemas {
		if cwlexpr.IsExpression(s.Pattern) {
			slog.Debug("secondaryFiles expression pattern not checked as required", "pattern_len", len(s.Pattern))
			continue
		}
		if s.Required == nil || s.Required == true {
			out = append(out, cwl.SecondaryFileSchema{Pattern: s.Pattern, Required: true})
		}
	}
	return out
}

// dedupeSecondaryFiles keeps the first secondary file of each basename of
// every File in v (a File or an array of Files).
func dedupeSecondaryFiles(v any) any {
	switch x := v.(type) {
	case []any:
		for i, item := range x {
			x[i] = dedupeSecondaryFiles(item)
		}
	case map[string]any:
		sfs, ok := x["secondaryFiles"].([]any)
		if !ok {
			return x
		}
		seen := make(map[string]bool, len(sfs))
		kept := sfs[:0:0]
		for _, sf := range sfs {
			if m, ok := sf.(map[string]any); ok {
				if b := secondaryBasename(m); b != "" {
					if seen[b] {
						continue
					}
					seen[b] = true
				}
			}
			kept = append(kept, sf)
		}
		x["secondaryFiles"] = kept
	}
	return v
}

func secondaryBasename(m map[string]any) string {
	if b, ok := m["basename"].(string); ok && b != "" {
		return b
	}
	for _, k := range []string{"path", "location"} {
		if p, ok := m[k].(string); ok && p != "" {
			return filepath.Base(strings.TrimPrefix(p, "file://"))
		}
	}
	return ""
}
