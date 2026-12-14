// Package loadcontents provides CWL loadContents functionality with 64KB limit.
// Per CWL v1.2 spec, loadContents MUST fail if the file exceeds 64KB.
//
// Which local files may be read is a serverfs.Policy: tool execution and
// the standalone cwl-runner read any file (Process); the server's scheduler
// passes the policy of the submission (ProcessWith).
package loadcontents

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/serverfs"
)

// MaxSize is the maximum file size for loadContents (64KB per CWL spec).
const MaxSize = 64 * 1024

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
			return nil, fmt.Errorf("loadContents: file %q is %d bytes, exceeds 64KB limit", path, info.Size())
		}
	}

	content, err := Read(files, path)
	if err != nil {
		return nil, err
	}
	if len(content) > MaxSize {
		return nil, fmt.Errorf("loadContents: file %q exceeds 64KB limit", path)
	}

	// Create a copy of the map with contents added.
	result := make(map[string]any)
	for k, val := range fileObj {
		result[k] = val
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
