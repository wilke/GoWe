package cwlexpr

import (
	"errors"

	"github.com/dop251/goja"
	"github.com/me/gowe/internal/loadcontents"
)

// ErrContentsUnavailable is matched (errors.Is) by the error of an
// evaluation that read the contents of a File marked
// loadcontents.UnavailableKey: a file whose loadContents the server did not
// apply. Such a File is seen by expressions without contents, and reading
// .contents (even inside try/catch) fails the evaluation; every other use of
// the File works as before.
var ErrContentsUnavailable = errors.New("contents not available to the server")

// ContentsUnavailableError names the input whose contents were read.
type ContentsUnavailableError struct {
	Input string // "" when not an input (self)
}

func (e *ContentsUnavailableError) Error() string {
	if e.Input == "" {
		return "contents of the file are not available to the server"
	}
	return "contents of input " + e.Input + " are not available to the server"
}

// Is makes errors.Is(err, ErrContentsUnavailable) true.
func (e *ContentsUnavailableError) Is(target error) bool { return target == ErrContentsUnavailable }

// unavailableGuard records the first read of an unavailable File's contents
// in one VM.
type unavailableGuard struct {
	read  bool
	input string
}

func (g *unavailableGuard) err() error {
	if !g.read {
		return nil
	}
	return &ContentsUnavailableError{Input: g.input}
}

// guardUnavailable returns v for the VM with every File marked unavailable
// (and every container holding one) as a JS object whose contents property
// throws and is recorded in g; v is returned unchanged when it holds none.
// The property is not enumerable, so export, JSON.stringify and Object.keys
// see the File as it is recorded (without contents, with its mark).
func guardUnavailable(vm *goja.Runtime, v any, input string, g *unavailableGuard) any {
	if !loadcontents.HasUnavailable(v) {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		o := vm.NewObject()
		for k, item := range x {
			if k == "contents" && loadcontents.IsUnavailable(x) {
				continue
			}
			_ = o.Set(k, guardUnavailable(vm, item, input, g))
		}
		if loadcontents.IsUnavailable(x) {
			getter := vm.ToValue(func(goja.FunctionCall) goja.Value {
				if !g.read {
					g.read, g.input = true, input
				}
				panic(vm.NewTypeError((&ContentsUnavailableError{Input: input}).Error()))
			})
			_ = o.DefineAccessorProperty("contents", getter, nil, goja.FLAG_TRUE, goja.FLAG_FALSE)
		}
		return o
	case []any:
		items := make([]any, len(x))
		for i, item := range x {
			items[i] = guardUnavailable(vm, item, input, g)
		}
		return vm.NewArray(items...)
	}
	return v
}

// guardInputs applies guardUnavailable to each input, named by its id.
func guardInputs(vm *goja.Runtime, inputs map[string]any, g *unavailableGuard) any {
	if !loadcontents.HasUnavailable(inputs) {
		return inputs
	}
	o := vm.NewObject()
	for k, v := range inputs {
		_ = o.Set(k, guardUnavailable(vm, v, k, g))
	}
	return o
}
