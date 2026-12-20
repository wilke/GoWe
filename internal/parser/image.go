package parser

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"

	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// imageHintClass is the hints/requirements key of the gowe:Image extension:
// the content pin of a container image stored as a Shock node. Only the
// literal key is read (like gowe:Service), and only from a tool document.
const imageHintClass = "gowe:Image"

// imageSHA256Pattern is gowe:Image.sha256: 64 lower-case hex digits.
var imageSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// imageErr returns an ErrInvalidContainerImage error with the given text.
func imageErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidContainerImage, fmt.Sprintf(format, args...))
}

// ImageSpecFromDocument returns the Shock image of a tool document (its
// hints and requirements maps; nil when the tool has none), or an
// ErrInvalidContainerImage error for any inconsistency:
//
//   - a DockerRequirement.dockerPull starting with "shock://" (any letter
//     case) must be exactly "shock://<host>/node/<uuid>"
//     (staging.ParseShockImageRef), and the tool must declare gowe:Image
//     with its sha256;
//   - gowe:Image without a Shock dockerPull is refused;
//   - a Shock reference in gowe:Execution.docker_image or
//     DockerRequirement.dockerImageId is refused;
//   - a Shock image must be the tool's only image: every dockerPull (hints
//     and requirements) equal, no dockerImageId, no
//     gowe:Execution.docker_image.
//
// The registration (extractStepHintsNS) and the scheduler at dispatch (on
// the final merged tool) call it, so both apply the same rules.
func ImageSpecFromDocument(hints, requirements map[string]any) (*model.ImageSpec, error) {
	spec, err := parseImageHint(hints, requirements)
	if err != nil {
		return nil, err
	}
	dockerImage := ""
	if goweMap, ok := executionHintMap(hints); ok {
		dockerImage, _ = goweMap["docker_image"].(string)
		if staging.IsShockImageRef(dockerImage) {
			return nil, imageErr("gowe:Execution.docker_image %q: a Shock image is declared only as DockerRequirement.dockerPull", dockerImage)
		}
	}
	var pulls []string
	hasImageID := false
	for _, m := range []map[string]any{hints, requirements} {
		dr, ok := m["DockerRequirement"].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := dr["dockerImageId"].(string); ok && ref != "" {
			if staging.IsShockImageRef(ref) {
				return nil, imageErr("DockerRequirement.dockerImageId %q: a Shock image is declared only as DockerRequirement.dockerPull", ref)
			}
			hasImageID = true
		}
		if ref, ok := dr["dockerPull"].(string); ok && ref != "" {
			pulls = append(pulls, ref)
		}
	}
	shockRef := ""
	for _, ref := range pulls {
		if staging.IsShockImageRef(ref) {
			shockRef = ref
			break
		}
	}
	if shockRef == "" {
		if spec != nil {
			return nil, imageErr("gowe:Image is declared but DockerRequirement.dockerPull is not a Shock image reference (shock://<host>/node/<uuid>)")
		}
		return nil, nil
	}
	host, node, err := staging.ParseShockImageRef(shockRef)
	if err != nil {
		return nil, fmt.Errorf("%w: DockerRequirement.dockerPull: %w", ErrInvalidContainerImage, err)
	}
	for _, ref := range pulls {
		if ref != shockRef {
			return nil, imageErr("DockerRequirement.dockerPull is %q and %q; a Shock image must be the tool's only image", shockRef, ref)
		}
	}
	if hasImageID {
		return nil, imageErr("DockerRequirement.dockerImageId cannot be combined with the Shock image %q", shockRef)
	}
	if dockerImage != "" {
		return nil, imageErr("gowe:Execution.docker_image cannot be combined with the Shock image %q (it would replace it)", shockRef)
	}
	if spec == nil {
		return nil, imageErr("DockerRequirement.dockerPull %q is a Shock image; the tool must declare %s with its sha256", shockRef, imageHintClass)
	}
	spec.Host, spec.NodeID = host, node
	return spec, nil
}

// parseImageHint parses gowe:Image from hints or requirements (nil when
// neither declares it; both is an error): sha256 required (64 lower-case
// hex digits), size_bytes optional (an integer >= 1), "class" allowed
// (list-form hints); any other key is an error, so a typo never drops the
// pin silently.
func parseImageHint(hints, requirements map[string]any) (*model.ImageSpec, error) {
	raw, inHints := hints[imageHintClass]
	if reqRaw, inReqs := requirements[imageHintClass]; inReqs {
		if inHints {
			return nil, imageErr("%s is declared under both hints and requirements; declare it once", imageHintClass)
		}
		raw = reqRaw
	} else if !inHints {
		return nil, nil
	}
	body, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return nil, imageErr("%s must be a mapping, got %T", imageHintClass, raw)
	}
	var spec model.ImageSpec
	for _, key := range slices.Sorted(maps.Keys(body)) { // sorted: the first bad key is reported, always the same
		v := body[key]
		switch key {
		case "class":
		case "sha256":
			s, ok := v.(string)
			if !ok || !imageSHA256Pattern.MatchString(s) {
				return nil, imageErr("%s.sha256 must be 64 lower-case hex digits", imageHintClass)
			}
			spec.SHA256 = s
		case "size_bytes":
			n, err := positiveInt64Value(v)
			if err != nil {
				return nil, imageErr("%s.size_bytes must be an integer >= 1: %v", imageHintClass, err)
			}
			spec.SizeBytes = n
		default:
			return nil, imageErr("%s: unknown key %q (sha256, size_bytes)", imageHintClass, key)
		}
	}
	if spec.SHA256 == "" {
		return nil, imageErr("%s.sha256 is required", imageHintClass)
	}
	return &spec, nil
}

// positiveInt64Value returns v as an integer >= 1: an integer type, or a
// float64 holding an exact integer (a JSON number) up to 2^53.
func positiveInt64Value(v any) (int64, error) {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case uint64:
		if x > math.MaxInt64 {
			return 0, fmt.Errorf("%v is too large", x)
		}
		n = int64(x)
	case float64:
		if x != math.Trunc(x) || math.Abs(x) > 1<<53 {
			return 0, fmt.Errorf("%v is not an exact integer", x)
		}
		n = int64(x)
	default:
		return 0, fmt.Errorf("%v (%T) is not an integer", v, v)
	}
	if n < 1 {
		return 0, fmt.Errorf("%d is out of range (must be >= 1)", n)
	}
	return n, nil
}

// withoutShockImage returns hints without gowe:Image and without a
// DockerRequirement whose dockerPull is a Shock reference (a copy when
// anything is removed, hints itself otherwise): what a bare tool's
// synthetic step gets of the tool's hints (parseBareTool).
func withoutShockImage(hints map[string]any) map[string]any {
	dr, _ := hints["DockerRequirement"].(map[string]any)
	pull, _ := dr["dockerPull"].(string)
	shockPull := staging.IsShockImageRef(pull)
	if _, pin := hints[imageHintClass]; !pin && !shockPull {
		return hints
	}
	out := maps.Clone(hints)
	delete(out, imageHintClass)
	if shockPull {
		delete(out, "DockerRequirement")
	}
	return out
}

// hasImageHint reports whether a hints or requirements map declares
// gowe:Image.
func hasImageHint(hints, requirements map[string]any) bool {
	_, inHints := hints[imageHintClass]
	_, inReqs := requirements[imageHintClass]
	return inHints || inReqs
}

// checkImagePlacement refuses gowe:Image declared anywhere but on a
// CommandLineTool: on a workflow (it would be merged into every tool), on
// a workflow step, or on an ExpressionTool, at any depth. The image pin is
// part of the tool document only.
func checkImagePlacement(graph *cwl.GraphDocument) error {
	if graph == nil {
		return nil
	}
	if wf := graph.Workflow; wf != nil {
		if hasImageHint(wf.Hints, wf.Requirements) {
			return imageErr("%s is declared on workflow %s; declare it on the CommandLineTool", imageHintClass, wf.ID)
		}
		for _, id := range slices.Sorted(maps.Keys(wf.Steps)) {
			st := wf.Steps[id]
			if hasImageHint(st.Hints, st.Requirements) {
				return imageErr("%s is declared on step %s; declare it on the CommandLineTool", imageHintClass, id)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.ExpressionTools)) {
		if et := graph.ExpressionTools[id]; et != nil && hasImageHint(et.Hints, et.Requirements) {
			return imageErr("%s is declared on ExpressionTool %s; only a CommandLineTool runs an image", imageHintClass, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.SubWorkflows)) {
		if err := checkImagePlacement(graph.SubWorkflows[id]); err != nil {
			return err
		}
	}
	return nil
}
