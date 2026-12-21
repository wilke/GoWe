package parser

import (
	"errors"
	"fmt"
	"maps"
	pathpkg "path"
	"regexp"
	"slices"
	"strings"

	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// resourceDataClass is the hints/requirements key of gowe:ResourceData.
// Only the literal key is read (as by the other dataset parsers).
const resourceDataClass = "gowe:ResourceData"

// ErrInvalidResourceData is wrapped by the registration error (400) of a
// gowe:ResourceData fetch entry (mode: fetch) that FetchDatasetsFromDocument
// or the placement check refuses; the scheduler fails the step with it at
// dispatch.
var ErrInvalidResourceData = errors.New("invalid gowe:ResourceData")

// fetchPathRoots are the reserved container directories a fetch dataset may
// be mounted below (its path must lie strictly below one of them).
var fetchPathRoots = []string{"/models"}

// Limits of fetch datasets.
const (
	maxFetchDatasets = 8    // per tool
	maxFetchPathLen  = 1024 // path and image_src, in bytes
)

var (
	// fetchDatasetIDPattern is a fetch entry's id.
	fetchDatasetIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// fetchPathComponentPattern is one component of a fetch entry's path or
	// image_src (also rules out ',', '"', ':' and '=', which mount options
	// would split on).
	fetchPathComponentPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
)

// fetchOnlyKeys are the keys only a fetch entry has: an entry with one of
// them and another mode is a typo (checkFetchTypos).
var fetchOnlyKeys = []string{"sha256", "size_bytes", "format", "image_src"}

// resourceDataErr returns an ErrInvalidResourceData error with the given
// text.
func resourceDataErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidResourceData, fmt.Sprintf(format, args...))
}

// IsFetchDatasetEntry reports whether a gowe:ResourceData datasets entry is
// a fetch entry: its mode, lower-cased and trimmed, is "fetch". The other
// dataset parsers skip such entries (they never become a cache dataset).
func IsFetchDatasetEntry(entry map[string]any) bool {
	mode, _ := entry["mode"].(string)
	return strings.ToLower(strings.TrimSpace(mode)) == model.DatasetModeFetch
}

// resourceDataEntries returns the datasets entries (maps only) of the
// literal gowe:ResourceData key of a hints or requirements map.
func resourceDataEntries(m map[string]any) []map[string]any {
	rd, _ := m[resourceDataClass].(map[string]any)
	return datasetEntries(rd)
}

// datasetEntries returns the map entries of a ResourceData body's datasets
// list (nil when it has none).
func datasetEntries(rd map[string]any) []map[string]any {
	list, _ := rd["datasets"].([]any)
	var out []map[string]any
	for _, d := range list {
		if dm, ok := d.(map[string]any); ok {
			out = append(out, dm)
		}
	}
	return out
}

// hasFetchEntry reports whether the literal gowe:ResourceData of m holds a
// fetch entry.
func hasFetchEntry(m map[string]any) bool {
	return slices.ContainsFunc(resourceDataEntries(m), IsFetchDatasetEntry)
}

// ToolHasFetchEntry reports whether a tool document as a task carries it
// (its "hints" and "requirements" maps) declares a fetch entry, valid or
// not.
func ToolHasFetchEntry(tool map[string]any) bool {
	hints, _ := tool["hints"].(map[string]any)
	reqs, _ := tool["requirements"].(map[string]any)
	return DocumentHasFetchEntry(hints, reqs)
}

// DocumentHasFetchEntry reports whether a document's hints or requirements
// declare a fetch entry, valid or not.
func DocumentHasFetchEntry(hints, requirements map[string]any) bool {
	return hasFetchEntry(hints) || hasFetchEntry(requirements)
}

// GraphHasFetchEntry reports whether any CommandLineTool of graph, at any
// depth (the sub-workflows included), declares a fetch entry.
func GraphHasFetchEntry(graph *cwl.GraphDocument) bool {
	if graph == nil {
		return false
	}
	for _, t := range graph.Tools {
		if t != nil && DocumentHasFetchEntry(t.Hints, t.Requirements) {
			return true
		}
	}
	for _, sub := range graph.SubWorkflows {
		if GraphHasFetchEntry(sub) {
			return true
		}
	}
	return false
}

// FetchDatasetsFromDocument returns the fetch datasets (gowe:ResourceData
// entries with mode fetch) of a tool document (its hints and requirements
// maps), in document order, or an ErrInvalidResourceData error (an
// ErrInvalidContainerImage error for an invalid Shock image):
//
//   - fetch entries in one section only (hints or requirements);
//   - strict keys: id, mode, source, sha256, size_bytes, format, path,
//     image_src (and class); size or any other key is an error;
//   - id 1..64 characters of [A-Za-z0-9._-], unique among the tool's
//     datasets; source exactly shock://<host>/node/<uuid>
//     (staging.ParseShockImageRef); sha256 64 lower-case hex digits;
//     size_bytes required, 1..2^53; format required, exactly squashfs; path
//     strictly below a reserved root (checkFetchPath); image_src optional,
//     default "/" (checkFetchImageSrc);
//   - at most maxFetchDatasets entries; sha256 and path unique, no path
//     equal to or below another; no sha256 equal to the tool's gowe:Image;
//   - one Shock host for the tool's Shock image and every fetch entry;
//   - the tool has a container (a DockerRequirement.dockerPull) and does
//     not request token injection (gowe:Execution.inject_bvbrc_token).
//
// The registration (checkResourceDataPlacement), the scheduler at dispatch
// (on the final merged tool and on the tool as registered) and the
// submission check call it, so all apply the same rules.
func FetchDatasetsFromDocument(hints, requirements map[string]any) ([]model.DatasetRequirement, error) {
	hintEntries, reqEntries := resourceDataEntries(hints), resourceDataEntries(requirements)
	if slices.ContainsFunc(hintEntries, IsFetchDatasetEntry) && slices.ContainsFunc(reqEntries, IsFetchDatasetEntry) {
		return nil, resourceDataErr("fetch datasets are declared under both hints and requirements; declare them in one %s", resourceDataClass)
	}
	ids := map[string]bool{}
	var fetch []model.DatasetRequirement
	for _, entry := range append(slices.Clone(hintEntries), reqEntries...) {
		if !IsFetchDatasetEntry(entry) {
			if id, _ := entry["id"].(string); strings.TrimSpace(id) != "" {
				ids[strings.TrimSpace(id)] = true
			}
		}
	}
	for _, entry := range append(slices.Clone(hintEntries), reqEntries...) {
		if !IsFetchDatasetEntry(entry) {
			continue
		}
		ds, err := parseFetchEntry(entry)
		if err != nil {
			return nil, err
		}
		if ids[ds.ID] {
			return nil, resourceDataErr("dataset id %q is declared twice", ds.ID)
		}
		ids[ds.ID] = true
		fetch = append(fetch, ds)
	}
	if len(fetch) == 0 {
		return nil, nil
	}
	if len(fetch) > maxFetchDatasets {
		return nil, resourceDataErr("at most %d fetch datasets per tool, got %d", maxFetchDatasets, len(fetch))
	}
	for i, a := range fetch {
		for _, b := range fetch[i+1:] {
			if a.SHA256 == b.SHA256 {
				return nil, resourceDataErr("datasets %q and %q have the same sha256", a.ID, b.ID)
			}
			if pathWithin(a.Path, b.Path) || pathWithin(b.Path, a.Path) {
				return nil, resourceDataErr("datasets %q and %q: path %q and %q are equal or nested", a.ID, b.ID, a.Path, b.Path)
			}
		}
	}
	image, err := ImageSpecFromDocument(hints, requirements)
	if err != nil {
		return nil, err
	}
	if image != nil {
		for _, ds := range fetch {
			if ds.SHA256 == image.SHA256 {
				return nil, resourceDataErr("dataset %q has the sha256 of the tool's container image (%s)", ds.ID, imageHintClass)
			}
		}
	}
	host := fetch[0].Host
	if image != nil {
		host = image.Host
	}
	for _, ds := range fetch {
		if ds.Host != host {
			return nil, resourceDataErr("dataset %q is on Shock host %q, but the tool's Shock artifacts are on %q: a tool's Shock image and fetch datasets name one host", ds.ID, ds.Host, host)
		}
	}
	if !hasDockerPull(hints, requirements) {
		return nil, resourceDataErr("a tool with a fetch dataset needs a container (DockerRequirement.dockerPull)")
	}
	if goweMap, ok := executionHintMap(hints); ok {
		if inject, _ := goweMap["inject_bvbrc_token"].(bool); inject {
			return nil, resourceDataErr("gowe:Execution.inject_bvbrc_token is not supported for a tool with a fetch dataset")
		}
	}
	return fetch, nil
}

// FetchDatasetsFromTool is FetchDatasetsFromDocument on a tool document as
// a task carries it (task.Tool: its "hints" and "requirements" maps).
func FetchDatasetsFromTool(tool map[string]any) ([]model.DatasetRequirement, error) {
	hints, _ := tool["hints"].(map[string]any)
	reqs, _ := tool["requirements"].(map[string]any)
	return FetchDatasetsFromDocument(hints, reqs)
}

// parseFetchEntry parses one fetch entry with strict keys (see
// FetchDatasetsFromDocument).
func parseFetchEntry(entry map[string]any) (model.DatasetRequirement, error) {
	ds := model.DatasetRequirement{Mode: model.DatasetModeFetch, ImageSrc: "/"}
	id, _ := entry["id"].(string)
	if !fetchDatasetIDPattern.MatchString(id) {
		return ds, resourceDataErr("fetch dataset id %q: 1 to 64 characters of [A-Za-z0-9._-]", id)
	}
	ds.ID = id
	where := fmt.Sprintf("fetch dataset %q", id)
	text := func(key string) (string, error) {
		s, ok := entry[key].(string)
		if !ok {
			return "", resourceDataErr("%s: %s must be a string", where, key)
		}
		return s, nil
	}
	for _, key := range slices.Sorted(maps.Keys(entry)) { // sorted: the first bad key is reported, always the same
		var err error
		switch key {
		case "class", "id", "mode":
		case "source":
			var src string
			if src, err = text(key); err == nil {
				ds.Host, ds.NodeID, err = staging.ParseShockImageRef(src)
				if err != nil {
					return ds, fmt.Errorf("%w: %s: source: %w", ErrInvalidResourceData, where, err)
				}
				ds.Source = src
			}
		case "sha256":
			if ds.SHA256, err = text(key); err == nil && !imageSHA256Pattern.MatchString(ds.SHA256) {
				err = resourceDataErr("%s: sha256 must be 64 lower-case hex digits", where)
			}
		case "size_bytes":
			var n int64
			if n, err = positiveInt64Value(entry[key]); err != nil {
				err = resourceDataErr("%s: size_bytes must be an integer >= 1: %v", where, err)
			}
			ds.SizeBytes = n
		case "format":
			if ds.Format, err = text(key); err == nil && ds.Format != model.ArtifactFormatSquashFS {
				err = resourceDataErr("%s: format %q is not supported (yet); the only format is %s", where, ds.Format, model.ArtifactFormatSquashFS)
			}
		case "path":
			if ds.Path, err = text(key); err == nil {
				err = checkFetchPath(where, ds.Path)
			}
		case "image_src":
			if ds.ImageSrc, err = text(key); err == nil {
				err = checkFetchImageSrc(where, ds.ImageSrc)
			}
		case "size":
			err = resourceDataErr("%s: size is not accepted; give size_bytes", where)
		default:
			err = resourceDataErr("%s: unknown key %q (id, mode, source, sha256, size_bytes, format, path, image_src)", where, key)
		}
		if err != nil {
			return ds, err
		}
	}
	for _, req := range []struct {
		key   string
		unset bool
	}{
		{"source", ds.Source == ""},
		{"sha256", ds.SHA256 == ""},
		{"size_bytes", ds.SizeBytes == 0},
		{"format", ds.Format == ""},
		{"path", ds.Path == ""},
	} {
		if req.unset {
			return ds, resourceDataErr("%s: %s is required", where, req.key)
		}
	}
	return ds, nil
}

// checkFetchPath checks a fetch entry's path, the container directory it is
// mounted at: absolute, clean, at most maxFetchPathLen bytes, every
// component 1..255 characters of [A-Za-z0-9._-] other than "." and "..",
// and strictly below one of fetchPathRoots.
func checkFetchPath(where, p string) error {
	if err := checkContainerPath(p); err != nil {
		return resourceDataErr("%s: path %q: %v", where, p, err)
	}
	for _, root := range fetchPathRoots {
		if strings.HasPrefix(p, root+"/") {
			return nil
		}
	}
	return resourceDataErr("%s: path %q must lie below %s", where, p, strings.Join(fetchPathRoots, " or "))
}

// checkFetchImageSrc checks a fetch entry's image_src, the directory of the
// image mounted at path: "/" or a path checkContainerPath accepts.
func checkFetchImageSrc(where, p string) error {
	if p == "/" {
		return nil
	}
	if err := checkContainerPath(p); err != nil {
		return resourceDataErr("%s: image_src %q: %v", where, p, err)
	}
	return nil
}

// checkContainerPath checks an absolute, clean path other than "/" of at
// most maxFetchPathLen bytes whose every component matches
// fetchPathComponentPattern and is not "." or "..".
func checkContainerPath(p string) error {
	if len(p) > maxFetchPathLen {
		return fmt.Errorf("longer than %d bytes", maxFetchPathLen)
	}
	if !strings.HasPrefix(p, "/") || p == "/" || pathpkg.Clean(p) != p {
		return errors.New("must be an absolute, clean path below /")
	}
	for _, c := range strings.Split(p[1:], "/") {
		if c == "." || c == ".." || !fetchPathComponentPattern.MatchString(c) {
			return fmt.Errorf("component %q: 1 to 255 characters of [A-Za-z0-9._-], not . or ..", c)
		}
	}
	return nil
}

// pathWithin reports whether p is dir or lies below it.
func pathWithin(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// hasDockerPull reports whether hints or requirements declare a
// DockerRequirement with a dockerPull.
func hasDockerPull(hints, requirements map[string]any) bool {
	for _, m := range []map[string]any{hints, requirements} {
		dr, _ := m["DockerRequirement"].(map[string]any)
		if pull, _ := dr["dockerPull"].(string); pull != "" {
			return true
		}
	}
	return false
}

// withoutFetchDatasets returns hints without the fetch entries of its
// gowe:ResourceData (a copy when anything is removed, hints itself
// otherwise; the key is dropped when no entry is left): what a bare tool's
// synthetic step gets of the tool's hints (wrapToolAsWorkflow). A fetch
// dataset stays the tool's own.
func withoutFetchDatasets(hints map[string]any) map[string]any {
	rd, ok := hints[resourceDataClass].(map[string]any)
	if !ok || !hasFetchEntry(hints) {
		return hints
	}
	list, _ := rd["datasets"].([]any)
	var kept []any
	for _, d := range list {
		if dm, ok := d.(map[string]any); ok && IsFetchDatasetEntry(dm) {
			continue
		}
		kept = append(kept, d)
	}
	out := maps.Clone(hints)
	if len(kept) == 0 {
		delete(out, resourceDataClass)
		return out
	}
	body := maps.Clone(rd)
	body["datasets"] = kept
	out[resourceDataClass] = body
	return out
}

// checkFetchTypos refuses (registration only) a gowe:ResourceData entry
// that carries a fetch-only key (fetchOnlyKeys) while its mode is not
// fetch: a misspelt mode would otherwise make it a cache dataset.
func checkFetchTypos(where string, ms ...map[string]any) error {
	for _, m := range ms {
		for _, entry := range resourceDataEntries(m) {
			if IsFetchDatasetEntry(entry) {
				continue
			}
			for _, key := range fetchOnlyKeys {
				if _, ok := entry[key]; ok {
					mode, _ := entry["mode"].(string)
					return resourceDataErr("%s: dataset %v has %s, which only a mode: fetch entry has, but its mode is %q", where, entry["id"], key, mode)
				}
			}
		}
	}
	return nil
}

// resourceDataKeyNearMiss returns the first key (sorted) of m that is not
// the literal gowe:ResourceData but looks meant as it (equal to it ignoring
// case, ending in "#ResourceData", or "<prefix>:ResourceData" where the
// document's $namespaces maps prefix to goweNamespaceURI) and holds a fetch
// entry; "" when there is none. Only the literal key is read, so such a key
// would silently drop the dataset.
func resourceDataKeyNearMiss(m map[string]any, namespaces map[string]string) string {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if k == resourceDataClass {
			continue
		}
		prefix, prefixed := strings.CutSuffix(k, ":ResourceData")
		if !strings.EqualFold(k, resourceDataClass) && !strings.HasSuffix(k, "#ResourceData") &&
			!(prefixed && namespaces[prefix] == goweNamespaceURI) {
			continue
		}
		rd, _ := m[k].(map[string]any)
		if slices.ContainsFunc(datasetEntries(rd), IsFetchDatasetEntry) {
			return k
		}
	}
	return ""
}

// checkResourceDataPlacement checks every gowe:ResourceData fetch entry of a
// document at any depth (the sub-workflows included), so registration gives
// the early 400 wherever one appears: a fetch entry is declared only in a
// CommandLineTool's own document; on a workflow (it would be merged into
// every tool), a workflow step or an ExpressionTool it is refused, and every
// CommandLineTool must pass FetchDatasetsFromDocument. With registration
// (CheckResourceDataRegistration), everywhere also an entry with a fetch-only
// key and another mode (checkFetchTypos) and a near-miss spelling of the key
// holding a fetch entry (resourceDataKeyNearMiss) are refused: only for a new
// document, never for a stored one parsed again (submission, sub-workflow).
// namespaces are the top-level document's $namespaces.
func checkResourceDataPlacement(graph *cwl.GraphDocument, namespaces map[string]string, registration bool) error {
	if graph == nil {
		return nil
	}
	check := func(where string, allowFetch bool, ms ...map[string]any) error {
		for _, m := range ms {
			if registration {
				if k := resourceDataKeyNearMiss(m, namespaces); k != "" {
					return resourceDataErr("%s: key %q is not recognized; write it exactly %q", where, k, resourceDataClass)
				}
			}
			if !allowFetch && hasFetchEntry(m) {
				return resourceDataErr("a fetch dataset is declared on %s; declare it on the CommandLineTool", where)
			}
		}
		if !registration {
			return nil
		}
		return checkFetchTypos(where, ms...)
	}
	if wf := graph.Workflow; wf != nil {
		if err := check("workflow "+wf.ID, false, wf.Hints, wf.Requirements); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(wf.Steps)) {
			st := wf.Steps[id]
			if err := check("step "+id, false, st.Hints, st.Requirements); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.Tools)) {
		t := graph.Tools[id]
		if t == nil {
			continue
		}
		if err := check("tool "+id, true, t.Hints, t.Requirements); err != nil {
			return err
		}
		if _, err := FetchDatasetsFromDocument(t.Hints, t.Requirements); err != nil {
			return fmt.Errorf("tool %s: %w", id, err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.ExpressionTools)) {
		if et := graph.ExpressionTools[id]; et != nil {
			if err := check("ExpressionTool "+id, false, et.Hints, et.Requirements); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.SubWorkflows)) {
		if err := checkResourceDataPlacement(graph.SubWorkflows[id], namespaces, registration); err != nil {
			return err
		}
	}
	return nil
}

// CheckResourceDataRegistration applies the registration-only rules for
// gowe:ResourceData (misspelt mode, near-miss key; see
// checkResourceDataPlacement) to a document about to be registered or to
// replace one; ToModel applies the rest. Errors wrap ErrInvalidResourceData.
func CheckResourceDataRegistration(graph *cwl.GraphDocument) error {
	if graph == nil {
		return nil
	}
	return checkResourceDataPlacement(graph, graph.Namespaces, true)
}
