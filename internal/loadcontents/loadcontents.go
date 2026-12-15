// Package loadcontents provides CWL loadContents functionality with 64KB limit.
// Per CWL v1.2 spec, loadContents MUST fail if the file exceeds 64KB.
//
// Which local files may be read is a serverfs.Policy: tool execution and
// the standalone cwl-runner read any file (Process); the server's scheduler
// passes the policy of the submission (ProcessWith).
package loadcontents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/serverfs"
)

// MaxSize is the maximum file size for loadContents (64KB per CWL spec).
const MaxSize = 64 * 1024

// ErrTooLarge is wrapped by the error for a file over MaxSize.
var ErrTooLarge = errors.New("exceeds 64KB limit")

// Read returns the first MaxSize+1 bytes of the file at path as files
// allows, so a caller can tell a file over the limit without trusting its
// reported size.
func Read(files *serverfs.Policy, path string) ([]byte, error) {
	return files.ReadLimited(path, MaxSize+1)
}

// Process loads file contents into File objects with 64KB limit enforcement,
// reading any local file. Returns an error if any file exceeds the 64KB limit.
func Process(val any, cwlDir string) (any, error) {
	return ProcessWith(serverfs.Unrestricted(), val, cwlDir)
}

// ProcessWith loads file contents into File objects with 64KB limit
// enforcement, reading only the files files allows. Returns an error if any
// file exceeds the 64KB limit or cannot be read; a file files does not allow
// is serverfs.ErrNotPermitted.
func ProcessWith(files *serverfs.Policy, val any, cwlDir string) (any, error) {
	switch v := val.(type) {
	case map[string]any:
		if class, ok := v["class"].(string); ok && class == "File" {
			return processFile(files, v, cwlDir)
		}
		return val, nil

	case []any:
		// Process array of Files.
		result := make([]any, len(v))
		for i, item := range v {
			processed, err := ProcessWith(files, item, cwlDir)
			if err != nil {
				return nil, err
			}
			result[i] = processed
		}
		return result, nil

	default:
		return val, nil
	}
}

// processFile loads contents of a single File object.
func processFile(files *serverfs.Policy, fileObj map[string]any, cwlDir string) (map[string]any, error) {
	// Get the file path.
	path := ""
	if s, ok := fileObj["path"].(string); ok {
		path = s
	} else if loc, ok := fileObj["location"].(string); ok {
		path = strings.TrimPrefix(loc, "file://")
	}
	if path == "" {
		return nil, fmt.Errorf("File object has no path or location")
	}
	if strings.Contains(path, "://") {
		return nil, fmt.Errorf("%w: %s", serverfs.ErrNotLocal, path)
	}

	// Resolve relative paths.
	if !filepath.IsAbs(path) && cwlDir != "" {
		path = filepath.Join(cwlDir, path)
	}

	// Check file size - MUST fail if > 64KB per CWL spec. The reported size
	// is checked first for a clear message; the read limit below also
	// catches files whose reported size is wrong (e.g. 0 for special files).
	if files.IsUnrestricted() {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat file: %w", err)
		}
		if info.Size() > MaxSize {
			return nil, fmt.Errorf("loadContents: file %q is %d bytes, %w", path, info.Size(), ErrTooLarge)
		}
	}

	content, err := Read(files, path)
	if err != nil {
		return nil, err
	}
	if len(content) > MaxSize {
		return nil, fmt.Errorf("loadContents: file %q %w", path, ErrTooLarge)
	}

	// Create a copy of the map with contents added.
	result := make(map[string]any)
	for k, val := range fileObj {
		if k != UnavailableKey {
			result[k] = val
		}
	}
	result["contents"] = string(content)
	return result, nil
}

// HasContents reports whether v (a File object) already carries a contents
// string, so no read is needed to provide it.
func HasContents(v map[string]any) bool {
	_, ok := v["contents"].(string)
	return ok
}

// UnavailableKey marks a File object whose loadContents the server did not
// apply (ApplyOrMark): the file is not one it may read, or not a local file.
// Expressions the server evaluates fail when they read such a File's
// contents (cwlexpr); a worker task lists the inputs holding one in
// RuntimeHints.LoadContentsInputs and loads them after stage-in.
const UnavailableKey = "gowe:contents_unavailable"

// IsUnavailable reports whether m is a File object marked UnavailableKey.
func IsUnavailable(m map[string]any) bool {
	b, _ := m[UnavailableKey].(bool)
	return b
}

// ApplyOrMark applies loadContents to every File in val (a File or an
// array of Files) as files allows. A File that already has contents is
// kept; a File already marked is judged again (a mark is never trusted, the
// file may be one files allows). A File the server cannot load for any reason
// but not existing or being over the limit (both errors, as in
// ProcessWith) is returned marked UnavailableKey, without contents.
func ApplyOrMark(files *serverfs.Policy, val any, cwlDir string) (any, error) {
	switch v := val.(type) {
	case map[string]any:
		if class, _ := v["class"].(string); class != "File" || HasContents(v) {
			return val, nil
		}
		loaded, err := processFile(files, v, cwlDir)
		if err == nil {
			return loaded, nil
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		if IsUnavailable(v) {
			return val, nil
		}
		marked := make(map[string]any, len(v)+1)
		for k, x := range v {
			marked[k] = x
		}
		marked[UnavailableKey] = true
		return marked, nil
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			processed, err := ApplyOrMark(files, item, cwlDir)
			if err != nil {
				return nil, err
			}
			result[i] = processed
		}
		return result, nil
	default:
		return val, nil
	}
}

// HasUnavailable reports whether v holds a File marked UnavailableKey,
// at any depth.
func HasUnavailable(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if IsUnavailable(x) {
			return true
		}
		for _, item := range x {
			if HasUnavailable(item) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if HasUnavailable(item) {
				return true
			}
		}
	}
	return false
}

// StripUnavailable returns v without UnavailableKey marks, copying only
// what changes (one pass).
func StripUnavailable(v any) any {
	out, _ := strip(v)
	return out
}

// StripUnavailableChanged is StripUnavailable that also reports whether a
// mark was removed.
func StripUnavailableChanged(v any) (any, bool) {
	return strip(v)
}

// StripUnavailableMap is StripUnavailable for a map (nil stays nil).
func StripUnavailableMap(m map[string]any) map[string]any {
	out, _ := strip(m)
	if r, ok := out.(map[string]any); ok {
		return r
	}
	return m
}

// strip returns v without marks and whether anything was removed; v itself
// is never changed.
func strip(v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		var out map[string]any
		for k, item := range x {
			s, changed := strip(item)
			if !changed && k != UnavailableKey {
				continue
			}
			if out == nil {
				out = make(map[string]any, len(x))
				for k2, item2 := range x {
					out[k2] = item2
				}
			}
			if k == UnavailableKey {
				delete(out, k)
			} else {
				out[k] = s
			}
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, item := range x {
			s, changed := strip(item)
			if !changed {
				continue
			}
			if out == nil {
				out = make([]any, len(x))
				copy(out, x)
			}
			out[i] = s
		}
		if out == nil {
			return v, false
		}
		return out, true
	}
	return v, false
}
