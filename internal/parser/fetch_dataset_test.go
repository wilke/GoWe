package parser

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

const (
	testDataSHA   = "a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000"
	testDataSHA2  = "b528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000"
	testDataNode2 = "1f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
	testDataSrc   = "shock://Shock.Example.org:443/node/" + testShockNode
	testDataSrc2  = "shock://shock.example.org/node/" + testDataNode2
)

// fetchEntry is one YAML datasets entry (indented for a tool's
// gowe:ResourceData under hints or requirements) with the given extra lines.
func fetchEntry(id, src, sha, path string, extra ...string) string {
	s := "      - id: " + id + "\n        mode: fetch\n        source: \"" + src + "\"\n        sha256: " + sha +
		"\n        size_bytes: 25500000000\n        format: squashfs\n        path: " + path + "\n"
	for _, e := range extra {
		s += "        " + e + "\n"
	}
	return s
}

// fetchTool is a bare CommandLineTool with a container (unless noDocker)
// and gowe:ResourceData under section holding entries.
func fetchTool(section, entries string, extra string) string {
	return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
class: CommandLineTool
baseCommand: [echo]
inputs: []
outputs: []
` + section + `:
  gowe:ResourceData:
    datasets:
` + entries + extra
}

const dockerReqs = "requirements:\n  DockerRequirement:\n    dockerPull: python.sif\n"

func toModelErr(t *testing.T, doc string) error {
	t.Helper()
	p := testParser()
	graph, err := p.ParseGraph([]byte(doc))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	if _, err = p.ToModel(graph, "w"); err != nil {
		return err
	}
	return CheckResourceDataRegistration(graph)
}

// The registration-only rules (misspelt mode, near-miss key) are not part of
// ToModel, which also parses stored documents again (submission,
// sub-workflow): a stored workflow with such an entry still parses, its
// registration anew is refused.
func TestToModel_FetchDatasetRegistrationOnly(t *testing.T) {
	ok := fetchEntry("w", testDataSrc, testDataSHA, "/models/hub")
	for name, doc := range map[string]string{
		"typo in mode":                  fetchTool("hints", strings.Replace(ok, "mode: fetch", "mode: fecth", 1), dockerReqs),
		"fetch key on a prestage entry": fetchTool("hints", "      - id: ref\n        mode: prestage\n        sha256: "+testDataSHA+"\n", dockerReqs),
		"near-miss key":                 strings.Replace(fetchTool("hints", ok, dockerReqs), "gowe:ResourceData", "gowe:resourcedata", 1),
	} {
		t.Run(name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(doc))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			if _, err := p.ToModel(graph, "w"); err != nil {
				t.Fatalf("ToModel: %v, want accepted", err)
			}
			if err := CheckResourceDataRegistration(graph); !errors.Is(err, ErrInvalidResourceData) {
				t.Fatalf("CheckResourceDataRegistration = %v, want ErrInvalidResourceData", err)
			}
		})
	}
}

// TestToModel_FetchDataset checks the registration grammar of a fetch
// dataset (gowe:ResourceData mode: fetch): every refusal is
// ErrInvalidResourceData (HTTP 400), or ErrInvalidContainerImage for an
// invalid Shock image.
func TestToModel_FetchDataset(t *testing.T) {
	ok := fetchEntry("w", testDataSrc, testDataSHA, "/models/hub")
	var nine string
	for i := 0; i < 9; i++ {
		nine += fetchEntry(fmt.Sprintf("w%d", i), testDataSrc, fmt.Sprintf("a%062x%d", 0, i), fmt.Sprintf("/models/m%d", i))
	}
	shockImage := "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n  gowe:Image:\n    sha256: " + testImageSHA + "\n"
	tests := []struct {
		name    string
		doc     string
		wantErr string // "" = accepted
	}{
		{"accepted", fetchTool("hints", ok, dockerReqs), ""},
		{"under requirements", fetchTool("requirements", ok, "  DockerRequirement:\n    dockerPull: python.sif\n"), ""},
		{"mode in other case and spaces", fetchTool("hints", strings.Replace(ok, "mode: fetch", "mode: \" Fetch \"", 1), dockerReqs), ""},
		{"image_src", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub/models--org--name", "image_src: /models--org--name"), dockerReqs), ""},
		{"with prestage and cache entries", fetchTool("hints", ok+"      - id: ref\n        mode: prestage\n      - id: c\n", dockerReqs), ""},
		{"Shock image on the same host", fetchTool("hints", ok, shockImage), ""},
		{"two datasets", fetchTool("hints", ok+fetchEntry("w2", testDataSrc2, testDataSHA2, "/models/other"), dockerReqs), ""},
		{"long component", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/"+strings.Repeat("a", 255)), dockerReqs), ""},

		{"missing source", fetchTool("hints", strings.Replace(ok, "        source: \""+testDataSrc+"\"\n", "", 1), dockerReqs), "source is required"},
		{"missing sha256", fetchTool("hints", strings.Replace(ok, "        sha256: "+testDataSHA+"\n", "", 1), dockerReqs), "sha256 is required"},
		{"missing size_bytes", fetchTool("hints", strings.Replace(ok, "        size_bytes: 25500000000\n", "", 1), dockerReqs), "size_bytes is required"},
		{"missing format", fetchTool("hints", strings.Replace(ok, "        format: squashfs\n", "", 1), dockerReqs), "format is required"},
		{"missing path", fetchTool("hints", strings.Replace(ok, "        path: /models/hub\n", "", 1), dockerReqs), "path is required"},
		{"bad id", fetchTool("hints", fetchEntry("w/x", testDataSrc, testDataSHA, "/models/hub"), dockerReqs), "fetch dataset id"},
		{"non-shock source", fetchTool("hints", fetchEntry("w", "https://h/x", testDataSHA, "/models/hub"), dockerReqs), "source"},
		{"source without host", fetchTool("hints", fetchEntry("w", "shock://"+testShockNode, testDataSHA, "/models/hub"), dockerReqs), "host is required"},
		{"upper-case sha256", fetchTool("hints", fetchEntry("w", testDataSrc, strings.ToUpper(testDataSHA), "/models/hub"), dockerReqs), "64 lower-case hex"},
		{"zero size", fetchTool("hints", strings.Replace(ok, "25500000000", "0", 1), dockerReqs), "size_bytes"},
		{"size too large", fetchTool("hints", strings.Replace(ok, "25500000000", "9007199254740993", 1), dockerReqs), "size_bytes"},
		{"tar format", fetchTool("hints", strings.Replace(ok, "format: squashfs", "format: tar", 1), dockerReqs), "not supported (yet)"},
		{"size key", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub", "size: 25GB"), dockerReqs), "give size_bytes"},
		{"unknown key", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub", "sha265: x"), dockerReqs), `unknown key "sha265"`},
		{"path outside the roots", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/opt/models"), dockerReqs), "must lie below /models"},
		{"path is the root", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models"), dockerReqs), "must lie below /models"},
		{"path /etc", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/etc/x"), dockerReqs), "must lie below"},
		{"relative path", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "models/hub"), dockerReqs), "absolute, clean"},
		{"unclean path", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/a/../b"), dockerReqs), "absolute, clean"},
		{"trailing slash", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub/"), dockerReqs), "absolute, clean"},
		{"comma in path", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "\"/models/a,ro\""), dockerReqs), "component"},
		{"colon in path", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "\"/models/a:b\""), dockerReqs), "component"},
		{"component too long", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/"+strings.Repeat("a", 256)), dockerReqs), "component"},
		{"path too long", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/"+strings.Repeat(strings.Repeat("a", 200)+"/", 6)+"a"), dockerReqs), "longer than 1024"},
		{"bad image_src", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub", "image_src: a/b"), dockerReqs), "image_src"},
		{"image_src with dots", fetchTool("hints", fetchEntry("w", testDataSrc, testDataSHA, "/models/hub", "image_src: /a/../b"), dockerReqs), "image_src"},
		{"too many", fetchTool("hints", nine, dockerReqs), "at most 8"},
		{"duplicate id", fetchTool("hints", ok+fetchEntry("w", testDataSrc2, testDataSHA2, "/models/other"), dockerReqs), "declared twice"},
		{"id of a prestage entry", fetchTool("hints", ok+"      - id: \" w \"\n        mode: prestage\n", dockerReqs), "declared twice"},
		{"duplicate sha", fetchTool("hints", ok+fetchEntry("w2", testDataSrc2, testDataSHA, "/models/other"), dockerReqs), "same sha256"},
		{"same path", fetchTool("hints", ok+fetchEntry("w2", testDataSrc2, testDataSHA2, "/models/hub"), dockerReqs), "nested"},
		{"nested path", fetchTool("hints", ok+fetchEntry("w2", testDataSrc2, testDataSHA2, "/models/hub/x"), dockerReqs), "nested"},
		{"sha of the image", fetchTool("hints", fetchEntry("w", testDataSrc, testImageSHA, "/models/hub"), shockImage), "container image"},
		{"two hosts", fetchTool("hints", ok+fetchEntry("w2", "shock://other.example.org/node/"+testDataNode2, testDataSHA2, "/models/other"), dockerReqs), "one host"},
		{"image on another host", fetchTool("hints", ok, strings.Replace(shockImage, "Shock.Example.org:443", "other.example.org", 1)), "one host"},
		{"both sections", fetchTool("hints", ok, "requirements:\n  DockerRequirement:\n    dockerPull: python.sif\n  gowe:ResourceData:\n    datasets:\n"+fetchEntry("w2", testDataSrc2, testDataSHA2, "/models/other")), "both hints and requirements"},
		{"no container", fetchTool("hints", ok, ""), "needs a container"},
		{"dockerImageId only", fetchTool("hints", ok, "requirements:\n  DockerRequirement:\n    dockerImageId: x\n"), "needs a container"},
		{"typo in mode", fetchTool("hints", strings.Replace(ok, "mode: fetch", "mode: fecth", 1), dockerReqs), "only a mode: fetch entry has"},
		{"fetch key on a prestage entry", fetchTool("hints", "      - id: ref\n        mode: prestage\n        format: squashfs\n", dockerReqs), "only a mode: fetch entry has"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := toModelErr(t, tt.doc)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ToModel: %v", err)
				}
				return
			}
			if !(errors.Is(err, ErrInvalidResourceData) || errors.Is(err, ErrInvalidContainerImage)) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want ErrInvalidResourceData containing %q", err, tt.wantErr)
			}
		})
	}
}

// A fetch dataset cannot be combined with token injection.
func TestToModel_FetchDatasetTokenInjection(t *testing.T) {
	doc := `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
class: CommandLineTool
baseCommand: [echo]
inputs: []
outputs: []
requirements:
  DockerRequirement:
    dockerPull: python.sif
hints:
  gowe:Execution:
    inject_bvbrc_token: true
  gowe:ResourceData:
    datasets:
` + fetchEntry("w", testDataSrc, testDataSHA, "/models/hub")
	if err := toModelErr(t, doc); !errors.Is(err, ErrInvalidResourceData) || !strings.Contains(err.Error(), "inject_bvbrc_token") {
		t.Fatalf("err = %v, want the token injection refusal", err)
	}
}

// TestToModel_FetchDatasetPlacement checks that a fetch entry is read from
// a CommandLineTool document only: on a workflow, a step or an
// ExpressionTool it is refused, at any depth; a near-miss spelling of the
// key holding one is refused too.
func TestToModel_FetchDatasetPlacement(t *testing.T) {
	entry := func(indent string) string {
		return indent + "gowe:ResourceData:\n" + indent + "  datasets:\n" +
			strings.ReplaceAll(fetchEntry("w", testDataSrc, testDataSHA, "/models/hub"), "      ", indent+"    ")
	}
	doc := func(where, block string) string {
		ins := func(w string) string {
			if w == where {
				return block
			}
			return ""
		}
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
  gw: https://github.com/wilke/GoWe#
$graph:
- id: leaf
  class: CommandLineTool
  baseCommand: ["true"]
  requirements:
    DockerRequirement:
      dockerPull: python.sif
` + ins("tool") + `  inputs: []
  outputs: []
- id: expr
  class: ExpressionTool
  requirements:
    InlineJavascriptRequirement: {}
` + ins("expr") + `  inputs: []
  outputs: []
  expression: "${return {};}"
- id: sub
  class: Workflow
` + ins("wf:sub") + `  inputs: []
  outputs: []
  steps:
    leaf_step:
      run: "#leaf"
      in: []
      out: []
` + ins("step:sub") + `- id: main
  class: Workflow
  requirements:
    SubworkflowFeatureRequirement: {}
` + ins("wf:main") + `  inputs: []
  outputs: []
  steps:
    outer:
      run: "#sub"
      in: []
      out: []
` + ins("step:main") + `    e:
      run: "#expr"
      in: []
      out: []
`
	}
	tests := []struct {
		name, where, block, wantErr string
	}{
		{"nested tool hints", "tool", "  hints:\n" + entry("    "), ""},
		{"nested tool, invalid", "tool", "  hints:\n" + strings.Replace(entry("    "), "/models/hub", "/etc/x", 1), "must lie below"},
		{"workflow hints", "wf:main", "  hints:\n" + entry("    "), "workflow main"},
		{"sub-workflow requirements", "wf:sub", "  hints:\n" + entry("    "), "workflow sub"},
		{"step hints", "step:main", "      hints:\n" + entry("        "), "step outer"},
		{"nested step requirements", "step:sub", "      requirements:\n" + entry("        "), "step leaf_step"},
		{"ExpressionTool", "expr", "  hints:\n" + entry("    "), "ExpressionTool expr"},
		{"near-miss prefix", "tool", "  hints:\n" + strings.Replace(entry("    "), "gowe:ResourceData", "gw:ResourceData", 1), `key "gw:ResourceData"`},
		{"near-miss URI", "tool", "  hints:\n" + strings.Replace(entry("    "), "gowe:ResourceData", "\"https://github.com/wilke/GoWe#ResourceData\"", 1), "#ResourceData"},
		{"near-miss case", "tool", "  hints:\n" + strings.Replace(entry("    "), "gowe:ResourceData", "gowe:resourcedata", 1), "gowe:resourcedata"},
		{"typo on a workflow", "wf:main", "  hints:\n    gowe:ResourceData:\n      datasets:\n        - id: x\n          mode: cache\n          sha256: " + testDataSHA + "\n", "only a mode: fetch entry has"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := toModelErr(t, doc(tt.where, tt.block))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ToModel: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidResourceData) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want ErrInvalidResourceData containing %q", err, tt.wantErr)
			}
		})
	}
}

// A bare tool's synthetic step does not carry the tool's fetch entries (a
// step never declares one), and the existing dataset parser skips them: the
// step's datasets are the tool's other entries only.
func TestToModel_FetchDatasetBareTool(t *testing.T) {
	for name, tc := range map[string]struct {
		entries string
		want    []model.DatasetRequirement
	}{
		"fetch only": {fetchEntry("w", testDataSrc, testDataSHA, "/models/hub"), nil},
		"fetch and prestage": {fetchEntry("w", testDataSrc, testDataSHA, "/models/hub") + "      - id: ref\n        mode: Prestage\n",
			[]model.DatasetRequirement{{ID: "ref", Mode: "prestage"}}},
	} {
		t.Run(name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(fetchTool("hints", tc.entries, dockerReqs)))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			hints := graph.Workflow.Steps["run_tool"].Hints
			if DocumentHasFetchEntry(hints, nil) {
				t.Fatalf("step hints carry a fetch entry: %v", hints)
			}
			mw, err := p.ToModel(graph, "w")
			if err != nil {
				t.Fatalf("ToModel: %v", err)
			}
			var got []model.DatasetRequirement
			if h := mw.Steps[0].Hints; h != nil {
				got = h.RequiredDatasets
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("step datasets = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestFetchDatasetsFromDocument checks the entries built from a (merged)
// tool's maps: host normalised, node id taken, image_src defaulted, JSON
// numbers accepted, document order kept; none without a fetch entry.
func TestFetchDatasetsFromDocument(t *testing.T) {
	reqs := map[string]any{"DockerRequirement": map[string]any{"dockerPull": "python.sif"}}
	hints := map[string]any{"gowe:ResourceData": map[string]any{"datasets": []any{
		map[string]any{"id": "w", "mode": "fetch", "source": testDataSrc, "sha256": testDataSHA, "size_bytes": float64(25500000000), "format": "squashfs", "path": "/models/hub"},
		map[string]any{"id": "ref", "mode": "prestage"},
		map[string]any{"id": "w2", "mode": "FETCH", "source": testDataSrc2, "sha256": testDataSHA2, "size_bytes": 7, "format": "squashfs", "path": "/models/x/y", "image_src": "/y"},
	}}}
	got, err := FetchDatasetsFromDocument(hints, reqs)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.DatasetRequirement{
		{ID: "w", Mode: "fetch", Source: testDataSrc, Host: "shock.example.org", NodeID: testShockNode, SHA256: testDataSHA, SizeBytes: 25500000000, Format: "squashfs", Path: "/models/hub", ImageSrc: "/"},
		{ID: "w2", Mode: "fetch", Source: testDataSrc2, Host: "shock.example.org", NodeID: testDataNode2, SHA256: testDataSHA2, SizeBytes: 7, Format: "squashfs", Path: "/models/x/y", ImageSrc: "/y"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got, err := FetchDatasetsFromTool(map[string]any{"hints": map[string]any{"gowe:ResourceData": map[string]any{"datasets": []any{map[string]any{"id": "c", "mode": "cache"}}}}}); got != nil || err != nil {
		t.Errorf("no fetch entry: %+v, %v; want nil, nil", got, err)
	}
}
