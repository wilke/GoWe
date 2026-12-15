// Package fileliteral provides shared file literal handling for CWL.
// CWL file literals are File objects with "contents" field but no path/location.
// These must be materialized as actual files before execution.
package fileliteral

import (
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/staging"
)

// Materialize creates a temp file from file literal contents.
// Per CWL spec, file literals with "contents" field are written to a temp file.
// Returns the absolute path to the materialized file.
func Materialize(contents string, basename string) (string, error) {
	// Use provided basename or default.
	if basename == "" {
		basename = "cwl_literal"
	}
	if err := staging.CheckPlainFileName(basename); err != nil {
		return "", err
	}

	// Create temp directory for file literals.
	// Resolve symlinks (e.g., /var -> /private/var on macOS) for Docker compatibility.
	tempDir := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tempDir); err == nil {
		tempDir = resolved
	}
	tempDir = filepath.Join(tempDir, "cwl-literals")
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return "", err
	}

	// Create the temp file.
	tempPath := filepath.Join(tempDir, basename)
	if err := os.WriteFile(tempPath, []byte(contents), 0644); err != nil {
		return "", err
	}

	return tempPath, nil
}

// MaterializeInDir creates a file from contents in the specified directory.
// Unlike Materialize, this uses a custom base directory instead of the system temp dir.
func MaterializeInDir(contents string, basename string, baseDir string) (string, error) {
	if basename == "" {
		basename = "cwl_literal"
	}
	if err := staging.CheckPlainFileName(basename); err != nil {
		return "", err
	}

	litDir := filepath.Join(baseDir, "cwl-literals")
	if err := os.MkdirAll(litDir, 0755); err != nil {
		return "", err
	}

	filePath := filepath.Join(litDir, basename)
	if err := os.WriteFile(filePath, []byte(contents), 0644); err != nil {
		return "", err
	}

	return filePath, nil
}

// MaterializeFileObject materializes a file literal if the File object has
// "contents" but no "path" or "location". Returns true if the object was
// modified (file literal was materialized).
func MaterializeFileObject(obj map[string]any) (bool, error) {
	return MaterializeFileObjectIn(obj, "")
}

// MaterializeFileObjectIn is MaterializeFileObject writing the file under
// baseDir/cwl-literals instead of the shared $TMPDIR/cwl-literals. Callers that
// run several jobs at once (the worker) pass a job-private baseDir so two
// literals with the same basename and different contents cannot overwrite each
// other. An empty baseDir is MaterializeFileObject.
func MaterializeFileObjectIn(obj map[string]any, baseDir string) (bool, error) {
	contents, hasContents := obj["contents"].(string)
	if !hasContents {
		return false, nil
	}

	_, hasPath := obj["path"]
	_, hasLocation := obj["location"]
	if hasPath || hasLocation {
		return false, nil
	}

	// File literal - materialize to temp file.
	basename := ""
	if b, ok := obj["basename"].(string); ok {
		basename = b
	}

	var tempFile string
	var err error
	if baseDir != "" {
		tempFile, err = MaterializeInDir(contents, basename, baseDir)
	} else {
		tempFile, err = Materialize(contents, basename)
	}
	if err != nil {
		return false, err
	}

	obj["path"] = tempFile
	obj["location"] = "file://" + tempFile
	return true, nil
}

// RematerializeFileObject re-materializes a file from its "contents" field
// if the file has "contents" but the "path" doesn't exist on the local filesystem.
// This is needed for distributed execution where files are materialized on one
// machine but need to be re-created on another.
func RematerializeFileObject(obj map[string]any, baseDir string) (bool, error) {
	contents, hasContents := obj["contents"].(string)
	if !hasContents {
		return false, nil
	}

	// Check if path exists.
	if path, ok := obj["path"].(string); ok && path != "" {
		if _, err := os.Stat(path); err == nil {
			return false, nil // Path exists, no need to rematerialize
		}
	}

	// Path doesn't exist or not set - rematerialize from contents.
	basename := ""
	if b, ok := obj["basename"].(string); ok {
		basename = b
	}

	var newPath string
	var err error
	if baseDir != "" {
		newPath, err = MaterializeInDir(contents, basename, baseDir)
	} else {
		newPath, err = Materialize(contents, basename)
	}
	if err != nil {
		return false, err
	}

	obj["path"] = newPath
	obj["location"] = "file://" + newPath
	return true, nil
}

// RematerializeRecursive re-materializes file literals in job inputs if their
// paths don't exist locally. This handles distributed execution where file
// literals were materialized on the server but need to be re-created on the worker.
func RematerializeRecursive(value any, baseDir string) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		class, _ := v["class"].(string)

		// Handle File objects.
		if class == "File" {
			if _, err := RematerializeFileObject(v, baseDir); err != nil {
				return nil, err
			}
		}

		// Handle Directory listings.
		if listing, ok := v["listing"].([]any); ok {
			for i, item := range listing {
				resolved, err := RematerializeRecursive(item, baseDir)
				if err != nil {
					return nil, err
				}
				listing[i] = resolved
			}
		}

		// Handle secondaryFiles.
		if secFiles, ok := v["secondaryFiles"].([]any); ok {
			for i, item := range secFiles {
				resolved, err := RematerializeRecursive(item, baseDir)
				if err != nil {
					return nil, err
				}
				secFiles[i] = resolved
			}
		}

		return v, nil

	case []any:
		for i, item := range v {
			resolved, err := RematerializeRecursive(item, baseDir)
			if err != nil {
				return nil, err
			}
			v[i] = resolved
		}
		return v, nil

	default:
		return value, nil
	}
}

// MaterializeRecursive materializes file literals in a value, handling
// nested structures like Directory listings and arrays.
func MaterializeRecursive(value any) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		class, _ := v["class"].(string)

		// Handle File objects.
		if class == "File" {
			if _, err := MaterializeFileObject(v); err != nil {
				return nil, err
			}
		}

		// Handle Directory listings.
		if listing, ok := v["listing"].([]any); ok {
			for i, item := range listing {
				resolved, err := MaterializeRecursive(item)
				if err != nil {
					return nil, err
				}
				listing[i] = resolved
			}
		}

		// Handle secondaryFiles.
		if secFiles, ok := v["secondaryFiles"].([]any); ok {
			for i, item := range secFiles {
				resolved, err := MaterializeRecursive(item)
				if err != nil {
					return nil, err
				}
				secFiles[i] = resolved
			}
		}

		return v, nil

	case []any:
		for i, item := range v {
			resolved, err := MaterializeRecursive(item)
			if err != nil {
				return nil, err
			}
			v[i] = resolved
		}
		return v, nil

	default:
		return value, nil
	}
}

// MaterializeRecursiveIn is MaterializeRecursive writing each file literal
// into a fresh private subdirectory of baseDir (MaterializeFileObjectIn),
// instead of the shared $TMPDIR/cwl-literals, so literals of the same
// basename never meet and nothing else can have created the name.
func MaterializeRecursiveIn(value any, baseDir string) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		class, _ := v["class"].(string)
		if class == "File" {
			if err := materializeFileObjectFresh(v, baseDir); err != nil {
				return nil, err
			}
		}
		for _, key := range []string{"listing", "secondaryFiles"} {
			if items, ok := v[key].([]any); ok {
				for i, item := range items {
					resolved, err := MaterializeRecursiveIn(item, baseDir)
					if err != nil {
						return nil, err
					}
					items[i] = resolved
				}
			}
		}
		return v, nil
	case []any:
		for i, item := range v {
			resolved, err := MaterializeRecursiveIn(item, baseDir)
			if err != nil {
				return nil, err
			}
			v[i] = resolved
		}
		return v, nil
	default:
		return value, nil
	}
}

// materializeFileObjectFresh materializes obj, when it is a file literal,
// below a new private subdirectory of baseDir.
func materializeFileObjectFresh(obj map[string]any, baseDir string) error {
	_, hasContents := obj["contents"].(string)
	_, hasPath := obj["path"]
	_, hasLocation := obj["location"]
	if !hasContents || hasPath || hasLocation {
		return nil
	}
	dir, err := os.MkdirTemp(baseDir, "lit-")
	if err != nil {
		return err
	}
	_, err = MaterializeFileObjectIn(obj, dir)
	return err
}

// MaterializeOutputs processes ExpressionTool outputs to materialize file/directory
// literals and add required metadata (checksum, size, location).
// outDir is where materialized files should be written: every File or
// Directory written at the top level of an output gets its own fresh
// subdirectory of outDir, so outputs with the same basename never meet.
// Nothing is written outside outDir: names must be plain file names and no
// entry is written over or through an existing one. Metadata of an existing
// file is computed only for a regular file files allows; other File outputs
// pass through without checksum or size (the standalone runner passes
// serverfs.Unrestricted, the server the submission's policy).
func MaterializeOutputs(outputs map[string]any, outDir string, files *serverfs.Policy) (map[string]any, error) {
	return MaterializeOutputsLimited(outputs, outDir, files, MetadataLimits{})
}

// MetadataLimits bounds the checksums MaterializeOutputsLimited computes
// for existing files (the server's, per expression result); the zero value
// sets no bound. A file over a bound keeps its size but gets no checksum.
type MetadataLimits struct {
	// NoHashDirs are real directory paths whose files are never hashed
	// (reference data).
	NoHashDirs []string
	// MaxFileBytes is the largest file hashed.
	MaxFileBytes int64
	// MaxFiles is the number of distinct files hashed per call.
	MaxFiles int
	// MaxTotalBytes is the number of bytes hashed per call.
	MaxTotalBytes int64
	// MaxEntries is the number of File entries per call that get any
	// metadata (opened at all); later ones get none.
	MaxEntries int
	// NoCopy refuses to copy a listed file into a Directory output when it
	// cannot be linked there (the entry fails instead).
	NoCopy bool
	// MaxCreated is the number of entries (directories, links, file
	// literals) written per call; more fail the call.
	MaxCreated int
	// MaxLiteralBytes is the number of file literal bytes written per call;
	// more fail the call.
	MaxLiteralBytes int64
}

// Server limits for MaterializeOutputsLimited.
const (
	ServerMaxHashFileBytes  = 64 << 20
	ServerMaxHashFiles      = 10000
	ServerMaxHashTotalBytes = 1 << 30
	ServerMaxEntries        = 100000
	ServerMaxLiteralBytes   = 64 << 20
)

// ServerLimits returns the server's limits, with reference directories
// noHash.
func ServerLimits(noHash []string) MetadataLimits {
	return MetadataLimits{
		NoHashDirs:      noHash,
		MaxFileBytes:    ServerMaxHashFileBytes,
		MaxFiles:        ServerMaxHashFiles,
		MaxTotalBytes:   ServerMaxHashTotalBytes,
		MaxEntries:      ServerMaxEntries,
		NoCopy:          true,
		MaxCreated:      ServerMaxEntries,
		MaxLiteralBytes: ServerMaxLiteralBytes,
	}
}

// create counts one entry written, failing past MaxCreated.
func (m *metaState) create() error {
	m.created++
	if m.limits.MaxCreated > 0 && m.created > m.limits.MaxCreated {
		return fmt.Errorf("more than %d entries to write (the server's limit per expression result)", m.limits.MaxCreated)
	}
	return nil
}

// literal counts n file literal bytes written, failing past
// MaxLiteralBytes.
func (m *metaState) literal(n int) error {
	m.literalBytes += int64(n)
	if m.limits.MaxLiteralBytes > 0 && m.literalBytes > m.limits.MaxLiteralBytes {
		return fmt.Errorf("file literals over %d bytes to write (the server's limit per expression result)", m.limits.MaxLiteralBytes)
	}
	return nil
}

// symlink creates the links of a materialized Directory listing
// (replaceable in tests).
var symlink = os.Symlink

// metaState is the metadata work of one MaterializeOutputsLimited call:
// a real path is hashed at most once.
type metaState struct {
	limits  MetadataLimits
	sums    map[string]string // real path -> checksum
	files   int
	bytes   int64
	visited int
	skipped int
	// entries and literal bytes written
	created      int
	literalBytes int64
}

// MaterializeOutputsLimited is MaterializeOutputs with checksums bounded
// by limits. Refused lookups and entries over MaxEntries are logged once
// per call, with their count.
func MaterializeOutputsLimited(outputs map[string]any, outDir string, files *serverfs.Policy, limits MetadataLimits) (map[string]any, error) {
	m := &metaState{limits: limits, sums: make(map[string]string)}
	files, refused := files.Counting()
	defer func() {
		if n := refused(); n > 0 {
			slog.Default().Warn("server file access refused", "files", n, "context", "expression tool output metadata")
		}
		if m.skipped > 0 {
			slog.Default().Warn("expression tool output: entries over the server's limit got no size or checksum",
				"limit", limits.MaxEntries, "entries", m.skipped)
		}
	}()
	result := make(map[string]any)
	for k, v := range outputs {
		materialized, err := materializeOutputValue(v, outDir, files, m)
		if err != nil {
			return nil, fmt.Errorf("output %s: %w", k, err)
		}
		result[k] = materialized
	}
	return result, nil
}

// materializeOutputValue recursively materializes output values.
func materializeOutputValue(value any, outDir string, files *serverfs.Policy, m *metaState) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		class, _ := v["class"].(string)

		if class == "File" || class == "Directory" {
			if err := checkOutputName(v); err != nil {
				return nil, err
			}
			dir := outDir
			if writesEntry(v) {
				if err := m.create(); err != nil {
					return nil, err
				}
				fresh, err := os.MkdirTemp(outDir, "out-")
				if err != nil {
					return nil, entryError(class, "create output directory", err)
				}
				dir = fresh
			}
			if class == "File" {
				return materializeFileOutput(v, dir, files, m)
			}
			return materializeDirOutput(v, dir, files, m)
		}

		// Recursively process other map values.
		result := make(map[string]any)
		for key, val := range v {
			processed, err := materializeOutputValue(val, outDir, files, m)
			if err != nil {
				return nil, err
			}
			result[key] = processed
		}
		return result, nil

	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			processed, err := materializeOutputValue(item, outDir, files, m)
			if err != nil {
				return nil, err
			}
			result[i] = processed
		}
		return result, nil

	default:
		return value, nil
	}
}

// writesEntry reports whether materializing the File or Directory object
// creates an entry on disk (a file literal, or a Directory with a listing).
func writesEntry(obj map[string]any) bool {
	_, hasPath := obj["path"].(string)
	_, hasLocation := obj["location"].(string)
	if hasPath || hasLocation {
		return false
	}
	if obj["class"] == "File" {
		_, hasContents := obj["contents"].(string)
		return hasContents
	}
	_, hasListing := obj["listing"].([]any)
	return hasListing
}

// checkOutputName refuses a basename that is not a plain file name.
func checkOutputName(obj map[string]any) error {
	b, ok := obj["basename"].(string)
	if !ok {
		return nil
	}
	return staging.CheckPlainFileName(b)
}

// entryError reports a failure by the entry's name, without the host path
// the os error carries.
func entryError(name, what string, err error) error {
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("entry %q: already exists", name)
	}
	var pe *fs.PathError
	var le *os.LinkError
	if errors.As(err, &pe) {
		err = pe.Err
	} else if errors.As(err, &le) {
		err = le.Err
	}
	return fmt.Errorf("entry %q: %s: %v", name, what, err)
}

// createNewFile writes data to a new file at path; an existing entry (file,
// directory or link) is never written over or through.
func createNewFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// materializeFileOutput materializes a File output.
func materializeFileOutput(obj map[string]any, outDir string, files *serverfs.Policy, m *metaState) (map[string]any, error) {
	if err := checkOutputName(obj); err != nil {
		return nil, err
	}
	result := make(map[string]any)
	for k, v := range obj {
		result[k] = v
	}
	result["class"] = "File"

	// If file has contents but no path, write it to disk.
	contents, hasContents := result["contents"].(string)
	_, hasPath := result["path"].(string)
	_, hasLocation := result["location"].(string)

	if hasContents && !hasPath && !hasLocation {
		basename := "cwl_file"
		if b, ok := result["basename"].(string); ok {
			basename = b
		}

		if err := m.create(); err != nil {
			return nil, err
		}
		if err := m.literal(len(contents)); err != nil {
			return nil, err
		}
		filePath := filepath.Join(outDir, basename)
		if err := createNewFile(filePath, []byte(contents)); err != nil {
			return nil, entryError(basename, "write file literal", err)
		}

		result["path"] = filePath
		result["location"] = "file://" + filePath
		result["size"] = int64(len(contents))
		result["checksum"] = computeSHA1String(contents)

		// Keep contents in output so downstream (CLI) can reconstruct
		// the file without needing access to the server's temp directory.
	} else if hasPath {
		// File exists on disk - add metadata if missing.
		path := result["path"].(string)
		if _, err := addFileMetadata(result, path, files, m, false); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// materializeDirOutput materializes a Directory output.
func materializeDirOutput(obj map[string]any, outDir string, files *serverfs.Policy, m *metaState) (map[string]any, error) {
	if err := checkOutputName(obj); err != nil {
		return nil, err
	}
	result := make(map[string]any)
	for k, v := range obj {
		result[k] = v
	}
	result["class"] = "Directory"

	// Get directory name.
	basename := "cwl_dir"
	if b, ok := result["basename"].(string); ok {
		basename = b
	}

	_, hasPath := result["path"].(string)
	_, hasLocation := result["location"].(string)

	// If directory has no path but has listing, create it.
	listing, hasListing := result["listing"].([]any)
	if !hasPath && !hasLocation && hasListing {
		if err := m.create(); err != nil {
			return nil, err
		}
		dirPath := filepath.Join(outDir, basename)
		if err := os.Mkdir(dirPath, 0755); err != nil {
			return nil, entryError(basename, "create directory", err)
		}

		// Process listing items and symlink them into the directory. A name
		// is used once per listing, so no item reaches an entry (or link)
		// an earlier one created.
		seen := make(map[string]bool)
		newListing := make([]any, 0, len(listing))
		for _, item := range listing {
			fileObj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := fileObj["basename"].(string); ok {
				if err := staging.CheckPlainFileName(name); err != nil {
					return nil, err
				}
				if seen[name] {
					return nil, fmt.Errorf("entry %q: duplicate name in listing", name)
				}
				seen[name] = true
			}

			// Materialize each item directly inside dirPath. A File with a
			// path is only linked (below): its metadata is read there, from
			// the file the link names.
			var processed any
			var err error
			_, hasSrc := fileObj["path"].(string)
			switch {
			case fileObj["class"] == "File" && hasSrc:
				cp := make(map[string]any, len(fileObj))
				for k, v := range fileObj {
					cp[k] = v
				}
				processed = cp
			case fileObj["class"] == "File":
				processed, err = materializeFileOutput(fileObj, dirPath, files, m)
			case fileObj["class"] == "Directory":
				processed, err = materializeDirOutput(fileObj, dirPath, files, m)
			default:
				processed, err = materializeOutputValue(item, dirPath, files, m)
			}
			if err != nil {
				return nil, err
			}
			processedObj, ok := processed.(map[string]any)
			if !ok {
				continue
			}

			class, _ := processedObj["class"].(string)
			if class == "File" {
				// If file has a source path, symlink it into directory.
				srcPath := ""
				if p, ok := fileObj["path"].(string); ok {
					srcPath = p
				}

				itemBasename := "file"
				if b, ok := processedObj["basename"].(string); ok {
					itemBasename = b
				}

				if srcPath != "" {
					// Create symlink; the name must not exist yet.
					linkPath := filepath.Join(dirPath, itemBasename)
					if _, err := os.Lstat(linkPath); err == nil {
						return nil, fmt.Errorf("entry %q: already exists", itemBasename)
					}
					if err := m.create(); err != nil {
						return nil, err
					}
					// One lookup: the metadata and the link are of the same
					// real path (or, unopened, the cleaned one), never the
					// path as written.
					real, err := addFileMetadata(processedObj, srcPath, files, m, true)
					if err != nil {
						return nil, err
					}
					target := real
					if target == "" {
						target = filepath.Clean(strings.TrimPrefix(srcPath, "file://"))
					}
					if err := symlink(target, linkPath); err != nil {
						if errors.Is(err, fs.ErrExist) || m.limits.NoCopy {
							return nil, entryError(itemBasename, "link", err)
						}
						// Fallback to copy, of a file files allows only.
						if err := copyAllowed(srcPath, linkPath, itemBasename, files); err != nil {
							return nil, err
						}
					}

					// Keep original location for download (e.g., file:///workdir/uploads/...)
					// but fall back to basename if no original location exists.
					if _, hasLoc := processedObj["location"].(string); !hasLoc {
						processedObj["location"] = itemBasename
					}
				}
			}

			newListing = append(newListing, processedObj)
		}

		result["listing"] = newListing
		result["path"] = dirPath
		result["location"] = basename
	}

	return result, nil
}

// addFileMetadata adds checksum and size to a file object if missing, for a
// regular file files allows; any other file is left without them. It
// returns the real path of the file it opened ("" when it opened none);
// needReal opens it also when no metadata is missing. Past the call's
// MaxEntries no file is opened.
func addFileMetadata(obj map[string]any, path string, files *serverfs.Policy, m *metaState, needReal bool) (string, error) {
	_, hasSize := obj["size"]
	_, hasChecksum := obj["checksum"]
	if hasSize && hasChecksum && !needReal {
		return "", nil
	}
	if m.limits.MaxEntries > 0 && m.visited >= m.limits.MaxEntries {
		m.skipped++
		return "", nil
	}
	m.visited++
	f, real, err := files.OpenReal(path)
	if err != nil {
		return "", nil // Missing or not allowed: skip metadata.
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil
	}

	if !hasSize {
		obj["size"] = info.Size()
	}

	if !hasChecksum {
		if sum, ok := m.checksum(f, real, info.Size()); ok {
			obj["checksum"] = sum
		}
	}

	return real, nil
}

// checksum returns the SHA-1 checksum of the open file f (real path real,
// size), or false when limits leave it without one: below a NoHashDirs
// directory, larger than MaxFileBytes, or past the call's MaxFiles /
// MaxTotalBytes. A real path already hashed in this call is not read
// again.
func (m *metaState) checksum(f *os.File, real string, size int64) (string, bool) {
	if sum, ok := m.sums[real]; ok {
		return sum, true
	}
	l := m.limits
	for _, d := range l.NoHashDirs {
		if rel, err := filepath.Rel(d, real); err == nil && rel != ".." && filepath.IsLocal(rel) {
			return "", false
		}
	}
	if (l.MaxFileBytes > 0 && size > l.MaxFileBytes) ||
		(l.MaxFiles > 0 && m.files >= l.MaxFiles) ||
		(l.MaxTotalBytes > 0 && m.bytes+size > l.MaxTotalBytes) {
		slog.Debug("output file not hashed: over the server's checksum limits", "size", size)
		return "", false
	}
	h := sha1.New()
	var r io.Reader = f
	if l.MaxFileBytes > 0 {
		// The file may have grown since its size was read.
		r = io.LimitReader(f, l.MaxFileBytes+1)
	}
	n, err := io.Copy(h, r)
	m.files++
	m.bytes += n
	if err != nil || (l.MaxFileBytes > 0 && n > l.MaxFileBytes) {
		return "", false
	}
	sum := fmt.Sprintf("sha1$%x", h.Sum(nil))
	m.sums[real] = sum
	return sum, true
}

// copyAllowed copies the regular file src, as files allows, to a new file
// dst (named name in errors); an existing entry is never written over or
// through.
func copyAllowed(src, dst, name string, files *serverfs.Policy) error {
	in, err := files.Open(src)
	if err != nil {
		return entryError(name, "read source file", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0644)
	if err != nil {
		return entryError(name, "copy file", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return entryError(name, "copy file", err)
	}
	return out.Close()
}

// computeSHA1String computes SHA1 checksum of a string.
func computeSHA1String(s string) string {
	h := sha1.New()
	h.Write([]byte(s))
	return fmt.Sprintf("sha1$%x", h.Sum(nil))
}
