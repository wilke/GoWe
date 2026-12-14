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

func TestParseGraph_NonStringKeyRefused(t *testing.T) {
	for name, hints := range map[string]string{
		"nan under an int key":  `{"x:Custom": {1: .nan}}`,
		"int key":               `{"x:Custom": {1: a}}`,
		"bool key":              `{"x:Custom": {true: a}}`,
		"nested in a list item": `{"x:Custom": {items: [{2: b}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := testParser().ParseGraph([]byte(`cwlVersion: v1.2
class: CommandLineTool
id: t
$namespaces: {x: "https://example.org/x#"}
hints: ` + hints + `
baseCommand: [echo]
inputs: []
outputs: []
`))
			if err == nil || !(strings.Contains(err.Error(), "not a string") || strings.Contains(err.Error(), "not finite")) {
				t.Errorf("err = %v, want a refusal", err)
			}
		})
	}
}
