package parser

import (
	"strings"
	"testing"
)

func TestParseGraph_NonFiniteNumberRefused(t *testing.T) {
	doc := func(cores string) []byte {
		return []byte(`cwlVersion: v1.2
class: CommandLineTool
id: t
requirements:
  ResourceRequirement: {coresMin: ` + cores + `}
baseCommand: [echo]
inputs: []
outputs: []
`)
	}
	for _, value := range []string{".nan", ".inf", "-.inf"} {
		_, err := testParser().ParseGraph(doc(value))
		if err == nil || !strings.Contains(err.Error(), "not finite") {
			t.Errorf("%s: err = %v, want a non-finite number error", value, err)
		}
	}
	if _, err := testParser().ParseGraph(doc("1.5")); err != nil {
		t.Errorf("finite number refused: %v", err)
	}
}
