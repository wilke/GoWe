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
// in one VM. It exists only when Context.Unavailable is set: then the
// bridge's views (jsBridge) present a File marked
// loadcontents.UnavailableKey with an enumerable contents property whose
// read throws and is recorded here, so code whose result would depend on
// the contents fails loudly: a read, a copy (spread, Object.assign),
// JSON.stringify, Object.entries/values or a for...in that reads every
// property; 'contents' in f is true, as for a loaded File. The property
// cannot be set or deleted, and the mark itself is not visible to the
// expression. A File passed through unchanged is exported as the caller's
// value, mark included.
type unavailableGuard struct {
	read  bool
	input string
	top   *lazyObject // the inputs object's view
}

func (g *unavailableGuard) err() error {
	if g == nil || !g.read {
		return nil
	}
	return &ContentsUnavailableError{Input: g.input}
}

// guardedKey reports whether key is one a marked File view guards: its
// contents and the mark.
func guardedKey(key string) bool {
	return key == "contents" || key == loadcontents.UnavailableKey
}

// guardKeys returns the keys of a marked File without the mark and with
// contents.
func guardKeys(keys []string) []string {
	out := keys[:0]
	for _, k := range keys {
		if !guardedKey(k) {
			out = append(out, k)
		}
	}
	return append(out, "contents")
}

// setInputs records the view of the inputs object, whose keys name the
// inputs in errors.
func (g *unavailableGuard) setInputs(v goja.Value) {
	if obj, ok := v.(*goja.Object); ok {
		if vw := viewOf(obj); vw != nil {
			g.top, _ = vw.(*lazyObject)
		}
	}
}

// inputOf names the input v was first read from ("" when not read from an
// input, as self): the key under which the inputs view holds the view v
// was first read through. Called only for an error.
func (g *unavailableGuard) inputOf(v *viewBase) string {
	if g.top == nil {
		return ""
	}
	for ; v != nil && v.parent != nil; v = v.parent {
		if v.parent != &g.top.viewBase {
			continue
		}
		for k, val := range g.top.vals {
			if obj, ok := val.(*goja.Object); ok {
				if vw := viewOf(obj); vw != nil && vw.base() == v {
					return k
				}
			}
		}
		return ""
	}
	return ""
}

// guardGet handles the keys of a marked File view: contents throws (and is
// recorded), the mark is hidden. handled is false for every other key.
func (o *lazyObject) guardGet(key string) (v goja.Value, handled bool) {
	switch key {
	case "contents":
		g := o.b.guard
		input := g.inputOf(&o.viewBase)
		if !g.read {
			g.read, g.input = true, input
		}
		panic(o.b.vm.NewTypeError((&ContentsUnavailableError{Input: input}).Error()))
	case loadcontents.UnavailableKey:
		return nil, true
	}
	return nil, false
}
