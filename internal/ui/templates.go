package ui

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
)

// roundDur renders a duration rounded to whole seconds, clamping negatives
// (cross-process clock skew) to zero.
func roundDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

// Template functions available in all templates.
var templateFuncs = template.FuncMap{
	"formatTime": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Format("2006-01-02 15:04:05")
	},
	"formatTimePtr": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "-"
		}
		return t.Format("2006-01-02 15:04:05")
	},
	"formatDate": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Format("2006-01-02")
	},
	"formatDuration": func(start *time.Time, end ...*time.Time) string {
		if start == nil || start.IsZero() {
			return "-"
		}
		if len(end) > 0 && end[0] != nil {
			return end[0].Sub(*start).Round(time.Second).String()
		}
		return time.Since(*start).Round(time.Second).String()
	},
	// taskQueueDisplay renders a task's queue time under the timing trust
	// rules: StartedAt is trusted only in RUNNING/SUCCESS/FAILED — a QUEUED
	// worker task's StartedAt is a stale dispatch stamp, so queued (and
	// pending/retrying) tasks show "waiting" time from CreatedAt instead.
	"taskQueueDisplay": func(t model.Task) string {
		switch t.State {
		case model.TaskStateRunning:
			if t.StartedAt != nil {
				return roundDur(t.StartedAt.Sub(t.CreatedAt))
			}
			return "waiting " + roundDur(time.Since(t.CreatedAt))
		case model.TaskStateSuccess:
			if t.StartedAt != nil {
				return roundDur(t.StartedAt.Sub(t.CreatedAt))
			}
			return "—" // When-skip synthetic iteration: never dispatched.
		case model.TaskStateFailed:
			if t.StartedAt != nil {
				return roundDur(t.StartedAt.Sub(t.CreatedAt))
			}
			if t.CompletedAt != nil {
				// Failed before it started: whole window spent waiting.
				return roundDur(t.CompletedAt.Sub(t.CreatedAt))
			}
			return "—"
		case model.TaskStateSkipped:
			if t.StartedAt == nil && t.CompletedAt != nil {
				return roundDur(t.CompletedAt.Sub(t.CreatedAt))
			}
			return "—"
		default: // PENDING, SCHEDULED, QUEUED, RETRYING: waiting so far.
			return "waiting " + roundDur(time.Since(t.CreatedAt))
		}
	},
	// taskRunDisplay renders a task's run duration only when the timestamps
	// can be trusted: SUCCESS/FAILED with both stamps, or the last failed
	// attempt's window on RETRYING/SCHEDULED rows.
	"taskRunDisplay": func(t model.Task) string {
		switch t.State {
		case model.TaskStateSuccess, model.TaskStateFailed:
			if t.StartedAt != nil && t.CompletedAt != nil {
				return roundDur(t.CompletedAt.Sub(*t.StartedAt))
			}
		case model.TaskStateRetrying, model.TaskStateScheduled:
			if t.StartedAt != nil && t.CompletedAt != nil {
				return roundDur(t.CompletedAt.Sub(*t.StartedAt)) + " (retrying)"
			}
		}
		return "—"
	},
	"stateColor": func(state string) string {
		switch strings.ToUpper(state) {
		case "PENDING":
			return "gray"
		case "SCHEDULED", "QUEUED":
			return "yellow"
		case "RUNNING":
			return "blue"
		case "SUCCESS", "COMPLETED":
			return "green"
		case "FAILED":
			return "red"
		case "CANCELLED", "SKIPPED":
			return "gray"
		default:
			return "gray"
		}
	},
	"stateDotColor": func(state string) string {
		// Returns Tailwind bg color classes for state dots
		switch strings.ToUpper(state) {
		case "PENDING":
			return "bg-gray-300"
		case "SCHEDULED":
			return "bg-yellow-400"
		case "QUEUED":
			return "bg-yellow-500"
		case "RUNNING":
			return "bg-blue-500 animate-pulse"
		case "SUCCESS", "COMPLETED":
			return "bg-green-500"
		case "FAILED":
			return "bg-red-500"
		case "RETRYING":
			return "bg-orange-500 animate-pulse"
		case "SKIPPED", "CANCELLED":
			return "bg-gray-400"
		default:
			return "bg-gray-300"
		}
	},
	"statePillGradient": func(state string) string {
		// Returns CSS gradient for stage pills (AWE-style)
		switch strings.ToUpper(state) {
		case "PENDING":
			return "background: linear-gradient(to bottom, #f3f4f6, #e5e7eb);"
		case "SCHEDULED", "QUEUED":
			return "background: linear-gradient(to bottom, #fbbf24, #f59e0b);"
		case "RUNNING":
			return "background: linear-gradient(to bottom, #60a5fa, #3b82f6);"
		case "SUCCESS", "COMPLETED":
			return "background: linear-gradient(to bottom, #4ade80, #22c55e);"
		case "FAILED":
			return "background: linear-gradient(to bottom, #f87171, #ef4444);"
		case "RETRYING":
			return "background: linear-gradient(to bottom, #fb923c, #f97316);"
		case "SKIPPED", "CANCELLED":
			return "background: linear-gradient(to bottom, #d1d5db, #9ca3af);"
		default:
			return "background: linear-gradient(to bottom, #f3f4f6, #e5e7eb);"
		}
	},
	"list": func(args ...int) []int {
		return args
	},
	"add": func(a, b int) int {
		return a + b
	},
	"sub": func(a, b int) int {
		return a - b
	},
	"mul": func(a, b int) int {
		return a * b
	},
	"div": func(a, b int) int {
		if b == 0 {
			return 0
		}
		return a / b
	},
	"percent": func(a, b int) int {
		if b == 0 {
			return 0
		}
		return (a * 100) / b
	},
	"toJSON": func(v any) template.JS {
		b, err := json.Marshal(v)
		if err != nil {
			return template.JS("[]")
		}
		return template.JS(b)
	},
	"truncate": func(s string, n int) string {
		if len(s) <= n {
			return s
		}
		return s[:n] + "..."
	},
	"prefix": func(s string, n int) string {
		if len(s) <= n {
			return s
		}
		return s[:n]
	},
	"json": func(v any) string {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return fmt.Sprintf("%+v", v)
		}
		return string(b)
	},
	"seq": func(n int) []int {
		// Generate a sequence 0..n-1 for iteration
		result := make([]int, n)
		for i := range result {
			result[i] = i
		}
		return result
	},
	// isFileType/isDirectoryType/isArrayType are shared with the submission
	// form's value-building code (internal/ui/inputkind.go, #273) so the
	// widget rendered here and the value built from its POSTed field always
	// agree on the input's kind.
	"isFileType":      isFileType,
	"isDirectoryType": isDirectoryType,
	"isArrayType":     isArrayType,
	"hasOptionalInputs": func(inputs []model.WorkflowInput) bool {
		for _, inp := range inputs {
			if !inp.Required {
				return true
			}
		}
		return false
	},
	"dict": func(values ...any) map[string]any {
		if len(values)%2 != 0 {
			return nil
		}
		d := make(map[string]any, len(values)/2)
		for i := 0; i < len(values); i += 2 {
			key, _ := values[i].(string)
			d[key] = values[i+1]
		}
		return d
	},
	"workerStateColor": func(state string) string {
		switch strings.ToLower(state) {
		case "online":
			return "bg-green-500"
		case "draining":
			return "bg-yellow-400"
		case "offline":
			return "bg-gray-400"
		default:
			return "bg-gray-300"
		}
	},
	"workerStateBorder": func(state string) string {
		switch strings.ToLower(state) {
		case "online":
			return "border-green-600"
		case "draining":
			return "border-yellow-500"
		case "offline":
			return "border-gray-500"
		default:
			return "border-gray-400"
		}
	},
	"timeAgo": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return fmt.Sprintf("%ds ago", int(d.Seconds()))
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 24*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		default:
			return fmt.Sprintf("%dd ago", int(d.Hours()/24))
		}
	},
	"urlquery": func(s string) string {
		return template.URLQueryEscaper(s)
	},
	"isTool": func(class string) bool {
		return class == "CommandLineTool" || class == "ExpressionTool"
	},
	"classBadge": func(class string) string {
		if class == "CommandLineTool" || class == "ExpressionTool" {
			return "Tool"
		}
		return "Workflow"
	},
	"classBadgeColor": func(class string) string {
		if class == "CommandLineTool" || class == "ExpressionTool" {
			return "bg-purple-100 text-purple-800"
		}
		return "bg-indigo-100 text-indigo-800"
	},
	"hasLabel": func(labels []string, target string) bool {
		for _, l := range labels {
			if l == target {
				return true
			}
		}
		return false
	},
	"labelColor": func(color string) string {
		switch color {
		case "blue":
			return "bg-blue-100 text-blue-800"
		case "green":
			return "bg-green-100 text-green-800"
		case "purple":
			return "bg-purple-100 text-purple-800"
		case "red":
			return "bg-red-100 text-red-800"
		case "yellow":
			return "bg-yellow-100 text-yellow-800"
		case "pink":
			return "bg-pink-100 text-pink-800"
		case "indigo":
			return "bg-indigo-100 text-indigo-800"
		case "orange":
			return "bg-orange-100 text-orange-800"
		case "teal":
			return "bg-teal-100 text-teal-800"
		case "cyan":
			return "bg-cyan-100 text-cyan-800"
		default:
			return "bg-gray-100 text-gray-800"
		}
	},
	"isExpandableSubworkflowProxy": isExpandableSubworkflowProxy,
	"subworkflowDescendantTotal":   subworkflowDescendantTotal,
	"buildTimingBars":              buildTimingBars,
	// intOrZero and descendantCount tolerate a data map that never set the
	// corresponding key (e.g. a template render in tests that only exercises
	// the timing columns, predating #225/#226) — an absent map[string]any
	// key comes back as an untyped nil, which gt/index would otherwise error
	// on rather than treating as "no sub-workflow descendants".
	"intOrZero": func(v any) int {
		if n, ok := v.(int); ok {
			return n
		}
		return 0
	},
	"descendantCount": func(m any, id string) int {
		dm, ok := m.(map[string]int)
		if !ok || dm == nil {
			return 0
		}
		return dm[id]
	},
	// fmtSecs formats a *float64 seconds value ("12.3s"), or "—" for nil —
	// used throughout the timing panel since Go templates cannot dereference
	// pointers for numeric verbs directly.
	"fmtSecs": func(v *float64) string {
		if v == nil {
			return "—"
		}
		return fmt.Sprintf("%.1fs", *v)
	},
	// fmtGiB formats a MiB value as GiB with one decimal ("1.5"), for the
	// fleet page's per-host view. A non-nil *int64 is dereferenced by the
	// template engine, so `{{with .MemUsedMB}}{{fmtGiB .}}{{end}}` works.
	"fmtGiB": func(mb int64) string {
		return fmt.Sprintf("%.1f", float64(mb)/1024)
	},
	// fmtPct formats a percentage without decimals ("42%").
	"fmtPct": func(v float64) string {
		return fmt.Sprintf("%.0f%%", v)
	},
	"labelBorderColor": func(color string) string {
		switch color {
		case "blue":
			return "border-blue-300"
		case "green":
			return "border-green-300"
		case "purple":
			return "border-purple-300"
		case "red":
			return "border-red-300"
		case "yellow":
			return "border-yellow-300"
		case "pink":
			return "border-pink-300"
		case "indigo":
			return "border-indigo-300"
		case "orange":
			return "border-orange-300"
		case "teal":
			return "border-teal-300"
		case "cyan":
			return "border-cyan-300"
		default:
			return "border-gray-300"
		}
	},
}

// basePathFuncs returns a FuncMap overriding "base" with a closure bound to
// this render's BasePath (data["BasePath"], set by ui.render/renderFragment;
// "" when unmounted or absent). Templates call it as {{base}} immediately
// before a root-absolute path, e.g. `href="{{base}}/workflows"`, so the
// emitted URL, redirect target, or JS-built API call lands under the
// configured prefix. Registering it per-render (rather than as a fixed
// entry in the shared templateFuncs map) is what lets a func — not a field
// reference like {{.BasePath}} — resolve correctly even inside nested
// "components/" templates that re-root "." to something else entirely.
func basePathFuncs(data map[string]any) template.FuncMap {
	basePath, _ := data["BasePath"].(string)
	return template.FuncMap{
		"base": func() string { return basePath },
	}
}

// renderTemplate renders a template with the given data.
func renderTemplate(w io.Writer, name string, data map[string]any) error {
	// Get the template content.
	content, ok := templates[name]
	if !ok {
		return fmt.Errorf("template not found: %s", name)
	}

	// Get the layout template.
	layout, ok := templates["layout"]
	if !ok {
		return fmt.Errorf("layout template not found")
	}

	// Parse templates. basePathFuncs overrides "base" with a closure bound to
	// this render's BasePath — a template func rather than {{.BasePath}}
	// because nested "components/" templates re-root "." to whatever data
	// they're invoked with (e.g. {{template "pagination" .Pagination}}),
	// so a func with no arguments is the only way every template constant
	// can reach it regardless of the current dot.
	tmpl, err := template.New("layout").Funcs(templateFuncs).Funcs(basePathFuncs(data)).Parse(layout)
	if err != nil {
		return fmt.Errorf("parse layout: %w", err)
	}

	_, err = tmpl.New("content").Parse(content)
	if err != nil {
		return fmt.Errorf("parse content: %w", err)
	}

	// Add shared components.
	for compName, compContent := range templates {
		if strings.HasPrefix(compName, "components/") {
			_, err = tmpl.New(filepath.Base(compName)).Parse(compContent)
			if err != nil {
				return fmt.Errorf("parse component %s: %w", compName, err)
			}
		}
	}

	return tmpl.Execute(w, data)
}

// renderFragment renders one named "components/" template standalone — no
// layout/nav wrapper — for an HTMX partial-swap response (e.g. lazily
// expanding a sub-workflow node, or the timing panel's include-children
// toggle). Every shared component is registered first, same as
// renderTemplate, so a fragment may reference another; the requested
// fragment is then invoked by its {{define}} name, which by convention
// equals its map key with the "components/" prefix stripped.
func renderFragment(w io.Writer, name string, data map[string]any) error {
	if _, ok := templates[name]; !ok {
		return fmt.Errorf("fragment not found: %s", name)
	}
	defineName := strings.TrimPrefix(name, "components/")

	tmpl := template.New("fragment-root").Funcs(templateFuncs).Funcs(basePathFuncs(data))
	for compName, compContent := range templates {
		if !strings.HasPrefix(compName, "components/") {
			continue
		}
		var err error
		tmpl, err = tmpl.New(filepath.Base(compName)).Parse(compContent)
		if err != nil {
			return fmt.Errorf("parse component %s: %w", compName, err)
		}
	}

	return tmpl.ExecuteTemplate(w, defineName, data)
}

// templates holds all template content. In a production app, these would be
// loaded from files or generated by templ.
var templates = map[string]string{
	// Shared pagination component — called with {{template "pagination" .Pagination}}
	"components/pagination": `{{define "pagination"}}
{{if or .HasPrev .HasMore (gt .Total 0)}}
<div class="flex flex-col sm:flex-row items-center justify-between gap-4">
    <!-- Page size -->
    <div class="flex items-center space-x-2 text-sm text-gray-500">
        <span>Show</span>
        {{$fp := .FilterParams}}{{$curLimit := .Limit}}
        {{range .PageSizes}}
        <a href="?limit={{.}}{{$fp}}"
           class="px-2 py-1 rounded {{if eq . $curLimit}}bg-indigo-100 text-indigo-800 font-medium{{else}}hover:bg-gray-100{{end}}">
            {{.}}
        </a>
        {{end}}
        <span>per page</span>
    </div>

    <!-- Navigation -->
    <div class="flex items-center space-x-1">
        {{if .HasPrev}}
        <a href="?offset=0&limit={{.Limit}}{{.FilterParams}}"
           class="inline-flex items-center px-3 py-2 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50" title="First page">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M11 19l-7-7 7-7m8 14l-7-7 7-7" /></svg>
        </a>
        <a href="?offset={{.PrevOffset}}&limit={{.Limit}}{{.FilterParams}}"
           class="inline-flex items-center px-3 py-2 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50" title="Previous page">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 19l-7-7 7-7" /></svg>
        </a>
        {{else}}
        <span class="inline-flex items-center px-3 py-2 border border-gray-200 text-sm rounded-md text-gray-300 bg-gray-50 cursor-not-allowed">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M11 19l-7-7 7-7m8 14l-7-7 7-7" /></svg>
        </span>
        <span class="inline-flex items-center px-3 py-2 border border-gray-200 text-sm rounded-md text-gray-300 bg-gray-50 cursor-not-allowed">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 19l-7-7 7-7" /></svg>
        </span>
        {{end}}

        <span class="px-3 py-2 text-sm text-gray-700">
            Page {{.Page}} of {{.TotalPages}}
        </span>

        {{if .HasMore}}
        <a href="?offset={{.NextOffset}}&limit={{.Limit}}{{.FilterParams}}"
           class="inline-flex items-center px-3 py-2 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50" title="Next page">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" /></svg>
        </a>
        <a href="?offset={{.LastOffset}}&limit={{.Limit}}{{.FilterParams}}"
           class="inline-flex items-center px-3 py-2 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50" title="Last page">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 5l7 7-7 7M5 5l7 7-7 7" /></svg>
        </a>
        {{else}}
        <span class="inline-flex items-center px-3 py-2 border border-gray-200 text-sm rounded-md text-gray-300 bg-gray-50 cursor-not-allowed">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" /></svg>
        </span>
        <span class="inline-flex items-center px-3 py-2 border border-gray-200 text-sm rounded-md text-gray-300 bg-gray-50 cursor-not-allowed">
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 5l7 7-7 7M5 5l7 7-7 7" /></svg>
        </span>
        {{end}}
    </div>

    <!-- Summary -->
    <span class="text-sm text-gray-500">
        {{add .Offset 1}}-{{add .Offset .ItemCount}} of {{.Total}}
    </span>
</div>
{{end}}
{{end}}`,

	// Reusable input field component for submission create form.
	// Called with {{template "input_field" dict "Input" . "HasWorkspace" $.HasWorkspace "WorkspacePath" $.WorkspacePath}}
	"components/input_field": `{{define "input_field"}}
{{$inp := .Input}}
<div class="mb-4">
    <label for="input_{{$inp.ID}}" class="block text-sm font-medium text-gray-700">
        {{$inp.ID}}
        {{if $inp.Required}}<span class="text-red-500">*</span>{{end}}
        <span class="text-gray-400 font-normal">({{$inp.Type}})</span>
    </label>
    {{if $inp.Doc}}<p class="mt-0.5 text-xs text-gray-500">{{$inp.Doc}}</p>{{end}}
    {{if isFileType $inp.Type}}
    <!-- File input with workspace picker -->
    <div class="mt-1 flex items-center space-x-2">
        <input type="text" name="inputs[{{$inp.ID}}]" id="input_{{$inp.ID}}"
               {{if $inp.Required}}required{{end}}
               placeholder="/username@bvbrc/home/path/to/file"
               class="flex-1 border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono">
        {{if .HasWorkspace}}
        <button type="button"
                onclick="GoWe.FilePicker.open('input_{{$inp.ID}}', '{{.WorkspacePath}}')"
                class="inline-flex items-center px-3 py-2 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
            Browse
        </button>
        {{end}}
    </div>
    {{else if isDirectoryType $inp.Type}}
    <!-- Directory input with workspace folder picker -->
    <div class="mt-1 flex items-center space-x-2">
        <input type="text" name="inputs[{{$inp.ID}}]" id="input_{{$inp.ID}}"
               {{if $inp.Required}}required{{end}}
               {{if $inp.Default}}value="{{$inp.Default}}"{{end}}
               placeholder="/username@bvbrc/home/folder"
               class="flex-1 border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono">
        {{if .HasWorkspace}}
        <button type="button"
                onclick="GoWe.FilePicker.open('input_{{$inp.ID}}', '{{.WorkspacePath}}', {mode: 'folder'})"
                class="inline-flex items-center px-3 py-2 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
            Browse
        </button>
        <button type="button"
                onclick="GoWe.FolderCreator.create('input_{{$inp.ID}}', '{{.WorkspacePath}}')"
                class="inline-flex items-center px-3 py-2 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
            + Create
        </button>
        {{end}}
    </div>
    {{else if isArrayType $inp.Type}}
    <!-- Array input -->
    <textarea name="inputs[{{$inp.ID}}]" id="input_{{$inp.ID}}" rows="3"
              {{if $inp.Required}}required{{end}}
              class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono"
              placeholder="One value per line, or JSON array"></textarea>
    {{else}}
    <!-- Standard text input -->
    <input type="text" name="inputs[{{$inp.ID}}]" id="input_{{$inp.ID}}"
           {{if $inp.Required}}required{{end}}
           {{if $inp.Default}}value="{{$inp.Default}}"{{end}}
           class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm">
    {{end}}
</div>
{{end}}`,

	"layout": `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>{{.Title}}</title>
    <script src="https://unpkg.com/htmx.org@1.9.10"></script>
    <script src="https://cdn.tailwindcss.com"></script>
    <script src="https://unpkg.com/vue@3/dist/vue.global.prod.js"></script>
    <script>window.GOWE_BASE_PATH = '{{base}}';</script>
    <script src="{{base}}/static/js/dag-editor.js"></script>
    <script src="{{base}}/static/js/app.js"></script>
    <link rel="stylesheet" href="{{base}}/static/css/app.css">
    <style>
        [x-cloak] { display: none !important; }
        .htmx-indicator { display: none; }
        .htmx-request .htmx-indicator { display: inline-block; }
        .htmx-request.htmx-indicator { display: inline-block; }
    </style>
</head>
<body class="bg-gray-50 min-h-screen">
    {{if .TokenBlessingDev}}
    <div class="bg-red-600 text-white text-center text-sm font-semibold px-4 py-2" role="alert">
        DEV MODE (--token-blessing=dev): tools that request your provider token receive it WITHOUT an administrator blessing. Do not run production workloads on this server.
    </div>
    {{end}}
    {{if .Session}}
    <nav class="bg-white shadow-sm border-b">
        <div class="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8">
            <div class="flex justify-between h-16">
                <div class="flex">
                    <a href="{{base}}/" class="flex items-center px-2 py-2 text-xl font-bold text-indigo-600">
                        GoWe
                    </a>
                    <div class="hidden sm:ml-6 sm:flex sm:space-x-8">
                        <a href="{{base}}/" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Dashboard
                        </a>
                        <a href="{{base}}/workflows" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Workflows
                        </a>
                        <a href="{{base}}/submissions" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Submissions
                        </a>
                        <a href="{{base}}/workspace" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Workspace
                        </a>
                        <a href="{{base}}/workers" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Workers
                        </a>
                        <a href="{{base}}/tasks" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Tasks
                        </a>
                        <a href="{{base}}/services" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Services
                        </a>
                        {{if .ShowWorkerGroups}}
                        <a href="{{base}}/worker-groups" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Worker groups
                        </a>
                        {{end}}
                        {{if .Session.IsAdmin}}
                        <a href="{{base}}/admin" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Admin
                        </a>
                        {{end}}
                        {{if .GrafanaURL}}
                        <a href="{{.GrafanaURL}}" target="_blank" rel="noopener noreferrer" class="border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 inline-flex items-center px-1 pt-1 border-b-2 text-sm font-medium">
                            Grafana
                            <svg class="w-3.5 h-3.5 ml-1" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M10 6H6a2 2 0 00-2 2v10a2 2 0 002 2h10a2 2 0 002-2v-4M14 4h6m0 0v6m0-6L10 14" />
                            </svg>
                        </a>
                        {{end}}
                    </div>
                </div>
                <div class="flex items-center">
                    <span class="text-sm text-gray-500 mr-2">{{.Session.Username}}</span>
                    {{if .Session.IsAdmin}}<span class="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-red-100 text-red-800">admin</span>{{else}}<span class="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-gray-100 text-gray-600">user</span>{{end}}
                    <a href="{{base}}/logout" class="ml-3 text-sm text-gray-500 hover:text-gray-700">Logout</a>
                </div>
            </div>
        </div>
    </nav>
    {{else}}
    <nav class="bg-white shadow-sm border-b">
        <div class="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8">
            <div class="flex justify-between h-16">
                <div class="flex">
                    <a href="{{base}}/login" class="flex items-center px-2 py-2 text-xl font-bold text-indigo-600">
                        GoWe
                    </a>
                </div>
                <div class="flex items-center">
                    <a href="{{base}}/login" class="text-sm text-indigo-600 hover:text-indigo-700 font-medium">Sign in</a>
                </div>
            </div>
        </div>
    </nav>
    {{end}}

    <main class="max-w-7xl mx-auto py-6 sm:px-6 lg:px-8">
        {{template "content" .}}
    </main>
</body>
</html>`,

	// Sub-workflow expansion fragment (#225). Rendered both as an HTMX
	// partial (HandleSubmissionTaskChildren, no layout wrapper — see
	// renderFragment) and, recursively, when a nested proxy row is itself
	// expanded. Data: {RootID string, Pending bool, Node *subworkflowNode}.
	"components/subworkflow_children": `{{define "subworkflow_children"}}
{{if .Pending}}
<div class="text-xs text-gray-400 italic py-2 px-2">Child submission not created yet — refresh in a moment.</div>
{{else}}
{{$root := .RootID}}
{{$descendants := .Node.Descendants}}
<div class="py-2">
    <div class="flex items-center justify-between mb-2 px-1">
        <div>
            <a href="{{base}}/submissions/{{.Node.Submission.ID}}" class="text-sm font-medium text-indigo-600 hover:text-indigo-500">{{.Node.Submission.WorkflowName}}</a>
            <span class="ml-2 text-xs text-gray-400 font-mono">{{.Node.Submission.ID}}</span>
        </div>
        <div class="flex items-center space-x-2">
            <span class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium text-white"
                  style="{{statePillGradient .Node.Submission.State.String}}">
                {{.Node.Submission.State}}
            </span>
            <span class="text-xs text-gray-500">
                {{.Node.TaskSummary.Success}}/{{.Node.TaskSummary.Total}} tasks{{$dtotal := subworkflowDescendantTotal $descendants}}{{if gt $dtotal 0}}
                <span class="text-gray-400">(+{{$dtotal}} in sub-workflows)</span>{{end}}
            </span>
        </div>
    </div>
    <table class="min-w-full divide-y divide-gray-200 text-sm">
        <thead class="bg-gray-100">
            <tr>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Step</th>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Status</th>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Executor</th>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Queue</th>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Run</th>
                <th class="px-3 py-2 text-left text-xs font-medium text-gray-500 uppercase tracking-wider"></th>
            </tr>
        </thead>
        <tbody class="bg-white divide-y divide-gray-100">
            {{range .Node.Tasks}}
            {{$isSub := isExpandableSubworkflowProxy .}}
            <tr class="hover:bg-gray-50{{if $isSub}} cursor-pointer{{end}}"
                {{if $isSub}}
                onclick="document.getElementById('sw-row-{{.ID}}').classList.toggle('hidden')"
                hx-get="{{base}}/submissions/{{$root}}/tasks/{{.ID}}/children"
                hx-trigger="click once"
                hx-target="#sw-content-{{.ID}}"
                hx-swap="innerHTML"
                {{end}}>
                <td class="px-3 py-2 whitespace-nowrap">
                    <div class="flex items-center">
                        <div class="w-2.5 h-2.5 rounded-full mr-2 {{stateDotColor .State.String}}"></div>
                        <span class="font-medium text-gray-900">{{.StepID}}</span>
                        {{if $isSub}}<span class="ml-1 text-xs text-indigo-500">(sub-workflow &#9656;)</span>{{end}}
                    </div>
                </td>
                <td class="px-3 py-2 whitespace-nowrap text-gray-500">{{.State}}</td>
                <td class="px-3 py-2 whitespace-nowrap text-gray-500">{{.ExecutorType}}</td>
                <td class="px-3 py-2 whitespace-nowrap text-gray-500">{{taskQueueDisplay .}}</td>
                <td class="px-3 py-2 whitespace-nowrap text-gray-500">{{taskRunDisplay .}}</td>
                <td class="px-3 py-2 whitespace-nowrap text-gray-500">
                    {{if $isSub}}{{$dn := index $descendants .ID}}{{if gt $dn 0}}<span class="text-gray-400">+{{$dn}} in sub-workflows</span>{{end}}{{end}}
                    <a href="{{base}}/submissions/{{$root}}/tasks/{{.ID}}/logs" class="text-indigo-600 hover:text-indigo-500 ml-2">Logs</a>
                </td>
            </tr>
            {{if $isSub}}
            <tr id="sw-row-{{.ID}}" class="hidden">
                <td colspan="6" class="p-0 border-t-0">
                    <div id="sw-content-{{.ID}}" class="bg-gray-50 border-l-2 border-indigo-200 ml-4 pl-3 py-1">
                        <span class="text-xs text-gray-400">Loading…</span>
                    </div>
                </td>
            </tr>
            {{end}}
            {{else}}
            <tr><td colspan="6" class="px-3 py-2 text-gray-400 text-center">No tasks</td></tr>
            {{end}}
        </tbody>
    </table>
</div>
{{end}}
{{end}}`,

	// Timing panel component (#226): submission-level wall/scheduling/compute
	// aggregates, critical path and per-task queue/run bars, backed by the
	// exact math GET /api/v1/submissions/{id}/timing exposes
	// (internal/timing.BuildReport). Rendered both inline on initial page
	// load and as the HandleSubmissionTimingPanel HTMX fragment (the
	// "include sub-workflows" toggle re-fetches and swaps this whole block).
	// Data: {SubmissionID string, Report *timing.Report (may be nil),
	// IncludeChildren bool, TimingBars []timingBarRow}.
	"components/timing_panel": `{{define "timing_panel"}}
<div id="timing-panel-{{.SubmissionID}}" class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
    <div class="px-4 py-5 sm:px-6 flex items-center justify-between">
        <h3 class="text-lg leading-6 font-medium text-gray-900">Timing</h3>
        {{if .Report}}
        <button hx-get="{{base}}/submissions/{{.SubmissionID}}/timing-panel?include_children={{if .IncludeChildren}}false{{else}}true{{end}}"
                hx-target="#timing-panel-{{.SubmissionID}}"
                hx-swap="outerHTML"
                class="inline-flex items-center px-3 py-1 text-xs border border-gray-300 rounded text-gray-700 bg-white hover:bg-gray-50">
            {{if .IncludeChildren}}Hide sub-workflow trees{{else}}Include sub-workflow trees{{end}}
        </button>
        {{end}}
    </div>
    {{if not .Report}}
    <div class="border-t border-gray-200 px-4 py-4 text-sm text-gray-500">Timing data unavailable.</div>
    {{else}}
    <div class="border-t border-gray-200 px-4 py-4">
        <dl class="grid grid-cols-2 sm:grid-cols-4 gap-4 mb-4">
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Wall</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{fmtSecs .Report.Submission.WallS}}</dd>
            </div>
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Scheduling</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{fmtSecs .Report.Submission.SchedulingS}}</dd>
            </div>
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Compute</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{printf "%.1fs" .Report.Submission.ComputeS}}</dd>
            </div>
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Critical Path</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{fmtSecs .Report.Submission.CriticalPathS}}</dd>
            </div>
            {{if .Report.Submission.PrestageS}}
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Prestage</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{fmtSecs .Report.Submission.PrestageS}}</dd>
            </div>
            {{end}}
            {{if .Report.Submission.PoststageS}}
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Poststage</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{fmtSecs .Report.Submission.PoststageS}}</dd>
            </div>
            {{end}}
            <div>
                <dt class="text-xs font-medium text-gray-500 uppercase">Queue (sum)</dt>
                <dd class="mt-1 text-lg font-semibold text-gray-900">{{printf "%.1fs" .Report.Submission.QueueS}}</dd>
            </div>
        </dl>

        {{if gt (len .TimingBars) 0}}
        <div class="space-y-1.5">
            {{range .TimingBars}}
            <div class="flex items-center text-xs">
                <div class="w-40 truncate pr-2 text-gray-600" title="{{.StepID}} ({{.TaskID}})">
                    {{.StepID}}{{if eq .Kind "subworkflow"}} <span class="text-indigo-500">(sub-wf)</span>{{end}}
                </div>
                <div class="flex-1 h-4 bg-gray-100 rounded overflow-hidden flex">
                    {{if gt .QueuePct 0}}<div class="h-full bg-amber-400" style="width: {{.QueuePct}}%" title="queue: {{fmtSecs .QueueS}}"></div>{{end}}
                    {{if gt .RunPct 0}}<div class="h-full bg-blue-500" style="width: {{.RunPct}}%" title="run: {{fmtSecs .RunS}}"></div>{{end}}
                </div>
                <div class="w-32 pl-2 text-gray-500 text-right">
                    {{if .QueueS}}q {{fmtSecs .QueueS}}{{end}}{{if .RunS}} / r {{fmtSecs .RunS}}{{end}}
                </div>
            </div>
            {{end}}
        </div>
        <div class="flex items-center gap-4 mt-3 text-xs text-gray-500">
            <div class="flex items-center"><div class="w-3 h-3 rounded mr-1 bg-amber-400"></div>Queue</div>
            <div class="flex items-center"><div class="w-3 h-3 rounded mr-1 bg-blue-500"></div>Run</div>
        </div>
        {{else}}
        <div class="text-sm text-gray-500">No task timing to show yet.</div>
        {{end}}

        {{if .Report.Children}}
        <div class="mt-6 space-y-4 border-t border-gray-100 pt-4">
            <h4 class="text-xs font-semibold text-gray-500 uppercase tracking-wider">Sub-workflow trees</h4>
            {{range .Report.Children}}
            {{template "timing_panel" dict "SubmissionID" .Submission.ID "Report" . "IncludeChildren" true "TimingBars" (buildTimingBars .)}}
            {{end}}
        </div>
        {{end}}
    </div>
    {{end}}
</div>
{{end}}`,

	"login": `{{define "content"}}
<div class="min-h-screen flex items-center justify-center bg-gray-50 py-12 px-4 sm:px-6 lg:px-8">
    <div class="max-w-md w-full space-y-8">
        <div>
            <h2 class="mt-6 text-center text-3xl font-extrabold text-gray-900">
                GoWe Workflow Engine
            </h2>
            <p class="mt-2 text-center text-sm text-gray-600">
                Sign in with your BV-BRC account
            </p>
        </div>
        {{if .Error}}
        <div class="rounded-md bg-red-50 p-4">
            <div class="text-sm text-red-700">{{.Error}}</div>
        </div>
        {{end}}
        <form class="mt-8 space-y-6" action="{{base}}/login" method="POST">
            <div class="rounded-md shadow-sm -space-y-px">
                <div>
                    <label for="username" class="sr-only">Username</label>
                    <input id="username" name="username" type="text" required
                           class="appearance-none rounded-none relative block w-full px-3 py-2 border border-gray-300 placeholder-gray-500 text-gray-900 rounded-t-md focus:outline-none focus:ring-indigo-500 focus:border-indigo-500 focus:z-10 sm:text-sm"
                           placeholder="BV-BRC Username">
                </div>
                <div>
                    <label for="password" class="sr-only">Password</label>
                    <input id="password" name="password" type="password" required
                           class="appearance-none rounded-none relative block w-full px-3 py-2 border border-gray-300 placeholder-gray-500 text-gray-900 rounded-b-md focus:outline-none focus:ring-indigo-500 focus:border-indigo-500 focus:z-10 sm:text-sm"
                           placeholder="Password">
                </div>
            </div>
            <div>
                <button type="submit"
                        class="group relative w-full flex justify-center py-2 px-4 border border-transparent text-sm font-medium rounded-md text-white bg-indigo-600 hover:bg-indigo-700 focus:outline-none focus:ring-2 focus:ring-offset-2 focus:ring-indigo-500">
                    Sign in
                </button>
            </div>
        </form>
    </div>
</div>
{{end}}`,

	"dashboard": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-8">
        <h1 class="text-2xl font-semibold text-gray-900">Dashboard</h1>
        <p class="mt-1 text-sm text-gray-500">Welcome back, {{.Session.Username}}</p>
    </div>

    <!-- Stats -->
    <div class="grid grid-cols-1 gap-5 sm:grid-cols-2 lg:grid-cols-4 mb-8">
        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-gray-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12h6m-6 4h6m2 5H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Total Workflows</dt>
                            <dd class="text-lg font-semibold text-gray-900">{{.WorkflowCount}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>
        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-blue-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 10V3L4 14h7v7l9-11h-7z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Running Now</dt>
                            <dd class="text-lg font-semibold text-blue-600">{{.Stats.Running}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>
        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-green-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m6 2a9 9 0 11-18 0 9 9 0 0118 0z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Completed <span class="text-xs text-gray-400">24h</span></dt>
                            <dd class="text-lg font-semibold text-green-600">{{.Stats.Completed}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>
        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-red-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Failed <span class="text-xs text-gray-400">24h</span></dt>
                            <dd class="text-lg font-semibold text-red-600">{{.Stats.Failed}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>
    </div>

    <div class="grid grid-cols-1 lg:grid-cols-2 gap-8">
        <!-- Recent Workflows -->
        <div class="bg-white shadow rounded-lg">
            <div class="px-4 py-5 border-b border-gray-200 sm:px-6">
                <div class="flex justify-between items-center">
                    <h3 class="text-lg leading-6 font-medium text-gray-900">Recent Workflows</h3>
                    <a href="{{base}}/workflows" class="text-sm text-indigo-600 hover:text-indigo-500">View all</a>
                </div>
            </div>
            <ul class="divide-y divide-gray-200">
                {{range .RecentWorkflows}}
                <li>
                    <a href="{{base}}/workflows/{{.ID}}" class="block hover:bg-gray-50 px-4 py-4">
                        <div class="flex items-center justify-between">
                            <p class="text-sm font-medium text-indigo-600 truncate">{{.Name}}</p>
                            <p class="text-xs text-gray-500">{{formatTime .CreatedAt}}</p>
                        </div>
                        <p class="mt-1 text-sm text-gray-500 truncate">{{.Description}}</p>
                    </a>
                </li>
                {{else}}
                <li class="px-4 py-4 text-sm text-gray-500">No workflows yet</li>
                {{end}}
            </ul>
        </div>

        <!-- Recent Submissions -->
        <div class="bg-white shadow rounded-lg">
            <div class="px-4 py-5 border-b border-gray-200 sm:px-6">
                <div class="flex justify-between items-center">
                    <h3 class="text-lg leading-6 font-medium text-gray-900">Recent Submissions</h3>
                    <a href="{{base}}/submissions" class="text-sm text-indigo-600 hover:text-indigo-500">View all</a>
                </div>
            </div>
            <ul class="divide-y divide-gray-200">
                {{range .RecentSubmissions}}
                <li>
                    <a href="{{base}}/submissions/{{.ID}}" class="block hover:bg-gray-50 px-4 py-4">
                        <div class="flex items-center justify-between">
                            <p class="text-sm font-medium text-gray-900 truncate">{{.WorkflowName}}</p>
                            <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium
                                {{if eq (stateColor .State.String) "green"}}bg-green-100 text-green-800{{end}}
                                {{if eq (stateColor .State.String) "blue"}}bg-blue-100 text-blue-800{{end}}
                                {{if eq (stateColor .State.String) "yellow"}}bg-yellow-100 text-yellow-800{{end}}
                                {{if eq (stateColor .State.String) "red"}}bg-red-100 text-red-800{{end}}
                                {{if eq (stateColor .State.String) "gray"}}bg-gray-100 text-gray-800{{end}}
                            ">
                                {{.State}}
                            </span>
                        </div>
                        <p class="mt-1 text-xs text-gray-500">{{formatTime .CreatedAt}}</p>
                    </a>
                </li>
                {{else}}
                <li class="px-4 py-4 text-sm text-gray-500">No submissions yet</li>
                {{end}}
            </ul>
        </div>
    </div>

    <!-- Quick Actions -->
    <div class="mt-8">
        <h3 class="text-lg font-medium text-gray-900 mb-4">Quick Actions</h3>
        <div class="flex space-x-4">
            <a href="{{base}}/workflows/new" class="inline-flex items-center px-4 py-2 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                Create Workflow
            </a>
            <a href="{{base}}/submissions/new" class="inline-flex items-center px-4 py-2 border border-gray-300 text-sm font-medium rounded-md shadow-sm text-gray-700 bg-white hover:bg-gray-50">
                Submit Job
            </a>
        </div>
    </div>
</div>
{{end}}`,

	"error": `{{define "content"}}
<div class="min-h-screen flex items-center justify-center">
    <div class="text-center">
        <h1 class="text-4xl font-bold text-gray-900 mb-4">Error</h1>
        <p class="text-gray-600 mb-8">{{.Message}}</p>
        <a href="{{base}}/" class="text-indigo-600 hover:text-indigo-500">Return to Dashboard</a>
    </div>
</div>
{{end}}`,

	"workflows/list": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="flex justify-between items-center mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Workflows</h1>
        <a href="{{base}}/workflows/new" class="inline-flex items-center px-4 py-2 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
            Create Workflow
        </a>
    </div>

    <!-- Filters -->
    <div class="bg-white shadow rounded-lg p-4 mb-6">
        <form method="GET" class="flex flex-wrap items-end gap-4">
            <!-- Search -->
            <div class="flex-1 min-w-[200px]">
                <label class="block text-xs font-medium text-gray-500 mb-1">Search</label>
                <input type="text" name="search" value="{{.SearchQuery}}" placeholder="Name or ID..."
                       class="block w-full rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
            </div>
            <!-- Class Filter -->
            <div>
                <label class="block text-xs font-medium text-gray-500 mb-1">Type</label>
                <div class="flex space-x-1">
                    <a href="{{base}}/workflows?limit={{.Pagination.Limit}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if not .ClassFilter}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        All
                    </a>
                    <a href="{{base}}/workflows?class=Workflow&amp;limit={{.Pagination.Limit}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .ClassFilter "Workflow"}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Workflows
                    </a>
                    <a href="{{base}}/workflows?class=Tool&amp;limit={{.Pagination.Limit}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .ClassFilter "Tool"}}bg-purple-100 text-purple-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Tools
                    </a>
                    <a href="{{base}}/workflows?label=executor:bvbrc&amp;limit={{.Pagination.Limit}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if hasLabel .LabelFilters "executor:bvbrc"}}bg-green-100 text-green-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        BV-BRC
                    </a>
                </div>
            </div>
            <!-- Hidden fields to preserve filters -->
            {{with .ClassFilter}}<input type="hidden" name="class" value="{{.}}">{{end}}
            <button type="submit"
                    class="inline-flex items-center px-4 py-1.5 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                Search
            </button>
            {{if or .SearchQuery .ClassFilter .LabelFilters}}
            <a href="{{base}}/workflows"
               class="inline-flex items-center px-3 py-1.5 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
                Clear
            </a>
            {{end}}
        </form>
        {{if .LabelVocab}}
        <div class="mt-3 flex flex-wrap gap-2">
            <span class="text-xs font-medium text-gray-500 self-center">Labels:</span>
            {{range .LabelVocab}}
            {{$lbl := printf "%s:%s" .Key .Value}}
            <a href="{{base}}/workflows?label={{urlquery $lbl}}{{with $.SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with $.ClassFilter}}&amp;class={{.}}{{end}}"
               class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium border {{if index $.ActiveLabels $lbl}}ring-2 ring-indigo-500 {{labelColor .Color}} {{labelBorderColor .Color}}{{else}}{{labelColor .Color}} {{labelBorderColor .Color}} hover:ring-1 hover:ring-gray-400{{end}}">
                {{.Key}}: {{.Value}}
            </a>
            {{end}}
        </div>
        {{end}}
    </div>

    <!-- Top Pagination -->
    <div class="mb-4">{{template "pagination" .Pagination}}</div>

    <div class="bg-white shadow overflow-hidden sm:rounded-md">
        <ul class="divide-y divide-gray-200">
            {{range .Workflows}}
            <li id="workflow-{{.ID}}">
                <div class="px-4 py-4 sm:px-6 hover:bg-gray-50">
                    <div class="flex items-center justify-between">
                        <a href="{{base}}/workflows/{{.ID}}" class="flex-1">
                            <div class="flex items-center">
                                <p class="text-sm font-medium text-indigo-600 truncate">{{.Name}}</p>
                                <span class="ml-2 inline-flex items-center px-2 py-0.5 rounded text-xs font-medium {{classBadgeColor .Class}}">
                                    {{classBadge .Class}}
                                </span>
                            </div>
                            {{if .Labels}}
                            <div class="mt-1 flex flex-wrap gap-1">
                                {{range $k, $v := .Labels}}
                                <span class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium bg-gray-100 text-gray-700">{{$k}}: {{$v}}</span>
                                {{end}}
                            </div>
                            {{end}}
                            <p class="mt-1 text-sm text-gray-500">{{.Description}}</p>
                        </a>
                        <div class="ml-4 flex items-center space-x-2">
                            <a href="{{base}}/submissions/new?workflow_id={{.ID}}"
                               class="inline-flex items-center px-3 py-1 border border-gray-300 text-xs font-medium rounded text-gray-700 bg-white hover:bg-gray-50">
                                Submit
                            </a>
                            <a href="{{base}}/workflows/{{.ID}}/edit"
                               class="inline-flex items-center px-3 py-1 border border-gray-300 text-xs font-medium rounded text-gray-700 bg-white hover:bg-gray-50">
                                Edit
                            </a>
                            <button hx-delete="{{base}}/workflows/{{.ID}}"
                                    hx-target="#workflow-{{.ID}}"
                                    hx-swap="outerHTML"
                                    hx-confirm="Are you sure you want to delete this workflow?"
                                    class="inline-flex items-center px-3 py-1 border border-red-300 text-xs font-medium rounded text-red-700 bg-white hover:bg-red-50">
                                Delete
                            </button>
                        </div>
                    </div>
                    <div class="mt-2 flex items-center text-sm text-gray-500">
                        <span>CWL {{.CWLVersion}}</span>
                        <span class="mx-2">•</span>
                        <span>{{len .Steps}} steps</span>
                        <span class="mx-2">•</span>
                        <span>Created {{formatTime .CreatedAt}}</span>
                        {{if .CreatedBy}}
                        <span class="mx-2">•</span>
                        <span title="Created by">{{.CreatedBy}}</span>
                        {{end}}
                        {{if .ContentHash}}
                        <span class="mx-2">•</span>
                        <span class="font-mono" title="{{.ContentHash}}">{{prefix .ContentHash 12}}</span>
                        {{end}}
                    </div>
                </div>
            </li>
            {{else}}
            <li class="px-4 py-8 text-center text-gray-500">
                {{if or $.SearchQuery $.ClassFilter}}
                No workflows match your filters. <a href="{{base}}/workflows" class="text-indigo-600 hover:text-indigo-500">Clear filters</a>
                {{else}}
                No workflows found. <a href="{{base}}/workflows/new" class="text-indigo-600 hover:text-indigo-500">Create one</a>
                {{end}}
            </li>
            {{end}}
        </ul>
    </div>

    <!-- Bottom Pagination -->
    <div class="mt-4">{{template "pagination" .Pagination}}</div>
</div>
{{end}}`,

	"workflows/detail": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <div class="flex items-center justify-between">
            <div>
                <h1 class="text-2xl font-semibold text-gray-900">{{.Workflow.Name}}</h1>
                <p class="mt-1 text-sm text-gray-500">{{.Workflow.Description}}</p>
            </div>
            <div class="flex space-x-2">
                <a href="{{base}}/workflows/{{.Workflow.ID}}/edit"
                   class="inline-flex items-center px-4 py-2 border border-gray-300 text-sm font-medium rounded-md shadow-sm text-gray-700 bg-white hover:bg-gray-50">
                    Edit
                </a>
                <a href="{{base}}/submissions/new?workflow_id={{.Workflow.ID}}"
                   class="inline-flex items-center px-4 py-2 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                    Submit
                </a>
            </div>
        </div>
    </div>

    <div class="bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Workflow Details</h3>
        </div>
        <div class="border-t border-gray-200">
            <dl>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">ID</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2 font-mono">{{.Workflow.ID}}</dd>
                </div>
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Type</dt>
                    <dd class="mt-1 text-sm sm:mt-0 sm:col-span-2">
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium {{classBadgeColor .Workflow.Class}}">
                            {{classBadge .Workflow.Class}}
                        </span>
                        {{if isTool .Workflow.Class}}
                        <span class="ml-2 text-gray-500">(auto-wrapped as single-step workflow)</span>
                        {{end}}
                    </dd>
                </div>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">CWL Version</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.Workflow.CWLVersion}}</dd>
                </div>
                {{if .Workflow.ContentHash}}
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Content Hash</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2 font-mono">{{.Workflow.ContentHash}}</dd>
                </div>
                {{end}}
                {{if .Workflow.Labels}}
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Labels</dt>
                    <dd class="mt-1 text-sm sm:mt-0 sm:col-span-2">
                        <div class="flex flex-wrap gap-2">
                            {{range $k, $v := .Workflow.Labels}}
                            <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-gray-100 text-gray-700 border border-gray-300">
                                {{$k}}: {{$v}}
                            </span>
                            {{end}}
                        </div>
                    </dd>
                </div>
                {{end}}
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Created</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{formatTime .Workflow.CreatedAt}}{{if .Workflow.CreatedBy}} by {{.Workflow.CreatedBy}}{{end}}</dd>
                </div>
            </dl>
        </div>
    </div>

    <!-- Inputs -->
    <div class="mt-6 bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Inputs ({{len .Workflow.Inputs}})</h3>
        </div>
        <div class="border-t border-gray-200">
            <table class="min-w-full divide-y divide-gray-200">
                <thead class="bg-gray-50">
                    <tr>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Name</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Type</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Required</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Default</th>
                    </tr>
                </thead>
                <tbody class="bg-white divide-y divide-gray-200">
                    {{range .Workflow.Inputs}}
                    <tr>
                        <td class="px-6 py-4 whitespace-nowrap text-sm font-medium text-gray-900">{{.ID}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500 font-mono">{{.Type}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">
                            {{if .Required}}<span class="text-red-600">Yes</span>{{else}}No{{end}}
                        </td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500 font-mono">{{if .Default}}{{.Default}}{{else}}-{{end}}</td>
                    </tr>
                    {{else}}
                    <tr>
                        <td colspan="4" class="px-6 py-4 text-sm text-gray-500 text-center">No inputs defined</td>
                    </tr>
                    {{end}}
                </tbody>
            </table>
        </div>
    </div>

    <!-- Visual DAG -->
    {{if .Workflow.Steps}}
    <div class="mt-6 bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Workflow Graph</h3>
        </div>
        <div class="border-t border-gray-200">
            <div id="dag-container"></div>
        </div>
    </div>
    <script>
    (function() {
        function mountDag() {
            var el = document.getElementById('dag-container');
            if (!el || el.__vue_app__) return;
            var steps = {{toJSON .Workflow.Steps}};
            if (typeof Vue !== 'undefined' && typeof DagEditor !== 'undefined') {
                var app = Vue.createApp({
                    components: { DagEditor: DagEditor },
                    data: function() {
                        return { steps: steps };
                    },
                    template: '<DagEditor :steps="steps" :readonly="true" />'
                });
                app.mount(el);
            }
        }
        if (document.readyState === 'loading') {
            document.addEventListener('DOMContentLoaded', mountDag);
        } else {
            mountDag();
        }
    })();
    </script>
    {{end}}

    <!-- Steps List -->
    <div class="mt-6 bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Steps ({{len .Workflow.Steps}})</h3>
        </div>
        <div class="border-t border-gray-200">
            <ul class="divide-y divide-gray-200">
                {{range .Workflow.Steps}}
                <li class="px-4 py-4">
                    <div class="flex items-center justify-between">
                        <div>
                            <p class="text-sm font-medium text-gray-900">{{.ID}}</p>
                            {{if .ToolRef}}
                            <p class="text-sm text-gray-500">Tool: {{.ToolRef}}</p>
                            {{end}}
                            {{if .Hints}}
                                {{if .Hints.BVBRCAppID}}
                                <p class="text-sm text-gray-500">BV-BRC App: {{.Hints.BVBRCAppID}}</p>
                                {{end}}
                                {{if .Hints.ExecutorType}}
                                <p class="text-sm text-gray-500">Executor: {{.Hints.ExecutorType}}</p>
                                {{end}}
                            {{end}}
                        </div>
                        {{if .DependsOn}}
                        <div class="text-sm text-gray-500">
                            Depends on: {{range $i, $dep := .DependsOn}}{{if $i}}, {{end}}{{$dep}}{{end}}
                        </div>
                        {{end}}
                    </div>
                </li>
                {{else}}
                <li class="px-4 py-4 text-sm text-gray-500 text-center">No steps defined</li>
                {{end}}
            </ul>
        </div>
    </div>

    <!-- Raw CWL -->
    <div class="mt-6 bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Raw CWL</h3>
        </div>
        <div class="border-t border-gray-200 p-4">
            <pre class="bg-gray-900 text-gray-100 p-4 rounded-lg overflow-x-auto text-sm"><code>{{.Workflow.RawCWL}}</code></pre>
        </div>
    </div>
</div>
{{end}}`,

	"workflows/create": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Create Workflow</h1>
        <p class="mt-1 text-sm text-gray-500">Upload or paste a CWL workflow definition</p>
    </div>

    {{if .Error}}
    <div class="rounded-md bg-red-50 p-4 mb-6">
        <div class="text-sm text-red-700">{{.Error}}</div>
    </div>
    {{end}}

    <form id="create-workflow-form" class="space-y-6">
        <div class="bg-white shadow sm:rounded-lg">
            <div class="px-4 py-5 sm:p-6">
                <div class="space-y-6">
                    <div>
                        <label for="name" class="block text-sm font-medium text-gray-700">Workflow Name</label>
                        <input type="text" name="name" id="name"
                               class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm"
                               placeholder="My Workflow">
                    </div>

                    <div>
                        <label for="description" class="block text-sm font-medium text-gray-700">Description</label>
                        <textarea name="description" id="description" rows="3"
                                  class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm"
                                  placeholder="Optional description"></textarea>
                    </div>

                    <div>
                        <label class="block text-sm font-medium text-gray-700">CWL Definition</label>
                        <div class="mt-1">
                            <textarea name="cwl" id="cwl" rows="20"
                                      class="block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono"
                                      placeholder="Paste CWL YAML or JSON here..."></textarea>
                        </div>
                        <p class="mt-2 text-sm text-gray-500">Paste your CWL workflow definition above, or use the API to upload a file.</p>
                    </div>
                </div>
            </div>
            <div class="px-4 py-3 bg-gray-50 text-right sm:px-6">
                <a href="{{base}}/workflows" class="inline-flex justify-center py-2 px-4 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50 mr-3">
                    Cancel
                </a>
                <button type="submit" id="create-workflow-btn" class="inline-flex justify-center py-2 px-4 border border-transparent shadow-sm text-sm font-medium rounded-md text-white bg-indigo-600 hover:bg-indigo-700 focus:outline-none focus:ring-2 focus:ring-offset-2 focus:ring-indigo-500">
                    Create Workflow
                </button>
            </div>
        </div>
    </form>
    <script>
    document.getElementById('create-workflow-form').addEventListener('submit', async function(e) {
        e.preventDefault();
        const btn = document.getElementById('create-workflow-btn');
        btn.disabled = true;
        btn.textContent = 'Creating...';

        const body = {
            name: document.getElementById('name').value,
            description: document.getElementById('description').value,
            cwl: document.getElementById('cwl').value
        };

        try {
            const resp = await fetch('{{base}}/api/v1/workflows', {
                method: 'POST',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify(body)
            });
            const data = await resp.json();
            if (resp.ok && data.data && data.data.id) {
                window.location.href = '{{base}}/workflows/' + data.data.id;
            } else {
                const msg = (data.error && data.error.message) || 'Failed to create workflow';
                GoWe.Toast.error(msg);
                btn.disabled = false;
                btn.textContent = 'Create Workflow';
            }
        } catch (err) {
            GoWe.Toast.error('Request failed: ' + err.message);
            btn.disabled = false;
            btn.textContent = 'Create Workflow';
        }
    });
    </script>
</div>
{{end}}`,

	"workflows/edit": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Edit Workflow</h1>
        <p class="mt-1 text-sm text-gray-500">Modify the CWL definition for <strong>{{.Workflow.Name}}</strong></p>
    </div>

    <form id="edit-workflow-form" class="space-y-6">
        <div class="bg-white shadow sm:rounded-lg">
            <div class="px-4 py-5 sm:p-6">
                <div class="space-y-6">
                    <div>
                        <label for="name" class="block text-sm font-medium text-gray-700">Workflow Name</label>
                        <input type="text" name="name" id="name"
                               value="{{.Workflow.Name}}"
                               class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm">
                    </div>

                    <div>
                        <label for="description" class="block text-sm font-medium text-gray-700">Description</label>
                        <textarea name="description" id="description" rows="3"
                                  class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm"
                                  >{{.Workflow.Description}}</textarea>
                    </div>

                    <div>
                        <label class="block text-sm font-medium text-gray-700">CWL Definition</label>
                        <div class="mt-1">
                            <textarea name="cwl" id="cwl" rows="30"
                                      class="block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono"
                                      >{{.Workflow.RawCWL}}</textarea>
                        </div>
                        <p class="mt-2 text-sm text-gray-500">Edit the CWL definition above. The workflow will be re-parsed and validated on save.</p>
                    </div>
                </div>
            </div>
            <div class="px-4 py-3 bg-gray-50 text-right sm:px-6">
                <a href="{{base}}/workflows/{{.Workflow.ID}}" class="inline-flex justify-center py-2 px-4 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50 mr-3">
                    Cancel
                </a>
                <button type="submit" id="save-workflow-btn" class="inline-flex justify-center py-2 px-4 border border-transparent shadow-sm text-sm font-medium rounded-md text-white bg-indigo-600 hover:bg-indigo-700 focus:outline-none focus:ring-2 focus:ring-offset-2 focus:ring-indigo-500">
                    Save Changes
                </button>
            </div>
        </div>
    </form>
    <script>
    document.getElementById('edit-workflow-form').addEventListener('submit', async function(e) {
        e.preventDefault();
        const btn = document.getElementById('save-workflow-btn');
        btn.disabled = true;
        btn.textContent = 'Saving...';

        const body = {
            name: document.getElementById('name').value,
            description: document.getElementById('description').value,
            cwl: document.getElementById('cwl').value
        };

        try {
            const resp = await fetch('{{base}}/api/v1/workflows/{{.Workflow.ID}}', {
                method: 'PUT',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify(body)
            });
            const data = await resp.json();
            if (resp.ok) {
                window.location.href = '{{base}}/workflows/{{.Workflow.ID}}';
            } else {
                const msg = (data.error && data.error.message) || 'Failed to update workflow';
                GoWe.Toast.error(msg);
                btn.disabled = false;
                btn.textContent = 'Save Changes';
            }
        } catch (err) {
            GoWe.Toast.error('Request failed: ' + err.message);
            btn.disabled = false;
            btn.textContent = 'Save Changes';
        }
    });
    </script>
</div>
{{end}}`,

	"submissions/list": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="flex justify-between items-center mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Submissions</h1>
        <div class="flex items-center space-x-2">
            <!-- View toggle -->
            <div class="inline-flex rounded-md shadow-sm">
                <a href="?view=cards{{with .StateFilter}}&amp;state={{.}}{{end}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                   class="inline-flex items-center px-3 py-2 text-sm font-medium rounded-l-md border {{if eq .ViewMode "cards"}}bg-indigo-50 text-indigo-700 border-indigo-300{{else}}bg-white text-gray-700 border-gray-300 hover:bg-gray-50{{end}}" title="Card view">
                    <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 6a2 2 0 012-2h2a2 2 0 012 2v2a2 2 0 01-2 2H6a2 2 0 01-2-2V6zm10 0a2 2 0 012-2h2a2 2 0 012 2v2a2 2 0 01-2 2h-2a2 2 0 01-2-2V6zM4 16a2 2 0 012-2h2a2 2 0 012 2v2a2 2 0 01-2 2H6a2 2 0 01-2-2v-2zm10 0a2 2 0 012-2h2a2 2 0 012 2v2a2 2 0 01-2 2h-2a2 2 0 01-2-2v-2z" /></svg>
                </a>
                <a href="?view=table{{with .StateFilter}}&amp;state={{.}}{{end}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                   class="inline-flex items-center px-3 py-2 text-sm font-medium rounded-r-md border-t border-r border-b {{if eq .ViewMode "table"}}bg-indigo-50 text-indigo-700 border-indigo-300{{else}}bg-white text-gray-700 border-gray-300 hover:bg-gray-50{{end}}" title="Table view">
                    <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 6h16M4 10h16M4 14h16M4 18h16" /></svg>
                </a>
            </div>
            <a href="{{base}}/submissions/export?format=csv{{with .StateFilter}}&amp;state={{.}}{{end}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}&amp;view={{.ViewMode}}"
               class="inline-flex items-center px-3 py-2 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
                <svg class="h-4 w-4 mr-1" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 10v6m0 0l-3-3m3 3l3-3m2 8H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
                </svg>
                Export CSV
            </a>
            <a href="{{base}}/submissions/new" class="inline-flex items-center px-4 py-2 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                New Submission
            </a>
        </div>
    </div>

    <!-- Filters -->
    <div class="bg-white shadow rounded-lg p-4 mb-6">
        <form method="GET" class="flex flex-wrap items-end gap-4">
            <!-- Search -->
            <div class="flex-1 min-w-[200px]">
                <label class="block text-xs font-medium text-gray-500 mb-1">Search</label>
                <input type="text" name="search" value="{{.SearchQuery}}" placeholder="Workflow name or submission ID..."
                       class="block w-full rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
            </div>
            <!-- State Filter -->
            <div>
                <label class="block text-xs font-medium text-gray-500 mb-1">Status</label>
                <div class="flex space-x-1">
                    <a href="{{base}}/submissions?view={{.ViewMode}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if not .StateFilter}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        All
                    </a>
                    <a href="{{base}}/submissions?state=PENDING&amp;view={{.ViewMode}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "PENDING"}}bg-yellow-100 text-yellow-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Pending
                    </a>
                    <a href="{{base}}/submissions?state=RUNNING&amp;view={{.ViewMode}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "RUNNING"}}bg-blue-100 text-blue-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Running
                    </a>
                    <a href="{{base}}/submissions?state=COMPLETED&amp;view={{.ViewMode}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "COMPLETED"}}bg-green-100 text-green-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Completed
                    </a>
                    <a href="{{base}}/submissions?state=FAILED&amp;view={{.ViewMode}}{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}{{with .DateStart}}&amp;date_start={{.}}{{end}}{{with .DateEnd}}&amp;date_end={{.}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "FAILED"}}bg-red-100 text-red-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Failed
                    </a>
                </div>
            </div>

            <!-- Date Range Filter -->
            <div class="flex items-end space-x-2">
                <div>
                    <label for="date_start" class="block text-xs font-medium text-gray-500 mb-1">From</label>
                    <input type="date" id="date_start" name="date_start" value="{{.DateStart}}"
                           class="block w-36 px-2 py-1 text-sm border-gray-300 rounded-md focus:ring-indigo-500 focus:border-indigo-500">
                </div>
                <div>
                    <label for="date_end" class="block text-xs font-medium text-gray-500 mb-1">To</label>
                    <input type="date" id="date_end" name="date_end" value="{{.DateEnd}}"
                           class="block w-36 px-2 py-1 text-sm border-gray-300 rounded-md focus:ring-indigo-500 focus:border-indigo-500">
                </div>
                {{if .StateFilter}}<input type="hidden" name="state" value="{{.StateFilter}}">{{end}}
                {{if .SearchQuery}}<input type="hidden" name="search" value="{{.SearchQuery}}">{{end}}
                <input type="hidden" name="view" value="{{.ViewMode}}">
                <button type="submit" class="px-3 py-1 text-sm bg-gray-100 text-gray-700 rounded-md hover:bg-gray-200">
                    Filter
                </button>
                {{if or .SearchQuery .DateStart .DateEnd .StateFilter}}
                <a href="{{base}}/submissions?view={{.ViewMode}}" class="px-3 py-1 text-sm text-gray-500 hover:text-gray-700">
                    Clear all
                </a>
                {{end}}
            </div>
        </form>
    </div>

    <!-- Top Pagination -->
    <div class="mb-4">{{template "pagination" .Pagination}}</div>

    {{if eq .ViewMode "table"}}
    <!-- Table View -->
    <div class="bg-white shadow rounded-lg overflow-hidden">
        <table class="min-w-full divide-y divide-gray-200">
            <thead class="bg-gray-50">
                <tr>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">
                        <a href="?sort=workflow_name&amp;dir={{if and (eq .SortBy "workflow_name") (eq .SortDir "asc")}}desc{{else}}asc{{end}}&amp;limit={{.Pagination.Limit}}{{.FilterBase}}"
                           class="flex items-center hover:text-gray-700">
                            Workflow
                            {{if eq .SortBy "workflow_name"}}<span class="ml-1">{{if eq .SortDir "asc"}}&#9650;{{else}}&#9660;{{end}}</span>{{end}}
                        </a>
                    </th>
                    {{if and $.Session $.Session.IsAdmin}}<th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">User</th>{{end}}
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Progress</th>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">
                        <a href="?sort=created_at&amp;dir={{if and (eq .SortBy "created_at") (eq .SortDir "desc")}}asc{{else}}desc{{end}}&amp;limit={{.Pagination.Limit}}{{.FilterBase}}"
                           class="flex items-center hover:text-gray-700">
                            Created
                            {{if eq .SortBy "created_at"}}<span class="ml-1">{{if eq .SortDir "asc"}}&#9650;{{else}}&#9660;{{end}}</span>{{end}}
                        </a>
                    </th>
                    <th class="px-4 py-3 text-right text-xs font-medium text-gray-500 uppercase tracking-wider">
                        <a href="?sort=state&amp;dir={{if and (eq .SortBy "state") (eq .SortDir "asc")}}desc{{else}}asc{{end}}&amp;limit={{.Pagination.Limit}}{{.FilterBase}}"
                           class="flex items-center justify-end hover:text-gray-700">
                            Status
                            {{if eq .SortBy "state"}}<span class="ml-1">{{if eq .SortDir "asc"}}&#9650;{{else}}&#9660;{{end}}</span>{{end}}
                        </a>
                    </th>
                </tr>
            </thead>
            <tbody class="divide-y divide-gray-100">
                {{range .Submissions}}
                <tr class="hover:bg-gray-50 cursor-pointer" onclick="window.location='{{base}}/submissions/{{.ID}}'">
                    <!-- Workflow name + ID -->
                    <td class="px-4 py-3 whitespace-nowrap" style="width: 25%;">
                        <p class="text-sm font-medium text-indigo-600 truncate max-w-xs">{{.WorkflowName}}</p>
                        <p class="text-xs text-gray-400 font-mono truncate max-w-xs">{{.ID}}</p>
                    </td>
                    {{if and $.Session $.Session.IsAdmin}}<td class="px-4 py-3 whitespace-nowrap text-xs text-gray-500">{{.SubmittedBy}}</td>{{end}}
                    <!-- Progress: dots + bar + tasks -->
                    <td class="px-4 py-3">
                        {{if gt .TaskSummary.Total 0}}
                        <div class="flex items-center gap-4">
                            <div class="flex-1 min-w-0">
                                <div class="flex items-center space-x-0.5 mb-1">
                                    {{range .Tasks}}
                                    <div class="w-2 h-2 rounded-full {{stateDotColor .State.String}}"
                                         title="{{.StepID}}: {{.State}}"></div>
                                    {{end}}
                                </div>
                                <div class="h-1.5 bg-gray-200 rounded-full overflow-hidden flex">
                                    {{if gt .TaskSummary.Success 0}}
                                    <div class="h-full" style="width: {{percent .TaskSummary.Success .TaskSummary.Total}}%; background: linear-gradient(to bottom, #4ade80, #22c55e);"></div>
                                    {{end}}
                                    {{if gt .TaskSummary.Running 0}}
                                    <div class="h-full animate-pulse" style="width: {{percent .TaskSummary.Running .TaskSummary.Total}}%; background: linear-gradient(to bottom, #60a5fa, #3b82f6);"></div>
                                    {{end}}
                                    {{if gt .TaskSummary.Queued 0}}
                                    <div class="h-full" style="width: {{percent .TaskSummary.Queued .TaskSummary.Total}}%; background: linear-gradient(to bottom, #fbbf24, #f59e0b);"></div>
                                    {{end}}
                                    {{if gt .TaskSummary.Failed 0}}
                                    <div class="h-full" style="width: {{percent .TaskSummary.Failed .TaskSummary.Total}}%; background: linear-gradient(to bottom, #f87171, #ef4444);"></div>
                                    {{end}}
                                </div>
                            </div>
                            <span class="flex-shrink-0 text-xs text-gray-500">{{.TaskSummary.Success}}/{{.TaskSummary.Total}} tasks</span>
                        </div>
                        {{else}}
                        <span class="text-xs text-gray-500">{{if .QueuePosition}}Queue #{{.QueuePosition}}{{else}}No tasks{{end}}</span>
                        {{end}}
                        {{if .Priority}}<span class="text-xs text-indigo-700" title="queue priority">priority {{.Priority}}</span>{{end}}
                    </td>
                    <!-- Created -->
                    <td class="px-4 py-3 whitespace-nowrap text-sm text-gray-500">
                        {{formatTime .CreatedAt}}
                    </td>
                    <!-- Status -->
                    <td class="px-4 py-3 whitespace-nowrap text-right">
                        <span class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium
                            {{if eq (stateColor .State.String) "green"}}bg-green-100 text-green-800{{end}}
                            {{if eq (stateColor .State.String) "blue"}}bg-blue-100 text-blue-800{{end}}
                            {{if eq (stateColor .State.String) "yellow"}}bg-yellow-100 text-yellow-800{{end}}
                            {{if eq (stateColor .State.String) "red"}}bg-red-100 text-red-800{{end}}
                            {{if eq (stateColor .State.String) "gray"}}bg-gray-100 text-gray-800{{end}}
                        ">
                            {{.State}}
                        </span>
                    </td>
                </tr>
                {{else}}
                <tr>
                    <td colspan="4" class="px-4 py-8 text-center text-gray-500">
                        {{if or $.SearchQuery $.StateFilter $.DateStart $.DateEnd}}
                        No submissions match your filters. <a href="{{base}}/submissions?view={{$.ViewMode}}" class="text-indigo-600 hover:text-indigo-500">Clear filters</a>
                        {{else}}
                        No submissions found. <a href="{{base}}/submissions/new" class="text-indigo-600 hover:text-indigo-500">Create one</a>
                        {{end}}
                    </td>
                </tr>
                {{end}}
            </tbody>
        </table>
    </div>
    {{else}}
    <!-- Card View -->
    <div class="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
        {{range .Submissions}}
        <a href="{{base}}/submissions/{{.ID}}" class="block bg-white shadow rounded-lg hover:shadow-md transition-shadow">
            <div class="p-4">
                <!-- Header: Name + Status -->
                <div class="flex items-start justify-between mb-3">
                    <div class="min-w-0 flex-1 mr-3">
                        <p class="text-sm font-medium text-indigo-600 truncate">{{.WorkflowName}}</p>
                        <p class="mt-0.5 text-xs text-gray-400 font-mono truncate">{{.ID}}</p>
                    </div>
                    <span class="flex-shrink-0 inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium
                        {{if eq (stateColor .State.String) "green"}}bg-green-100 text-green-800{{end}}
                        {{if eq (stateColor .State.String) "blue"}}bg-blue-100 text-blue-800{{end}}
                        {{if eq (stateColor .State.String) "yellow"}}bg-yellow-100 text-yellow-800{{end}}
                        {{if eq (stateColor .State.String) "red"}}bg-red-100 text-red-800{{end}}
                        {{if eq (stateColor .State.String) "gray"}}bg-gray-100 text-gray-800{{end}}
                    ">
                        {{.State}}
                    </span>
                </div>

                <!-- Visualization -->
                {{if gt .TaskSummary.Total 0}}
                <div class="mb-3">
                    <div class="flex items-center space-x-1 mb-1.5">
                        {{range .Tasks}}
                        <div class="w-2.5 h-2.5 rounded-full {{stateDotColor .State.String}}"
                             title="{{.StepID}}: {{.State}}"></div>
                        {{end}}
                    </div>
                    <div class="h-1.5 bg-gray-200 rounded-full overflow-hidden flex">
                        {{if gt .TaskSummary.Success 0}}
                        <div class="h-full" style="width: {{percent .TaskSummary.Success .TaskSummary.Total}}%; background: linear-gradient(to bottom, #4ade80, #22c55e);"></div>
                        {{end}}
                        {{if gt .TaskSummary.Running 0}}
                        <div class="h-full animate-pulse" style="width: {{percent .TaskSummary.Running .TaskSummary.Total}}%; background: linear-gradient(to bottom, #60a5fa, #3b82f6);"></div>
                        {{end}}
                        {{if gt .TaskSummary.Queued 0}}
                        <div class="h-full" style="width: {{percent .TaskSummary.Queued .TaskSummary.Total}}%; background: linear-gradient(to bottom, #fbbf24, #f59e0b);"></div>
                        {{end}}
                        {{if gt .TaskSummary.Failed 0}}
                        <div class="h-full" style="width: {{percent .TaskSummary.Failed .TaskSummary.Total}}%; background: linear-gradient(to bottom, #f87171, #ef4444);"></div>
                        {{end}}
                    </div>
                </div>
                {{end}}

                <!-- Footer -->
                <div class="flex items-center justify-between text-xs text-gray-500">
                    <span>{{if gt .TaskSummary.Total 0}}{{.TaskSummary.Success}}/{{.TaskSummary.Total}} tasks{{else}}{{if .QueuePosition}}Queue #{{.QueuePosition}}{{else}}No tasks{{end}}{{end}}{{if .Priority}} &middot; priority {{.Priority}}{{end}}</span>
                    <span>{{formatTime .CreatedAt}}</span>
                </div>
            </div>
        </a>
        {{else}}
        <div class="col-span-full bg-white shadow rounded-lg px-4 py-8 text-center text-gray-500">
            {{if or $.SearchQuery $.StateFilter $.DateStart $.DateEnd}}
            No submissions match your filters. <a href="{{base}}/submissions?view={{$.ViewMode}}" class="text-indigo-600 hover:text-indigo-500">Clear filters</a>
            {{else}}
            No submissions found. <a href="{{base}}/submissions/new" class="text-indigo-600 hover:text-indigo-500">Create one</a>
            {{end}}
        </div>
        {{end}}
    </div>
    {{end}}

    <!-- Bottom Pagination -->
    <div class="mt-6">{{template "pagination" .Pagination}}</div>
</div>
{{end}}`,

	"submissions/detail": `{{define "content"}}
<div class="px-4 py-6 sm:px-0" {{if not .Submission.State.IsTerminal}}hx-trigger="every 5s" hx-get="{{base}}/submissions/{{.Submission.ID}}" hx-select="main" hx-swap="outerHTML" hx-target="main"{{end}}>
    <div class="mb-6">
        <div class="flex items-center justify-between">
            <div>
                <h1 class="text-2xl font-semibold text-gray-900">{{.Submission.WorkflowName}}</h1>
                <p class="mt-1 text-sm text-gray-500 font-mono">{{.Submission.ID}}</p>
            </div>
            <div class="flex items-center space-x-2">
                {{if .Submission.QueuePosition}}
                <span class="inline-flex items-center px-3 py-1 rounded-full text-sm font-medium bg-gray-100 text-gray-700">
                    Queue Position: #{{.Submission.QueuePosition}}
                </span>
                {{end}}
                {{if .Submission.Priority}}
                <span class="inline-flex items-center px-3 py-1 rounded-full text-sm font-medium bg-indigo-100 text-indigo-700"
                      title="Queue priority of the top-level submission: its tasks not yet handed out go before those of lower priority">
                    Priority {{.Submission.Priority}}
                </span>
                {{end}}
                {{if .CanSetPriority}}
                <form id="priority-form" hx-preserve="true" method="post" action="{{base}}/submissions/{{.Submission.ID}}/priority"
                      class="inline-flex items-center space-x-1" title="Queue priority (-100..100, higher first); tasks already running are not affected">
                    <input type="number" name="priority" min="-100" max="100" step="1" value="{{.Submission.Priority}}" required
                           class="w-20 px-2 py-1 border border-gray-300 rounded text-sm">
                    <button type="submit" class="inline-flex items-center px-3 py-1 border border-indigo-300 text-sm font-medium rounded text-indigo-700 bg-white hover:bg-indigo-50">
                        Set priority
                    </button>
                </form>
                {{end}}
                <span class="inline-flex items-center px-3 py-1 rounded-full text-sm font-medium"
                      style="{{statePillGradient .Submission.State.String}} color: white; text-shadow: 0 1px 1px rgba(0,0,0,0.2);">
                    {{.Submission.State}}
                </span>
                {{if not .Submission.State.IsTerminal}}
                <button hx-post="{{base}}/submissions/{{.Submission.ID}}/cancel"
                        hx-confirm="Are you sure you want to cancel this submission?"
                        class="inline-flex items-center px-3 py-1 border border-red-300 text-sm font-medium rounded text-red-700 bg-white hover:bg-red-50">
                    Cancel
                </button>
                {{end}}
                <button hx-delete="{{base}}/submissions/{{.Submission.ID}}"
                        hx-confirm="Are you sure you want to delete this submission? This will permanently remove the submission and all its tasks."
                        class="inline-flex items-center px-3 py-1 border border-red-300 text-sm font-medium rounded text-red-700 bg-white hover:bg-red-50">
                    <svg class="w-4 h-4 mr-1" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 7l-.867 12.142A2 2 0 0116.138 21H7.862a2 2 0 01-1.995-1.858L5 7m5 4v6m4-6v6m1-10V4a1 1 0 00-1-1h-4a1 1 0 00-1 1v3M4 7h16" />
                    </svg>
                    Delete
                </button>
                {{if eq .Submission.State.String "FAILED"}}
                <button hx-post="{{base}}/submissions/{{.Submission.ID}}/resume"
                        hx-confirm="Resume this submission from failed tasks?"
                        class="inline-flex items-center px-3 py-1 border border-green-300 text-sm font-medium rounded text-green-700 bg-white hover:bg-green-50">
                    <svg class="w-4 h-4 mr-1" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
                    </svg>
                    Resume
                </button>
                {{end}}
            </div>
        </div>
    </div>

    <!-- Non-blocking input validation notice (#273, warn mode) -->
    {{if .Warning}}
    <div class="mb-4 rounded-md bg-yellow-50 border border-yellow-200 p-4">
        <div class="text-sm font-medium text-yellow-800">Input validation warning</div>
        <div class="text-sm text-yellow-700">{{.Warning}}</div>
    </div>
    {{end}}

    <!-- Stage Pills Progress Bar -->
    {{if gt (len .Submission.Tasks) 0}}
    <div class="bg-white shadow rounded-lg p-4 mb-6">
        <div class="flex items-center justify-between mb-2">
            <span class="text-sm font-medium text-gray-700">Progress</span>
            <span class="text-sm text-gray-500">
                {{.Submission.TaskSummary.Success}}/{{.Submission.TaskSummary.Total}} tasks completed
            </span>
        </div>
        <!-- Stage Pills -->
        <div class="flex space-x-1 mb-3">
            {{range .Submission.Tasks}}
            <div class="flex-1 h-8 rounded flex items-center justify-center text-xs font-medium text-white cursor-pointer group relative"
                 style="{{statePillGradient .State.String}} min-width: 24px;"
                 title="{{.StepID}}: {{.State}}">
                <span class="truncate px-1">{{truncate .StepID 8}}</span>
                <!-- Tooltip -->
                <div class="absolute bottom-full left-1/2 transform -translate-x-1/2 mb-2 px-2 py-1 bg-gray-900 text-white text-xs rounded opacity-0 group-hover:opacity-100 transition-opacity whitespace-nowrap z-10">
                    {{.StepID}}: {{.State}}
                </div>
            </div>
            {{end}}
        </div>
        <!-- Legend -->
        <div class="flex flex-wrap gap-4 text-xs">
            <div class="flex items-center">
                <div class="w-3 h-3 rounded mr-1" style="background: linear-gradient(to bottom, #f3f4f6, #e5e7eb);"></div>
                <span>Pending</span>
            </div>
            <div class="flex items-center">
                <div class="w-3 h-3 rounded mr-1" style="background: linear-gradient(to bottom, #fbbf24, #f59e0b);"></div>
                <span>Queued</span>
            </div>
            <div class="flex items-center">
                <div class="w-3 h-3 rounded mr-1 animate-pulse" style="background: linear-gradient(to bottom, #60a5fa, #3b82f6);"></div>
                <span>Running</span>
            </div>
            <div class="flex items-center">
                <div class="w-3 h-3 rounded mr-1" style="background: linear-gradient(to bottom, #4ade80, #22c55e);"></div>
                <span>Success</span>
            </div>
            <div class="flex items-center">
                <div class="w-3 h-3 rounded mr-1" style="background: linear-gradient(to bottom, #f87171, #ef4444);"></div>
                <span>Failed</span>
            </div>
        </div>
    </div>
    {{end}}

    <!-- Tasks -->
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6 flex items-center justify-between">
            <h3 class="text-lg leading-6 font-medium text-gray-900">
                {{$swTotal := intOrZero .SubworkflowDescendantTotal}}
                Tasks ({{len .Submission.Tasks}}{{if gt $swTotal 0}} total, +{{$swTotal}} in sub-workflows{{end}})
            </h3>
            {{if eq .Submission.State.String "FAILED"}}
            <div class="flex space-x-2">
                <button hx-post="{{base}}/submissions/{{.Submission.ID}}/recompute-failed"
                        hx-confirm="Recompute all failed tasks?"
                        class="inline-flex items-center px-3 py-1 text-xs border border-orange-300 rounded text-orange-700 bg-white hover:bg-orange-50">
                    Recompute Failed
                </button>
            </div>
            {{end}}
        </div>
        <div class="border-t border-gray-200">
            <table class="min-w-full divide-y divide-gray-200">
                <thead class="bg-gray-50">
                    <tr>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Step</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Status</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Executor</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Duration</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Queue</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Run</th>
                        <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Actions</th>
                    </tr>
                </thead>
                <tbody class="bg-white divide-y divide-gray-200">
                    {{range .Submission.Tasks}}
                    {{$isSub := isExpandableSubworkflowProxy .}}
                    <tr class="hover:bg-gray-50{{if $isSub}} cursor-pointer{{end}}"
                        {{if $isSub}}
                        onclick="document.getElementById('sw-row-{{.ID}}').classList.toggle('hidden')"
                        hx-get="{{base}}/submissions/{{$.Submission.ID}}/tasks/{{.ID}}/children"
                        hx-trigger="click once"
                        hx-target="#sw-content-{{.ID}}"
                        hx-swap="innerHTML"
                        {{end}}>
                        <td class="px-6 py-4 whitespace-nowrap">
                            <div class="flex items-center">
                                <div class="w-3 h-3 rounded-full mr-2 {{stateDotColor .State.String}}"></div>
                                <div>
                                    <div class="text-sm font-medium text-gray-900">
                                        {{.StepID}}
                                        {{if $isSub}}
                                        <span class="text-xs text-indigo-500">(sub-workflow &#9656;)</span>
                                        {{$dn := descendantCount $.SubworkflowDescendants .ID}}{{if gt $dn 0}}<span class="text-xs text-gray-400">+{{$dn}} in sub-workflows</span>{{end}}
                                        {{end}}
                                    </div>
                                    <div class="text-xs text-gray-500 font-mono">{{.ID}}</div>
                                {{with .ServiceStatus}}<div class="text-xs text-gray-600 font-mono">service: {{.Line $.Now}}</div>{{end}}
                                </div>
                            </div>
                        </td>
                        <td class="px-6 py-4 whitespace-nowrap">
                            <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium text-white"
                                  style="{{statePillGradient .State.String}}">
                                {{.State}}
                            </span>
                            {{if .ExitCode}}
                            <span class="ml-2 text-xs text-gray-500">Exit: {{.ExitCode}}</span>
                            {{end}}
                        </td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">
                            {{.ExecutorType}}
                            {{if .BVBRCAppID}}
                            <br><span class="text-xs">{{.BVBRCAppID}}</span>
                            {{end}}
                        </td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">
                            {{if .StartedAt}}
                                {{if .CompletedAt}}
                                    {{formatDuration .StartedAt .CompletedAt}}
                                {{else}}
                                    <span class="text-blue-600">{{formatDuration .StartedAt}}</span>
                                {{end}}
                            {{else}}
                                -
                            {{end}}
                        </td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">{{taskQueueDisplay .}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">{{taskRunDisplay .}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm space-x-2">
                            <a href="{{base}}/submissions/{{$.Submission.ID}}/tasks/{{.ID}}/logs"
                               class="text-indigo-600 hover:text-indigo-500">
                                Logs
                            </a>
                            {{if eq .State.String "FAILED"}}
                            <button hx-post="{{base}}/submissions/{{$.Submission.ID}}/tasks/{{.ID}}/recompute"
                                    hx-confirm="Recompute this task from the beginning?"
                                    class="text-orange-600 hover:text-orange-500">
                                Recompute
                            </button>
                            {{end}}
                        </td>
                    </tr>
                    {{if $isSub}}
                    <tr id="sw-row-{{.ID}}" class="hidden">
                        <td colspan="7" class="p-0 border-t-0">
                            <div id="sw-content-{{.ID}}" class="bg-gray-50 border-l-2 border-indigo-200 ml-6 pl-3 py-1">
                                <span class="text-xs text-gray-400">Loading…</span>
                            </div>
                        </td>
                    </tr>
                    {{end}}
                    {{else}}
                    <tr>
                        <td colspan="7" class="px-6 py-4 text-sm text-gray-500 text-center">No tasks</td>
                    </tr>
                    {{end}}
                </tbody>
            </table>
        </div>
    </div>

    <!-- Timing -->
    {{template "timing_panel" dict "SubmissionID" .Submission.ID "Report" .Timing "IncludeChildren" false "TimingBars" .TimingBars}}

    <!-- Submission Details -->
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Submission Details</h3>
        </div>
        <div class="border-t border-gray-200">
            <dl>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Workflow</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">
                        <a href="{{base}}/workflows/{{.Submission.WorkflowID}}" class="text-indigo-600 hover:text-indigo-500">
                            {{.Submission.WorkflowName}}
                        </a>
                    </dd>
                </div>
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Submitted By</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.Submission.SubmittedBy}}</dd>
                </div>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Created</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{formatTime .Submission.CreatedAt}}</dd>
                </div>
                {{if .Submission.CompletedAt}}
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Completed</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{formatTimePtr .Submission.CompletedAt}}</dd>
                </div>
                {{end}}
            </dl>
        </div>
    </div>

    <!-- Secrets (metadata only: names, state, retention, purged_at — never values) -->
    {{if .Submission.SecretNames}}
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Secrets</h3>
        </div>
        <div class="border-t border-gray-200">
            <dl>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">State</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.Submission.SecretsState}}</dd>
                </div>
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Names</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2 font-mono">
                        {{range .Submission.SecretNames}}<span class="inline-block mr-2">{{.}}</span>{{end}}
                    </dd>
                </div>
                {{if .Submission.SecretsRetention}}
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Retention</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.Submission.SecretsRetention}}</dd>
                </div>
                {{end}}
                {{if .Submission.SecretsPurgedAt}}
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Purged</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{formatTimePtr .Submission.SecretsPurgedAt}}</dd>
                </div>
                {{end}}
            </dl>
        </div>
    </div>
    {{end}}

    <!-- Inputs -->
    {{if .Submission.Inputs}}
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Inputs</h3>
        </div>
        <div class="border-t border-gray-200 p-4">
            <pre class="bg-gray-900 text-gray-100 p-4 rounded-lg text-sm whitespace-pre-wrap break-words"><code>{{json .Submission.Inputs}}</code></pre>
        </div>
    </div>
    {{end}}

    <!-- Outputs -->
    {{if .Submission.Outputs}}
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Outputs</h3>
        </div>
        <div class="border-t border-gray-200 p-4">
            <pre class="bg-gray-900 text-gray-100 p-4 rounded-lg text-sm whitespace-pre-wrap break-words"><code>{{json .Submission.Outputs}}</code></pre>
        </div>
    </div>
    {{end}}

    <!-- DAG Visualization -->
    {{if and .Workflow (gt (len .Workflow.Steps) 0)}}
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Workflow Graph</h3>
        </div>
        <div class="border-t border-gray-200">
            <div id="submission-dag-container"></div>
        </div>
    </div>
    <script>
    (function() {
        function mountDag() {
            var el = document.getElementById('submission-dag-container');
            if (!el || el.__vue_app__) return;
            var steps = {{toJSON .Workflow.Steps}};
            var tasks = {{toJSON .Submission.Tasks}};
            if (typeof Vue !== 'undefined' && typeof DagEditor !== 'undefined') {
                var app = Vue.createApp({
                    components: { DagEditor: DagEditor },
                    data: function() {
                        return { steps: steps, tasks: tasks };
                    },
                    template: '<DagEditor :steps="steps" :tasks="tasks" :readonly="true" />'
                });
                app.mount(el);
            }
        }
        if (document.readyState === 'loading') {
            document.addEventListener('DOMContentLoaded', mountDag);
        } else {
            mountDag();
        }
        document.body.addEventListener('htmx:afterSettle', mountDag);
    })();
    </script>
    {{end}}
</div>
{{end}}`,

	"submissions/create": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Submit Workflow</h1>
        <p class="mt-1 text-sm text-gray-500">Select a workflow and provide input values</p>
    </div>

    {{if .Error}}
    <div class="rounded-md bg-red-50 p-4 mb-6">
        <div class="text-sm text-red-700">{{.Error}}</div>
    </div>
    {{end}}

    <form action="{{base}}/submissions" method="POST" class="space-y-6">
        <div class="bg-white shadow sm:rounded-lg">
            <div class="px-4 py-5 sm:p-6">
                <div class="space-y-6">
                    <div>
                        <label for="workflow_id" class="block text-sm font-medium text-gray-700">Workflow</label>
                        <select name="workflow_id" id="workflow_id" required
                                onchange="if(this.value) window.location.href='{{base}}/submissions/new?workflow_id='+this.value"
                                class="mt-1 block w-full pl-3 pr-10 py-2 text-base border-gray-300 focus:outline-none focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm rounded-md">
                            <option value="">Select a workflow...</option>
                            {{range .Workflows}}
                            <option value="{{.ID}}" {{if and $.SelectedWorkflow (eq $.SelectedWorkflow.ID .ID)}}selected{{end}}>
                                {{.Name}}
                            </option>
                            {{end}}
                        </select>
                    </div>

                    {{if .SelectedWorkflow}}
                    <div>
                        <h4 class="text-sm font-medium text-gray-700 mb-2">Required Inputs</h4>
                        {{range .SelectedWorkflow.Inputs}}{{if .Required}}
                        {{template "input_field" dict "Input" . "HasWorkspace" $.HasWorkspace "WorkspacePath" $.WorkspacePath}}
                        {{end}}{{end}}

                        {{if hasOptionalInputs .SelectedWorkflow.Inputs}}
                        <details class="mt-6 border border-gray-200 rounded-md">
                            <summary class="px-4 py-3 cursor-pointer text-sm font-medium text-gray-700 bg-gray-50 hover:bg-gray-100 rounded-md select-none">
                                Optional Parameters
                                <span class="text-gray-400 font-normal ml-1">(click to expand)</span>
                            </summary>
                            <div class="px-4 py-4">
                                {{range .SelectedWorkflow.Inputs}}{{if not .Required}}
                                {{template "input_field" dict "Input" . "HasWorkspace" $.HasWorkspace "WorkspacePath" $.WorkspacePath}}
                                {{end}}{{end}}
                            </div>
                        </details>
                        {{end}}
                    </div>
                    {{else}}
                    <p class="text-sm text-gray-500">Select a workflow to see its inputs.</p>
                    {{end}}

                    <div>
                        <label for="worker_group" class="block text-sm font-medium text-gray-700">Worker Group (optional)</label>
                        {{if .IsAdmin}}
                        <select name="worker_group" id="worker_group"
                                class="mt-1 block w-full pl-3 pr-10 py-2 text-base border-gray-300 focus:outline-none focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm rounded-md">
                            <option value="">No group (default scheduling)</option>
                            {{range .WorkerGroups}}
                            <option value="{{.}}">{{.}}</option>
                            {{end}}
                        </select>
                        <p class="mt-1 text-xs text-gray-500">Select a worker group to target specific workers for this submission</p>
                        {{else}}
                        <input type="text" name="worker_group" id="worker_group"
                               class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm"
                               placeholder="e.g., annotation">
                        <p class="mt-1 text-xs text-gray-500">Enter a worker group name to target specific workers for this submission</p>
                        {{end}}
                    </div>

                    <div>
                        <label for="labels" class="block text-sm font-medium text-gray-700">Labels (optional)</label>
                        <textarea name="labels" id="labels" rows="2"
                                  class="mt-1 block w-full border-gray-300 rounded-md shadow-sm focus:ring-indigo-500 focus:border-indigo-500 sm:text-sm font-mono"
                                  placeholder='{"environment": "production"}'></textarea>
                        <p class="mt-1 text-xs text-gray-500">JSON object with key-value pairs for organization</p>
                    </div>
                </div>
            </div>
            <div class="px-4 py-3 bg-gray-50 text-right sm:px-6">
                <a href="{{base}}/submissions" class="inline-flex justify-center py-2 px-4 border border-gray-300 shadow-sm text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50 mr-3">
                    Cancel
                </a>
                <button type="submit" class="inline-flex justify-center py-2 px-4 border border-transparent shadow-sm text-sm font-medium rounded-md text-white bg-indigo-600 hover:bg-indigo-700 focus:outline-none focus:ring-2 focus:ring-offset-2 focus:ring-indigo-500">
                    Submit
                </button>
            </div>
        </div>
    </form>
</div>
{{end}}`,

	"submissions/task_logs": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <div class="flex items-center space-x-2 text-sm text-gray-500 mb-2">
            <a href="{{base}}/submissions/{{.SubmissionID}}" class="hover:text-gray-700">Submission</a>
            <span>/</span>
            <span>Task Logs</span>
        </div>
        <h1 class="text-2xl font-semibold text-gray-900">{{.Task.StepID}}</h1>
        <p class="mt-1 text-sm text-gray-500 font-mono">{{.Task.ID}}</p>
    </div>

    <!-- Stdout -->
    <div class="bg-white shadow overflow-hidden sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Standard Output</h3>
        </div>
        <div class="border-t border-gray-200 p-4">
            {{if .Task.Stdout}}
            <pre class="bg-gray-900 text-gray-100 p-4 rounded-lg overflow-x-auto text-sm max-h-96"><code>{{.Task.Stdout}}</code></pre>
            {{else}}
            <p class="text-gray-500 text-sm">No output</p>
            {{end}}
        </div>
    </div>

    <!-- Stderr -->
    <div class="bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Standard Error</h3>
        </div>
        <div class="border-t border-gray-200 p-4">
            {{if .Task.Stderr}}
            <pre class="bg-red-900 text-red-100 p-4 rounded-lg overflow-x-auto text-sm max-h-96"><code>{{.Task.Stderr}}</code></pre>
            {{else}}
            <p class="text-gray-500 text-sm">No errors</p>
            {{end}}
        </div>
    </div>

    {{if .Attempts}}
    <!-- Earlier attempts -->
    <details id="earlier-attempts" class="bg-white shadow overflow-hidden sm:rounded-lg mt-6">
        <summary class="px-4 py-5 sm:px-6 cursor-pointer text-lg leading-6 font-medium text-gray-900 select-none">Earlier attempts ({{len .Attempts}})</summary>
        <div class="border-t border-gray-200 p-4 space-y-4">
            {{range .Attempts}}
            <details class="border border-gray-200 rounded-md">
                <summary class="px-4 py-3 cursor-pointer text-sm font-medium text-gray-700 bg-gray-50 hover:bg-gray-100 rounded-md select-none">{{.Summary}}</summary>
                <div class="px-4 py-4 space-y-3">
                    <h4 class="text-sm font-medium text-gray-700">Standard Error</h4>
                    {{if .Stderr}}
                    <pre class="bg-red-900 text-red-100 p-4 rounded-lg overflow-x-auto text-sm max-h-96"><code>{{.Stderr}}</code></pre>
                    {{else}}
                    <p class="text-gray-500 text-sm">No errors</p>
                    {{end}}
                    <h4 class="text-sm font-medium text-gray-700">Standard Output</h4>
                    {{if .Stdout}}
                    <pre class="bg-gray-900 text-gray-100 p-4 rounded-lg overflow-x-auto text-sm max-h-96"><code>{{.Stdout}}</code></pre>
                    {{else}}
                    <p class="text-gray-500 text-sm">No output</p>
                    {{end}}
                </div>
            </details>
            {{end}}
        </div>
    </details>
    {{end}}
</div>
{{end}}`,

	"admin/stats": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-4 flex space-x-4 border-b border-gray-200">
        <a href="{{base}}/admin/stats" class="pb-2 text-sm font-medium text-indigo-600 border-b-2 border-indigo-500">Stats</a>
        <a href="{{base}}/admin/health" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Health</a>
        <a href="{{base}}/admin/fleet" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Fleet</a>
        <a href="{{base}}/admin/worker-keys" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Keys</a>
        <a href="{{base}}/admin/worker-groups" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Worker groups</a>
        <a href="{{base}}/admin/tool-blessings" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Blessings</a>
        <a href="{{base}}/admin/outputs" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Outputs</a>
        <a href="{{base}}/admin/labels" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Labels</a>
    </div>
    <div class="mb-8">
        <h1 class="text-2xl font-semibold text-gray-900">System Statistics</h1>
        <p class="mt-1 text-sm text-gray-500">Overview of GoWe system status</p>
    </div>

    <!-- Stats Grid -->
    <div class="grid grid-cols-1 gap-5 sm:grid-cols-2 lg:grid-cols-4 mb-8">
        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-gray-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12h6m-6 4h6m2 5H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Total Workflows</dt>
                            <dd class="text-lg font-semibold text-gray-900">{{.WorkflowCount}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>

        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-gray-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 11H5m14 0a2 2 0 012 2v6a2 2 0 01-2 2H5a2 2 0 01-2-2v-6a2 2 0 012-2m14 0V9a2 2 0 00-2-2M5 11V9a2 2 0 012-2m0 0V5a2 2 0 012-2h6a2 2 0 012 2v2M7 7h10" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Total Submissions</dt>
                            <dd class="text-lg font-semibold text-gray-900">{{.SubmissionCount}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>

        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-green-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4l3 3m6-3a9 9 0 11-18 0 9 9 0 0118 0z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Uptime</dt>
                            <dd class="text-lg font-semibold text-gray-900">{{.Uptime}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>

        <div class="bg-white overflow-hidden shadow rounded-lg">
            <div class="p-5">
                <div class="flex items-center">
                    <div class="flex-shrink-0">
                        <svg class="h-6 w-6 text-blue-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 10V3L4 14h7v7l9-11h-7z" />
                        </svg>
                    </div>
                    <div class="ml-5 w-0 flex-1">
                        <dl>
                            <dt class="text-sm font-medium text-gray-500 truncate">Running</dt>
                            <dd class="text-lg font-semibold text-blue-600">{{.SubmissionStats.Running}}</dd>
                        </dl>
                    </div>
                </div>
            </div>
        </div>
    </div>

    <!-- Current Status -->
    <div class="bg-white shadow rounded-lg mb-8">
        <div class="px-4 py-5 border-b border-gray-200 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Current Status</h3>
        </div>
        <div class="p-6">
            <div class="grid grid-cols-2 md:grid-cols-4 gap-4">
                <div class="text-center p-4 bg-yellow-50 rounded-lg">
                    <p class="text-2xl font-bold text-yellow-600">{{.SubmissionStats.Pending}}</p>
                    <p class="text-sm text-yellow-800">Pending</p>
                </div>
                <div class="text-center p-4 bg-blue-50 rounded-lg">
                    <p class="text-2xl font-bold text-blue-600">{{.SubmissionStats.Running}}</p>
                    <p class="text-sm text-blue-800">Running</p>
                </div>
                <div class="text-center p-4 bg-green-50 rounded-lg">
                    <p class="text-2xl font-bold text-green-600">{{.SubmissionStats.Completed}}</p>
                    <p class="text-sm text-green-800">Completed</p>
                </div>
                <div class="text-center p-4 bg-red-50 rounded-lg">
                    <p class="text-2xl font-bold text-red-600">{{.SubmissionStats.Failed}}</p>
                    <p class="text-sm text-red-800">Failed</p>
                </div>
            </div>
        </div>
    </div>

    <!-- Submission Breakdown by Time Period -->
    <div class="bg-white shadow rounded-lg">
        <div class="px-4 py-5 border-b border-gray-200 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Submissions by Time Period</h3>
            <p class="mt-1 text-sm text-gray-500">Breakdown of submission states over different time windows</p>
        </div>
        <div class="overflow-x-auto">
            <table class="min-w-full divide-y divide-gray-200">
                <thead class="bg-gray-50">
                    <tr>
                        <th scope="col" class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Period</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-gray-500 uppercase tracking-wider">Total</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-blue-500 uppercase tracking-wider">Running</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-green-500 uppercase tracking-wider">Completed</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-red-500 uppercase tracking-wider">Failed</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-gray-400 uppercase tracking-wider">Cancelled</th>
                        <th scope="col" class="px-6 py-3 text-right text-xs font-medium text-gray-500 uppercase tracking-wider">Success Rate</th>
                    </tr>
                </thead>
                <tbody class="bg-white divide-y divide-gray-200">
                    {{range .Breakdown}}
                    <tr class="hover:bg-gray-50">
                        <td class="px-6 py-4 whitespace-nowrap text-sm font-medium text-gray-900">{{.Label}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-900 text-right">{{.Total}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-blue-600 text-right">{{.Running}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-green-600 text-right">{{.Completed}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-red-600 text-right">{{.Failed}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-400 text-right">{{.Cancelled}}</td>
                        <td class="px-6 py-4 whitespace-nowrap text-sm text-right">
                            {{if gt .Total 0}}
                                {{if gt (add .Completed .Failed) 0}}
                                <span class="{{if ge (percent .Completed (add .Completed .Failed)) 80}}text-green-600{{else if ge (percent .Completed (add .Completed .Failed)) 50}}text-yellow-600{{else}}text-red-600{{end}}">
                                    {{percent .Completed (add .Completed .Failed)}}%
                                </span>
                                {{else}}
                                <span class="text-gray-400">-</span>
                                {{end}}
                            {{else}}
                            <span class="text-gray-400">-</span>
                            {{end}}
                        </td>
                    </tr>
                    {{end}}
                </tbody>
            </table>
        </div>
    </div>
</div>
{{end}}`,

	"admin/health": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-4 flex space-x-4 border-b border-gray-200">
        <a href="{{base}}/admin/stats" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Stats</a>
        <a href="{{base}}/admin/health" class="pb-2 text-sm font-medium text-indigo-600 border-b-2 border-indigo-500">Health</a>
        <a href="{{base}}/admin/fleet" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Fleet</a>
        <a href="{{base}}/admin/worker-keys" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Keys</a>
        <a href="{{base}}/admin/worker-groups" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Worker groups</a>
        <a href="{{base}}/admin/tool-blessings" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Blessings</a>
        <a href="{{base}}/admin/outputs" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Outputs</a>
        <a href="{{base}}/admin/labels" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Labels</a>
    </div>
    <div class="mb-8">
        <h1 class="text-2xl font-semibold text-gray-900">System Health</h1>
        <p class="mt-1 text-sm text-gray-500">GoWe server health status</p>
    </div>

    <div class="bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Server Status</h3>
        </div>
        <div class="border-t border-gray-200">
            <dl>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Status</dt>
                    <dd class="mt-1 text-sm sm:mt-0 sm:col-span-2">
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                            Healthy
                        </span>
                    </dd>
                </div>
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Uptime</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.Uptime}}</dd>
                </div>
                <div class="bg-gray-50 px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">Start Time</dt>
                    <dd class="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{{.StartTime}}</dd>
                </div>
                <div class="bg-white px-4 py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
                    <dt class="text-sm font-medium text-gray-500">BV-BRC Connection</dt>
                    <dd class="mt-1 text-sm sm:mt-0 sm:col-span-2">
                        {{if .HasBVBRC}}
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                            Connected
                        </span>
                        {{else}}
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-yellow-100 text-yellow-800">
                            Not Configured
                        </span>
                        {{end}}
                    </dd>
                </div>
            </dl>
        </div>
    </div>

    <!-- Executors -->
    <div class="mt-6 bg-white shadow overflow-hidden sm:rounded-lg">
        <div class="px-4 py-5 sm:px-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900">Executors</h3>
        </div>
        <div class="border-t border-gray-200">
            <ul class="divide-y divide-gray-200">
                <li class="px-4 py-4 flex items-center justify-between">
                    <div>
                        <p class="text-sm font-medium text-gray-900">Local Executor</p>
                        <p class="text-sm text-gray-500">Runs tasks on the server host</p>
                    </div>
                    <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                        Available
                    </span>
                </li>
                <li class="px-4 py-4 flex items-center justify-between">
                    <div>
                        <p class="text-sm font-medium text-gray-900">Docker Executor</p>
                        <p class="text-sm text-gray-500">Runs tasks in containers</p>
                    </div>
                    <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                        Available
                    </span>
                </li>
                <li class="px-4 py-4 flex items-center justify-between">
                    <div>
                        <p class="text-sm font-medium text-gray-900">BV-BRC Executor</p>
                        <p class="text-sm text-gray-500">Runs tasks on BV-BRC servers</p>
                    </div>
                    {{if .HasBVBRC}}
                    <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                        Available
                    </span>
                    {{else}}
                    <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-yellow-100 text-yellow-800">
                        No Token
                    </span>
                    {{end}}
                </li>
            </ul>
        </div>
    </div>
</div>
{{end}}`,

	"workspace/browser": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-6">
        <h1 class="text-2xl font-semibold text-gray-900">Workspace</h1>
        <p class="mt-1 text-sm text-gray-500 font-mono">{{.Path}}</p>
    </div>

    <!-- Breadcrumb -->
    <nav class="flex mb-4" aria-label="Breadcrumb">
        <ol class="flex items-center space-x-2">
            <li>
                <a href="{{base}}/workspace" class="text-gray-500 hover:text-gray-700">Home</a>
            </li>
            <!-- TODO: Build path segments -->
        </ol>
    </nav>

    <div class="bg-white shadow overflow-hidden sm:rounded-lg">
        <ul class="divide-y divide-gray-200">
            {{range .Items}}
            <li>
                {{if eq .Type "folder"}}
                <a href="{{base}}/workspace?path={{urlquery .Path}}" class="block hover:bg-gray-50 px-4 py-4">
                    <div class="flex items-center">
                        <svg class="h-5 w-5 text-yellow-400 mr-3" fill="currentColor" viewBox="0 0 24 24">
                            <path d="M3 7v10a2 2 0 002 2h14a2 2 0 002-2V9a2 2 0 00-2-2h-6l-2-2H5a2 2 0 00-2 2z" />
                        </svg>
                        <span class="text-sm font-medium text-gray-900">{{.Name}}</span>
                    </div>
                </a>
                {{else}}
                <div class="block px-4 py-4">
                    <div class="flex items-center">
                        <svg class="h-5 w-5 text-gray-400 mr-3" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M7 21h10a2 2 0 002-2V9.414a1 1 0 00-.293-.707l-5.414-5.414A1 1 0 0012.586 3H7a2 2 0 00-2 2v14a2 2 0 002 2z" />
                        </svg>
                        <span class="text-sm text-gray-900">{{.Name}}</span>
                        <span class="ml-2 text-xs text-gray-500">{{.Type}}</span>
                    </div>
                </div>
                {{end}}
            </li>
            {{else}}
            <li class="px-4 py-8 text-center text-gray-500">
                Empty directory
            </li>
            {{end}}
        </ul>
    </div>
</div>
{{end}}`,

	"workers": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-8 flex items-center justify-between">
        <div>
            <h1 class="text-2xl font-semibold text-gray-900">Workers</h1>
            <p class="mt-1 text-sm text-gray-500">{{len .Workers}}{{if or .SearchQuery .StateFilter}} matching{{end}} of {{.AllCount}} registered worker{{if ne .AllCount 1}}s{{end}}</p>
        </div>
        {{if and .Session .Session.IsAdmin (gt .OfflineCount 0)}}
        <button hx-post="{{base}}/workers/purge-offline"
                hx-confirm="Delete all {{.OfflineCount}} offline worker{{if ne .OfflineCount 1}}s{{end}}?"
                class="inline-flex items-center gap-1.5 px-3 py-2 text-sm font-medium text-red-700 bg-red-50 border border-red-200 rounded-md hover:bg-red-100 transition-colors">
            <svg class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 7l-.867 12.142A2 2 0 0116.138 21H7.862a2 2 0 01-1.995-1.858L5 7m5 4v6m4-6v6m1-10V4a1 1 0 00-1-1h-4a1 1 0 00-1 1v3M4 7h16" />
            </svg>
            Purge {{.OfflineCount}} Offline
        </button>
        {{end}}
    </div>

    <!-- Filters -->
    <div class="bg-white shadow rounded-lg p-4 mb-6">
        <form method="GET" class="flex flex-wrap items-end gap-4">
            <!-- Search -->
            <div class="flex-1 min-w-[200px]">
                <label class="block text-xs font-medium text-gray-500 mb-1">Search</label>
                <input type="text" name="search" value="{{.SearchQuery}}" placeholder="Name, hostname, or group..."
                       class="block w-full rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
            </div>
            <!-- State Filter -->
            <div>
                <label class="block text-xs font-medium text-gray-500 mb-1">Status</label>
                <div class="flex space-x-1">
                    <a href="{{base}}/workers{{with .SearchQuery}}?search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if not .StateFilter}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        All
                    </a>
                    <a href="{{base}}/workers?state=online{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "online"}}bg-green-100 text-green-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Online
                    </a>
                    <a href="{{base}}/workers?state=draining{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "draining"}}bg-yellow-100 text-yellow-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Draining
                    </a>
                    <a href="{{base}}/workers?state=offline{{with .SearchQuery}}&amp;search={{urlquery .}}{{end}}"
                       class="px-3 py-1 text-sm rounded-full {{if eq .StateFilter "offline"}}bg-gray-200 text-gray-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                        Offline
                    </a>
                </div>
            </div>
            {{with .StateFilter}}<input type="hidden" name="state" value="{{.}}">{{end}}
            <button type="submit"
                    class="inline-flex items-center px-4 py-1.5 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                Search
            </button>
            {{if or .SearchQuery .StateFilter}}
            <a href="{{base}}/workers"
               class="inline-flex items-center px-3 py-1.5 border border-gray-300 text-sm font-medium rounded-md text-gray-700 bg-white hover:bg-gray-50">
                Clear
            </a>
            {{end}}
        </form>
    </div>

    {{if .Workers}}
    <!-- Visual grid -->
    <div class="bg-white shadow rounded-lg p-6 mb-8">
        <h2 class="text-lg font-medium text-gray-900 mb-4">Status Overview</h2>
        <div class="flex items-center gap-4 mb-4 text-sm text-gray-500">
            <span class="flex items-center gap-1"><span class="inline-block w-3 h-3 rounded-sm bg-green-500"></span> Online</span>
            <span class="flex items-center gap-1"><span class="inline-block w-3 h-3 rounded-sm bg-yellow-400"></span> Draining</span>
            <span class="flex items-center gap-1"><span class="inline-block w-3 h-3 rounded-sm bg-gray-400"></span> Offline</span>
        </div>
        <div class="flex flex-wrap gap-2">
            {{range .Workers}}
            <div class="w-10 h-10 rounded {{workerStateColor (print .State)}} {{workerStateBorder (print .State)}} border-2 cursor-pointer hover:opacity-80 transition-opacity flex items-center justify-center"
                 title="{{.Name}} ({{.State}})&#10;Host: {{.Hostname}}&#10;Runtime: {{.Runtime}}{{if .GPUEnabled}}&#10;GPU: {{if .GPUDevice}}device {{.GPUDevice}}{{else}}yes{{end}}{{end}}{{if .Version}}&#10;Version: {{truncate .Version 7}}{{end}}{{if .CurrentTask}}&#10;Task: {{.CurrentTask}}{{end}}">
                {{if .CurrentTask}}
                <svg class="w-4 h-4 text-white animate-spin" fill="none" viewBox="0 0 24 24">
                    <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
                    <path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
                </svg>
                {{end}}
            </div>
            {{end}}
        </div>
    </div>

    <!-- Detail table -->
    <div class="bg-white shadow rounded-lg table-responsive">
        <table class="min-w-full divide-y divide-gray-200">
            <thead class="bg-gray-50">
                <tr>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Status</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Name</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Hostname</th>
                    {{if and $.Session $.Session.IsAdmin}}<th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Peer address</th>{{end}}
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Group</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Runtime</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">GPU</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Current Task</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Version</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Last Seen</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Registered</th>
                    <th class="px-3 py-3 text-right text-xs font-medium text-gray-500 uppercase tracking-wider"></th>
                </tr>
            </thead>
            <tbody class="bg-white divide-y divide-gray-200">
                {{range .Workers}}
                <tr id="worker-{{.ID}}" class="hover:bg-gray-50">
                    <td class="px-3 py-4 whitespace-nowrap">
                        <span class="inline-flex items-center gap-1.5">
                            <span class="w-2.5 h-2.5 rounded-full {{workerStateColor (print .State)}}"></span>
                            <span class="text-sm text-gray-700">{{.State}}</span>
                        </span>
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm font-medium text-gray-900">{{.Name}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{.Hostname}}</td>
                    {{if and $.Session $.Session.IsAdmin}}<td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500 font-mono">{{if .PeerAddr}}{{.PeerAddr}}{{else}}-{{end}}</td>{{end}}
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{.Group}}</td>
                    <td class="px-3 py-4 whitespace-nowrap">
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium
                            {{if eq (print .Runtime) "docker"}}bg-blue-100 text-blue-800
                            {{else if eq (print .Runtime) "apptainer"}}bg-purple-100 text-purple-800
                            {{else}}bg-gray-100 text-gray-800{{end}}">
                            {{.Runtime}}
                        </span>
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap">
                        {{if .GPUEnabled}}
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-green-100 text-green-800">
                            GPU{{if .GPUDevice}}:{{.GPUDevice}}{{end}}
                        </span>
                        {{else}}
                        <span class="text-gray-400 text-sm">-</span>
                        {{end}}
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">
                        {{if .CurrentTask}}
                        {{$subID := index $.TaskSubmission .CurrentTask}}
                        {{if $subID}}<a href="{{base}}/submissions/{{$subID}}" class="text-blue-600 hover:text-blue-800 hover:underline" title="{{.CurrentTask}}">{{truncate .CurrentTask 12}}</a>{{else}}<span class="text-blue-600">{{truncate .CurrentTask 12}}</span>{{end}}
                        {{else}}
                        <span class="text-gray-400">idle</span>
                        {{end}}
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-400 font-mono">{{if .Version}}{{truncate .Version 7}}{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{timeAgo .LastSeen}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{formatTime .RegisteredAt}}</td>
                    {{if and $.Session $.Session.IsAdmin}}
                    <td class="px-3 py-4 whitespace-nowrap text-right text-sm">
                        <button hx-delete="{{base}}/workers/{{.ID}}"
                                hx-target="#worker-{{.ID}}"
                                hx-swap="outerHTML"
                                hx-confirm="Delete worker {{.Name}}?"
                                class="text-red-400 hover:text-red-600 transition-colors" title="Delete worker">
                            <svg class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 7l-.867 12.142A2 2 0 0116.138 21H7.862a2 2 0 01-1.995-1.858L5 7m5 4v6m4-6v6m1-10V4a1 1 0 00-1-1h-4a1 1 0 00-1 1v3M4 7h16" />
                            </svg>
                        </button>
                    </td>
                    {{else}}
                    <td class="px-3 py-4"></td>
                    {{end}}
                </tr>
                {{end}}
            </tbody>
        </table>
    </div>
    {{else}}
    <div class="bg-white shadow rounded-lg p-12 text-center">
        <svg class="mx-auto h-12 w-12 text-gray-400" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
        </svg>
        {{if or .SearchQuery .StateFilter}}
        <h3 class="mt-2 text-sm font-medium text-gray-900">No workers match your filters</h3>
        <p class="mt-1 text-sm text-gray-500"><a href="{{base}}/workers" class="text-indigo-600 hover:text-indigo-500">Clear filters</a></p>
        {{else}}
        <h3 class="mt-2 text-sm font-medium text-gray-900">No workers registered</h3>
        <p class="mt-1 text-sm text-gray-500">Start a worker to see it appear here.</p>
        {{end}}
    </div>
    {{end}}
</div>
{{end}}`,

	"services": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-8 flex items-center justify-between">
        <div>
            <h1 class="text-2xl font-semibold text-gray-900">Services</h1>
            <p class="mt-1 text-sm text-gray-500">{{len .Services}} {{if .IncludeEnded}}service{{if ne (len .Services) 1}}s{{end}}, ended ones included{{else}}active service{{if ne (len .Services) 1}}s{{end}}{{end}}{{range .Labels}} &middot; label {{.}}{{end}}</p>
        </div>
        <div class="flex space-x-1">
            <a href="{{base}}/services{{if .Labels}}?{{range $i, $l := .Labels}}{{if $i}}&amp;{{end}}label={{urlquery $l}}{{end}}{{end}}"
               class="px-3 py-1 text-sm rounded-full {{if not .IncludeEnded}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                Active
            </a>
            <a href="{{base}}/services?all=true{{range .Labels}}&amp;label={{urlquery .}}{{end}}"
               class="px-3 py-1 text-sm rounded-full {{if .IncludeEnded}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">
                Show ended
            </a>
        </div>
    </div>

    {{if .Services}}
    <div class="bg-white shadow rounded-lg table-responsive">
        <table class="min-w-full divide-y divide-gray-200">
            <thead class="bg-gray-50">
                <tr>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">State</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Workflow</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Owner</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Group</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Endpoint</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">GPUs</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Cores / RAM</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Worker</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Queued since / Ready since</th>
                    <th class="px-3 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Reason</th>
                </tr>
            </thead>
            <tbody class="bg-white divide-y divide-gray-200">
                {{range .Services}}
                <tr class="hover:bg-gray-50">
                    <td class="px-3 py-4 whitespace-nowrap">
                        {{$s := .ServiceState}}
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium
                            {{if eq $s "ready"}}bg-green-100 text-green-800
                            {{else if eq $s "starting"}}bg-blue-100 text-blue-800
                            {{else if or (eq $s "unhealthy") (eq $s "lost")}}bg-red-100 text-red-800
                            {{else if eq $s "stopping"}}bg-yellow-100 text-yellow-800
                            {{else}}bg-gray-100 text-gray-800{{end}}"
                            title="task {{.TaskState}}">
                            {{if $s}}{{$s}}{{else}}{{.TaskState}}{{end}}
                        </span>
                        {{if .StopRequested}}<span class="ml-1 text-xs text-gray-500">stop requested</span>{{end}}
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm">
                        {{if .SubmissionID}}<a href="{{base}}/submissions/{{.SubmissionID}}" class="text-indigo-600 hover:text-indigo-800 hover:underline" title="{{.SubmissionID}} / {{.TaskID}}">{{if .WorkflowName}}{{.WorkflowName}}{{else}}{{.SubmissionID}}{{end}}</a>{{else}}{{.WorkflowName}}{{end}}
                    </td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{if .Owner}}{{.Owner}}{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{.WorkerGroup}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500 font-mono">{{if .URL}}{{.URL}}{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{if .GPUText}}{{.GPUText}}{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">{{if .ChargedCores}}{{.ChargedCores}}{{else}}-{{end}} / {{if .ChargedRamMB}}{{.ChargedRamMB}} MiB{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500" title="{{.WorkerID}}">{{if .WorkerName}}{{.WorkerName}}{{else if .WorkerID}}{{truncate .WorkerID 12}}{{else}}-{{end}}</td>
                    <td class="px-3 py-4 whitespace-nowrap text-sm text-gray-500">
                        {{formatTime .QueuedSince}}<br>
                        <span class="text-xs">{{if .ReadyAt}}ready {{formatTimePtr .ReadyAt}}{{else if .EndedAt}}ended {{formatTimePtr .EndedAt}}{{else}}not ready{{end}}</span>
                    </td>
                    <td class="px-3 py-4 text-sm text-gray-500 max-w-xs break-words">{{if .Reason}}{{.Reason}}{{else}}-{{end}}</td>
                </tr>
                {{end}}
            </tbody>
        </table>
    </div>
    {{else}}
    <div class="bg-white shadow rounded-lg p-12 text-center">
        <h3 class="mt-2 text-sm font-medium text-gray-900">No services to show</h3>
        <p class="mt-1 text-sm text-gray-500">{{if .IncludeEnded}}You see the services of your own submissions and of the worker groups you manage.{{else}}No active service. <a href="{{base}}/services?all=true" class="text-indigo-600 hover:text-indigo-500">Show ended services</a>{{end}}</p>
    </div>
    {{end}}
</div>
{{end}}`,

	"admin/labels": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-4 flex space-x-4 border-b border-gray-200">
        <a href="{{base}}/admin/stats" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Stats</a>
        <a href="{{base}}/admin/health" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Health</a>
        <a href="{{base}}/admin/fleet" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Fleet</a>
        <a href="{{base}}/admin/worker-keys" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Keys</a>
        <a href="{{base}}/admin/worker-groups" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Worker groups</a>
        <a href="{{base}}/admin/tool-blessings" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Blessings</a>
        <a href="{{base}}/admin/outputs" class="pb-2 text-sm font-medium text-gray-500 hover:text-gray-700">Outputs</a>
        <a href="{{base}}/admin/labels" class="pb-2 text-sm font-medium text-indigo-600 border-b-2 border-indigo-500">Labels</a>
    </div>
    <div class="mb-8">
        <h1 class="text-2xl font-semibold text-gray-900">Label Vocabulary</h1>
        <p class="mt-1 text-sm text-gray-500">Manage controlled vocabulary labels for workflows</p>
    </div>

    <!-- Add new label form -->
    <div class="bg-white shadow sm:rounded-lg mb-6">
        <div class="px-4 py-5 sm:p-6">
            <h3 class="text-lg leading-6 font-medium text-gray-900 mb-4">Add Label</h3>
            <form method="POST" action="{{base}}/admin/labels" class="flex flex-wrap items-end gap-4">
                <div>
                    <label class="block text-xs font-medium text-gray-500 mb-1">Key</label>
                    <input type="text" name="key" required placeholder="e.g. domain"
                           class="block w-40 rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
                </div>
                <div>
                    <label class="block text-xs font-medium text-gray-500 mb-1">Value</label>
                    <input type="text" name="value" required placeholder="e.g. genomics"
                           class="block w-40 rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
                </div>
                <div>
                    <label class="block text-xs font-medium text-gray-500 mb-1">Description</label>
                    <input type="text" name="description" placeholder="Optional"
                           class="block w-48 rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
                </div>
                <div>
                    <label class="block text-xs font-medium text-gray-500 mb-1">Color</label>
                    <select name="color" class="block w-32 rounded-md border-gray-300 shadow-sm text-sm focus:border-indigo-500 focus:ring-indigo-500 px-3 py-1.5 border">
                        <option value="">Default</option>
                        <option value="blue">Blue</option>
                        <option value="green">Green</option>
                        <option value="purple">Purple</option>
                        <option value="red">Red</option>
                        <option value="yellow">Yellow</option>
                        <option value="pink">Pink</option>
                        <option value="indigo">Indigo</option>
                        <option value="orange">Orange</option>
                        <option value="teal">Teal</option>
                        <option value="cyan">Cyan</option>
                    </select>
                </div>
                <button type="submit"
                        class="inline-flex items-center px-4 py-1.5 border border-transparent text-sm font-medium rounded-md shadow-sm text-white bg-indigo-600 hover:bg-indigo-700">
                    Add
                </button>
            </form>
        </div>
    </div>

    <!-- Existing labels table -->
    <div class="bg-white shadow overflow-hidden sm:rounded-lg">
        <table class="min-w-full divide-y divide-gray-200">
            <thead class="bg-gray-50">
                <tr>
                    <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Key</th>
                    <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Value</th>
                    <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Preview</th>
                    <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Description</th>
                    <th class="px-6 py-3 text-left text-xs font-medium text-gray-500 uppercase tracking-wider">Created</th>
                    <th class="px-6 py-3 text-right text-xs font-medium text-gray-500 uppercase tracking-wider">Actions</th>
                </tr>
            </thead>
            <tbody class="bg-white divide-y divide-gray-200">
                {{range .Entries}}
                <tr id="label-{{.ID}}">
                    <td class="px-6 py-4 whitespace-nowrap text-sm font-medium text-gray-900">{{.Key}}</td>
                    <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-900">{{.Value}}</td>
                    <td class="px-6 py-4 whitespace-nowrap">
                        <span class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium {{labelColor .Color}}">
                            {{.Key}}: {{.Value}}
                        </span>
                    </td>
                    <td class="px-6 py-4 text-sm text-gray-500">{{.Description}}</td>
                    <td class="px-6 py-4 whitespace-nowrap text-sm text-gray-500">{{formatTime .CreatedAt}}</td>
                    <td class="px-6 py-4 whitespace-nowrap text-right">
                        <button hx-delete="{{base}}/admin/labels/{{.ID}}"
                                hx-target="#label-{{.ID}}"
                                hx-swap="outerHTML"
                                hx-confirm="Delete label {{.Key}}:{{.Value}}?"
                                class="text-red-600 hover:text-red-900 text-sm font-medium">
                            Delete
                        </button>
                    </td>
                </tr>
                {{else}}
                <tr>
                    <td colspan="6" class="px-6 py-8 text-center text-sm text-gray-500">
                        No label vocabulary entries. Add one above to get started.
                    </td>
                </tr>
                {{end}}
            </tbody>
        </table>
    </div>
</div>
{{end}}`,

	"tasks": `{{define "content"}}
<div class="px-4 py-6 sm:px-0">
    <div class="mb-4 flex items-center justify-between">
        <div>
            <h1 class="text-2xl font-semibold text-gray-900">Tasks</h1>
            <p class="mt-1 text-sm text-gray-500">{{.AllActive}} active task{{if ne .AllActive 1}}s{{end}}{{range .Counts}} &middot; {{.State}} {{.Count}}{{end}}</p>
        </div>
        <div class="flex space-x-1">
            <a href="{{base}}/tasks"
               class="px-3 py-1 text-sm rounded-full {{if eq .State "all"}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">All</a>
            <a href="{{base}}/tasks?state=running"
               class="px-3 py-1 text-sm rounded-full {{if eq .State "running"}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">Running</a>
            <a href="{{base}}/tasks?state=queued"
               class="px-3 py-1 text-sm rounded-full {{if eq .State "queued"}}bg-indigo-100 text-indigo-800{{else}}bg-gray-100 text-gray-800 hover:bg-gray-200{{end}}">Queued</a>
        </div>
    </div>
    {{if .Truncated}}
    <p class="mb-4 text-sm text-yellow-800 bg-yellow-50 rounded px-3 py-2">Showing the first {{len .Tasks}} of {{.Total}} tasks.</p>
    {{end}}

    {{if .Tasks}}
    <div class="bg-white shadow overflow-hidden sm:rounded-md table-responsive">
        <table class="min-w-full divide-y divide-gray-200">
            <thead class="bg-gray-50">
                <tr>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Task</th>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Step</th>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Submission</th>
                    {{if .ShowUser}}<th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">User</th>{{end}}
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Executor</th>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Worker</th>
                    <th class="px-4 py-3 text-left text-xs font-medium text-gray-500 uppercase">Waited / Running</th>
                    <th class="px-4 py-3 text-right text-xs font-medium text-gray-500 uppercase">Status</th>
                </tr>
            </thead>
            <tbody class="bg-white divide-y divide-gray-200">
                {{range .Tasks}}
                <tr class="hover:bg-gray-50">
                    <td class="px-4 py-3 text-xs font-mono text-gray-500 truncate" style="max-width: 180px;" title="{{.TaskID}}">{{.TaskID}}</td>
                    <td class="px-4 py-3 text-sm text-gray-900">{{.StepID}}</td>
                    <td class="px-4 py-3">
                        {{if .Linked}}<a href="{{base}}/submissions/{{.SubmissionID}}" class="text-sm text-indigo-600 hover:text-indigo-800 truncate" style="max-width: 200px;" title="{{.SubmissionID}}">{{if .WorkflowName}}{{.WorkflowName}}{{else}}{{.SubmissionID}}{{end}}</a>
                        {{else}}<span class="text-xs font-mono text-gray-500" title="{{.WorkflowName}}">{{.SubmissionID}}</span>{{end}}
                        {{if .SubmissionPriority}}<span class="ml-1 text-xs text-indigo-700" title="submission priority (queue order)">priority {{.SubmissionPriority}}</span>{{end}}
                    </td>
                    {{if $.ShowUser}}<td class="px-4 py-3 text-sm text-gray-500">{{.Owner}}</td>{{end}}
                    <td class="px-4 py-3 text-xs text-gray-500">{{.ExecutorType}}</td>
                    <td class="px-4 py-3 text-xs text-gray-500">{{.WorkerName}}</td>
                    <td class="px-4 py-3 text-xs text-gray-500" title="created {{formatTime .CreatedAt}}">{{if eq .State.String "RUNNING"}}running {{else}}waiting {{end}}{{.Age}}</td>
                    <td class="px-4 py-3 text-right">
                        <span class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium
                            {{if eq (stateColor .State.String) "blue"}}bg-blue-100 text-blue-800{{end}}
                            {{if eq (stateColor .State.String) "yellow"}}bg-yellow-100 text-yellow-800{{end}}
                            {{if eq (stateColor .State.String) "gray"}}bg-gray-100 text-gray-800{{end}}
                        ">
                            {{.State}}
                        </span>
                    </td>
                </tr>
                {{end}}
            </tbody>
        </table>
    </div>
    {{else}}
    <div class="text-center py-12">
        <p class="text-sm text-gray-500">No active tasks</p>
    </div>
    {{end}}
</div>
{{end}}`,
}
