package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/internal/fileliteral"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/staging"
)

// stageRemoteInputs downloads remote files (shock://, s3://, http://) below
// the task's staging dir (the "<workDir>_staging" sibling) and updates paths
// in inputs. Local files pass through unchanged.
func stageRemoteInputs(ctx context.Context, stager execution.Stager, inputs map[string]any, workDir string, logger *slog.Logger) error {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return fmt.Errorf("create workdir: %w", err)
	}

	// Use a staging directory OUTSIDE the workDir for top-level directory reconstruction.
	// This prevents staging artifacts (like _inputs/) from polluting the tool's
	// working directory and appearing in `find .` or `ls` output.
	stagingDir := taskStagingDir(workDir)

	// File literals are written below the task's own staging dir, never the
	// shared $TMPDIR/cwl-literals: with --concurrency two tasks may carry
	// literals with the same basename and different contents.
	for inputID, v := range inputs {
		if err := materializeLiterals(inputID, v, stagingDir); err != nil {
			return fmt.Errorf("input %s: %w", inputID, err)
		}
	}

	for inputID, v := range inputs {
		if err := stageInputValue(ctx, stager, inputID, v, stagingDir, logger); err != nil {
			return fmt.Errorf("input %s: %w", inputID, err)
		}
	}
	return nil
}

// checkPlainFileName checks a basename used to build a local path: a plain
// file name (not empty, not "." or "..", no path separator, no NUL byte).
func checkPlainFileName(name string) error {
	return staging.CheckPlainFileName(name)
}

// checkJobBasenames checks every File and Directory in v (records, arrays,
// listings, secondaryFiles, at any depth): a non-empty basename must be a
// plain file name (checkPlainFileName).
func checkJobBasenames(inputID string, v any) error {
	switch val := v.(type) {
	case map[string]any:
		if class, _ := val["class"].(string); class == "File" || class == "Directory" {
			if b, ok := val["basename"].(string); ok && b != "" {
				if err := checkPlainFileName(b); err != nil {
					return fmt.Errorf("input %s: %w", inputID, err)
				}
			}
		}
		for k, nested := range val {
			if err := checkJobBasenames(inputID+"."+k, nested); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkJobBasenames(fmt.Sprintf("%s[%d]", inputID, i), item); err != nil {
				return err
			}
		}
	}
	return nil
}

// taskStagingDir is the absolute "<taskDir>_staging" sibling of a task dir:
// task-private, outside the tool's working directory, removed by
// cleanupTaskDir.
func taskStagingDir(taskDir string) string {
	if abs, err := filepath.Abs(taskDir); err == nil {
		taskDir = abs
	}
	return taskDir + "_staging"
}

// materializeLiterals writes every file literal (a File with "contents" but no
// path or location) in v to baseDir/cwl-literals, walking the same values
// stageInputValue does (records, arrays, Directory listings, secondaryFiles).
func materializeLiterals(inputID string, v any, baseDir string) error {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class != "File" && class != "Directory" {
			for k, nested := range val {
				if err := materializeLiterals(inputID+"."+k, nested, baseDir); err != nil {
					return err
				}
			}
			return nil
		}
		if class == "File" {
			if _, err := fileliteral.MaterializeFileObjectIn(val, baseDir); err != nil {
				return fmt.Errorf("materialize file literal for %s: %w", inputID, err)
			}
		}
		for _, key := range []string{"listing", "secondaryFiles"} {
			items, _ := val[key].([]any)
			for i, item := range items {
				if err := materializeLiterals(fmt.Sprintf("%s.%s[%d]", inputID, key, i), item, baseDir); err != nil {
					return err
				}
			}
		}
	case []any:
		for i, item := range val {
			if err := materializeLiterals(fmt.Sprintf("%s[%d]", inputID, i), item, baseDir); err != nil {
				return err
			}
		}
	}
	return nil
}

// stageInputValue recursively stages a single input value.
// taskStaging is the task's staging dir (remote Files and rebuilt
// Directories go below it).
func stageInputValue(ctx context.Context, stager execution.Stager, inputID string, v any, taskStaging string, logger *slog.Logger) error {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class == "File" || class == "Directory" {
			return stageFileOrDirectory(ctx, stager, inputID, val, taskStaging, "", logger)
		}
		for k, nested := range val {
			if err := stageInputValue(ctx, stager, inputID+"."+k, nested, taskStaging, logger); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := stageInputValue(ctx, stager, fmt.Sprintf("%s[%d]", inputID, i), item, taskStaging, logger); err != nil {
				return err
			}
		}
	}
	return nil
}

// stageFileOrDirectory stages a File or Directory object.
// taskStaging is the task's staging dir, set at every level: a remote File,
// and a Directory rebuilt from its listing, goes into a fresh directory below
// it (outside the tool's working directory). ownDir, when non-empty, is the fresh directory this stage-in made
// for a remote primary File: a secondaryFile of it goes there instead (beside
// the primary), see stageInPath. Nothing is ever staged into a directory
// named by a submitted path.
func stageFileOrDirectory(ctx context.Context, stager execution.Stager, inputID string, obj map[string]any, taskStaging, ownDir string, logger *slog.Logger) error {
	// File literals were materialized by stageRemoteInputs (materializeLiterals).
	location := ""
	if loc, ok := obj["location"].(string); ok {
		location = loc
	} else if path, ok := obj["path"].(string); ok {
		location = path
	}

	class, _ := obj["class"].(string)

	// For Directories with a listing but no accessible location,
	// reconstruct the directory from listing entries.
	// reconstructDirectoryFromListing handles everything (file literals, remote staging,
	// local file copying), so we skip individual listing entry processing.
	// A Directory with an empty listing and no location (an empty directory
	// uploaded to Shock) becomes an empty local directory.
	if class == "Directory" {
		if listing, ok := obj["listing"].([]any); ok && (len(listing) > 0 || location == "") {
			basename, _ := obj["basename"].(string)
			if basename == "" {
				basename = inputID
			}

			// Check if the location is missing or inaccessible.
			needsReconstruct := location == ""
			if !needsReconstruct {
				_, localPath := cwl.ParseLocationScheme(location)
				if _, err := os.Stat(localPath); err != nil {
					needsReconstruct = true
				}
			}

			if needsReconstruct {
				if err := checkPlainFileName(basename); err != nil {
					return fmt.Errorf("directory %s: %w", inputID, err)
				}
				// Rebuild in a fresh directory below the task's staging dir
				// (outside the tool's working directory, never shared with
				// another rebuild), beside a remote primary staged in
				// ownDir; colocateSecondaryFiles puts a secondary beside a
				// local primary.
				dirPath, err := stageInPath(basename, taskStaging, ownDir)
				if err != nil {
					return fmt.Errorf("directory %s: %w", inputID, err)
				}
				if err := reconstructDirectoryFromListing(ctx, stager, inputID, obj, dirPath, taskStaging, logger); err != nil {
					return err
				}
				return nil
			}
		}
	}

	// For accessible directories, process listing entries for nested file literals
	// and secondaryFiles. Skip this for directories being reconstructed (handled above).
	if listing, ok := obj["listing"].([]any); ok {
		for i, item := range listing {
			if itemMap, ok := item.(map[string]any); ok {
				if err := stageFileOrDirectory(ctx, stager, fmt.Sprintf("%s.listing[%d]", inputID, i), itemMap, taskStaging, "", logger); err != nil {
					return err
				}
			}
		}
	}

	if location == "" {
		return nil
	}

	scheme, path := cwl.ParseLocationScheme(location)

	// For local files with absolute paths, verify they exist but don't return
	// early — fall through to process secondaryFiles.
	localFileExists := false
	if (scheme == cwl.SchemeFile || scheme == "") && filepath.IsAbs(path) {
		if _, err := os.Stat(path); err == nil {
			localFileExists = true
			// Defensive: ensure obj["path"] is set to the resolved absolute path
			// so downstream code (stageFileOrDir, CollectInputMounts) doesn't
			// use the raw file:// URI as a filesystem path.
			// Note: the normal gowe run/submit pipeline sets path before the
			// worker sees it (via uploadInputFiles), but direct API submissions
			// with file:// locations may omit path.
			obj["path"] = path
		} else {
			logger.Warn("local file path not accessible",
				"input", inputID,
				"path", path,
				"hint", "consider using INPUT_PATH_MAP to translate host paths to container paths",
			)
		}
	}

	// A remote File goes to a fresh directory below the task's staging dir
	// (never the tool's working directory), a shock:// one under its CWL
	// basename (else its node id), any other under the last segment of its
	// location; a secondaryFile of a remote primary goes to the primary's
	// directory (ownDir).
	remoteStaged := false
	if !localFileExists && scheme != cwl.SchemeFile && scheme != "" {
		var destPath string
		var err error
		if staging.IsShockLocation(location) {
			destPath, err = shockStageInPath(obj, location, taskStaging, ownDir)
		} else {
			destPath, err = stageInPath(filepath.Base(path), taskStaging, ownDir)
		}
		if err != nil {
			return fmt.Errorf("stage-in %s: %w", inputID, err)
		}
		remoteStaged = true

		logger.Debug("staging remote file", "location", location, "dest", destPath)

		opts := staging.StageOptions{}
		if err := stager.StageIn(ctx, location, destPath, opts); err != nil {
			return fmt.Errorf("stage-in %s: %w", location, err)
		}

		obj["path"] = destPath
		obj["location"] = cwl.BuildLocation(cwl.SchemeFile, destPath)
	}

	// Stage secondary files. A remote primary sits alone in a fresh
	// directory: its remote secondaryFiles (and rebuilt secondary
	// Directories) go beside it (x.bam.bai next to x.bam). A local primary's
	// directory is never written to: its remote secondaries go below the
	// task's staging dir and colocateSecondaryFiles links them beside it
	// (required for $(inputs.file.dirname)/secondary_dir references).
	if secFiles, ok := obj["secondaryFiles"].([]any); ok {
		secOwnDir := ""
		if p, _ := obj["path"].(string); remoteStaged && p != "" {
			secOwnDir = filepath.Dir(p)
		}
		for i, sf := range secFiles {
			if sfMap, ok := sf.(map[string]any); ok {
				if err := stageFileOrDirectory(ctx, stager, fmt.Sprintf("%s.secondaryFiles[%d]", inputID, i), sfMap, taskStaging, secOwnDir, logger); err != nil {
					return err
				}
			}
		}
		if taskStaging != "" {
			if err := colocateSecondaryFiles(obj, secFiles, taskStaging); err != nil {
				return fmt.Errorf("%s: %w", inputID, err)
			}
		}
	}

	return nil
}

// shockStageInPath returns where a shock:// File is staged in (stageInPath):
// under its CWL basename when that is a plain file name, else its node id
// (the last segment of its location).
func shockStageInPath(obj map[string]any, location, taskStaging, ownDir string) (string, error) {
	name := shockLocationNodeID(location)
	if b, _ := obj["basename"].(string); checkPlainFileName(b) == nil {
		name = b
	}
	return stageInPath(name, taskStaging, ownDir)
}

// stageInPath returns where a remote File (or a Directory rebuilt below the
// top level) named name is staged in: a fresh directory below taskStaging
// (the task's staging dir, never the tool's working directory nor a
// directory named by submitted data). With ownDir (the fresh directory of a
// remote primary) it goes there instead, unless that name is already taken
// (the primary itself, a duplicate). name must be a plain file name.
func stageInPath(name, taskStaging, ownDir string) (string, error) {
	if err := checkPlainFileName(name); err != nil {
		return "", fmt.Errorf("no usable file name: %w", err)
	}
	if ownDir != "" {
		p := filepath.Join(ownDir, name)
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
	}
	if taskStaging == "" {
		return "", errors.New("no staging directory for a remote input")
	}
	if err := os.MkdirAll(taskStaging, 0o755); err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	dir, err := os.MkdirTemp(taskStaging, "in")
	if err != nil {
		return "", fmt.Errorf("create stage-in dir: %w", err)
	}
	return filepath.Join(dir, name), nil
}

// shockLocationNodeID returns the last path segment of a shock:// location
// (its node id), without a query or fragment. It is the same for any URI.
func shockLocationNodeID(location string) string {
	if i := strings.IndexAny(location, "?#"); i >= 0 {
		location = location[:i]
	}
	return location[strings.LastIndexByte(location, '/')+1:]
}

// colocateSecondaryFiles makes a File's secondaryFiles sit beside it, as CWL
// requires. Local inputs are used in place, so a primary and its secondaries
// uploaded separately live in different folders (e.g. ref.fasta and
// ref.fasta.fai in two upload folders). When any secondary is not in the
// primary's folder under its basename, link the primary and all secondaries
// into one fresh folder under stagingDir and point their paths there. Container
// runtimes bind-mount each link target read-only at the link path; host
// execution follows the links.
func colocateSecondaryFiles(obj map[string]any, secFiles []any, stagingDir string) error {
	primaryPath, _ := obj["path"].(string)
	if primaryPath == "" || !filepath.IsAbs(primaryPath) {
		return nil
	}
	primaryDir := filepath.Dir(primaryPath)

	type entry struct {
		obj  map[string]any
		path string
		name string
	}
	entries := []entry{{obj, primaryPath, cwlBasename(obj, primaryPath)}}
	needed := false
	for _, sf := range secFiles {
		sfMap, ok := sf.(map[string]any)
		if !ok {
			continue
		}
		p, _ := sfMap["path"].(string)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		name := cwlBasename(sfMap, p)
		if filepath.Join(primaryDir, name) != p {
			needed = true
		}
		entries = append(entries, entry{sfMap, p, name})
	}
	if !needed {
		return nil
	}

	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	dir, err := os.MkdirTemp(stagingDir, "stg")
	if err != nil {
		return fmt.Errorf("create co-location dir: %w", err)
	}
	linked := map[string]bool{}
	for _, e := range entries {
		// The same secondary often appears twice (listed in the job and
		// resolved from the tool's patterns, each uploaded separately): link
		// the first and point the duplicates at it.
		link := filepath.Join(dir, e.name)
		if !linked[e.name] {
			if err := os.Symlink(e.path, link); err != nil {
				return fmt.Errorf("link %s: %w", e.name, err)
			}
			linked[e.name] = true
		}
		e.obj["path"] = link
		e.obj["location"] = cwl.BuildLocation(cwl.SchemeFile, link)
		e.obj["dirname"] = dir
	}
	return nil
}

// cwlBasename is the File's CWL basename, falling back to its path's base.
func cwlBasename(obj map[string]any, path string) string {
	if b, _ := obj["basename"].(string); b != "" && b == filepath.Base(b) {
		return b
	}
	return filepath.Base(path)
}

// reconstructDirectoryFromListing creates a directory at dirPath (which must
// not exist yet; its parent must) and populates it from the listing entries.
// Nested subdirectories are staged directly under dirPath. Every entry's
// destination is checked by listingEntryPath: a plain file name, not present
// yet. A remote entry is downloaded into a fresh directory below taskStaging
// and then moved into place, so a stager's temporary files never meet
// another entry.
func reconstructDirectoryFromListing(ctx context.Context, stager execution.Stager, inputID string, obj map[string]any, dirPath, taskStaging string, logger *slog.Logger) error {
	listing, _ := obj["listing"].([]any)
	if err := os.Mkdir(dirPath, 0o755); err != nil {
		return fmt.Errorf("create listing dir %s: %w", dirPath, err)
	}

	for i, item := range listing {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}

		itemClass, _ := itemMap["class"].(string)
		itemBasename, _ := itemMap["basename"].(string)
		childID := fmt.Sprintf("%s.listing[%d]", inputID, i)

		if itemClass == "Directory" {
			// Reconstruct subdirectory directly under dirPath (no _inputs).
			subListing, hasListing := itemMap["listing"].([]any)
			if hasListing && len(subListing) > 0 {
				subDirPath, err := listingEntryPath(dirPath, itemBasename)
				if err != nil {
					return fmt.Errorf("%s: %w", childID, err)
				}
				if err := reconstructDirectoryFromListing(ctx, stager, childID, itemMap, subDirPath, taskStaging, logger); err != nil {
					return err
				}
				continue
			}
			// Directory with no listing — check if location is accessible.
			loc := ""
			if l, ok := itemMap["location"].(string); ok {
				loc = l
			} else if l, ok := itemMap["path"].(string); ok {
				loc = l
			}
			if loc != "" {
				_, localPath := cwl.ParseLocationScheme(loc)
				if _, err := os.Stat(localPath); err == nil {
					// Symlink the accessible directory into place.
					name := itemBasename
					if name == "" {
						name = filepath.Base(localPath)
					}
					destInDir, err := listingEntryPath(dirPath, name)
					if err != nil {
						return fmt.Errorf("%s: %w", childID, err)
					}
					if err := os.Symlink(localPath, destInDir); err != nil {
						return fmt.Errorf("symlink %s -> %s: %w", localPath, destInDir, err)
					}
					itemMap["path"] = destInDir
					itemMap["location"] = cwl.BuildLocation(cwl.SchemeFile, destInDir)
					continue
				}
			}
			// Empty directory with no accessible location — just create it.
			subDirPath, err := listingEntryPath(dirPath, itemBasename)
			if err != nil {
				return fmt.Errorf("%s: %w", childID, err)
			}
			if err := os.Mkdir(subDirPath, 0o755); err != nil {
				return fmt.Errorf("create subdirectory %s: %w", subDirPath, err)
			}
			itemMap["path"] = subDirPath
			itemMap["location"] = cwl.BuildLocation(cwl.SchemeFile, subDirPath)
			continue
		}

		// File entry — stage it, then copy/link into the directory (file
		// literals were already materialized by stageRemoteInputs).
		itemLoc := ""
		if l, ok := itemMap["path"].(string); ok {
			itemLoc = l
		} else if l, ok := itemMap["location"].(string); ok {
			itemLoc = l
		}

		if itemLoc == "" {
			continue
		}

		scheme, srcPath := cwl.ParseLocationScheme(itemLoc)

		// Stage remote files first. Without a basename the entry is named
		// after the last path segment of its location (no query or fragment),
		// as a local entry is named after its path.
		if scheme != cwl.SchemeFile && scheme != "" {
			if itemBasename == "" {
				itemBasename = shockLocationNodeID(itemLoc)
			}
			destPath, err := listingEntryPath(dirPath, itemBasename)
			if err != nil {
				return fmt.Errorf("%s: %w", childID, err)
			}
			tmpPath, err := stageInPath(itemBasename, taskStaging, "")
			if err != nil {
				return fmt.Errorf("%s: %w", childID, err)
			}
			logger.Debug("staging remote file in dir", "location", itemLoc, "dest", destPath)
			opts := staging.StageOptions{}
			if err := stager.StageIn(ctx, itemLoc, tmpPath, opts); err != nil {
				return fmt.Errorf("stage-in %s: %w", itemLoc, err)
			}
			if err := os.Rename(tmpPath, destPath); err != nil {
				return fmt.Errorf("%s: move into place: %w", childID, err)
			}
			_ = os.Remove(filepath.Dir(tmpPath))
			itemMap["path"] = destPath
			itemMap["location"] = cwl.BuildLocation(cwl.SchemeFile, destPath)
			continue
		}

		// Local file — verify it exists and copy into the directory.
		if filepath.IsAbs(srcPath) {
			if _, err := os.Stat(srcPath); err == nil {
				if itemBasename == "" {
					itemBasename = filepath.Base(srcPath)
				}
				destInDir, err := listingEntryPath(dirPath, itemBasename)
				if err != nil {
					return fmt.Errorf("%s: %w", childID, err)
				}
				if err := staging.CopyFile(srcPath, destInDir); err != nil {
					return fmt.Errorf("copy %s -> %s: %w", srcPath, destInDir, err)
				}
				itemMap["path"] = destInDir
				itemMap["location"] = cwl.BuildLocation(cwl.SchemeFile, destInDir)
			}
		}
	}

	obj["path"] = dirPath
	obj["location"] = cwl.BuildLocation(cwl.SchemeFile, dirPath)
	// Note: We intentionally preserve the listing on the object. Even though
	// the directory has been reconstructed on disk, some tests need the listing
	// metadata (e.g., for deep_listing). PopulateDirectoryListings will handle
	// cleanup for no_listing cases via removeListingFromInput.
	logger.Debug("reconstructed directory from listing",
		"input", inputID,
		"dir", dirPath,
	)
	return nil
}

// listingEntryPath returns dirPath/name for a listing entry of a rebuilt
// Directory. name must be a plain file name and nothing may be there yet (a
// duplicate entry, or a name an earlier entry took), so no write ever goes
// through a link the rebuild itself made.
func listingEntryPath(dirPath, name string) (string, error) {
	if err := checkPlainFileName(name); err != nil {
		return "", err
	}
	p := filepath.Join(dirPath, name)
	if _, err := os.Lstat(p); err == nil {
		return "", fmt.Errorf("entry %q is already present in the directory", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check entry %q: %w", name, err)
	}
	return p, nil
}

// toolexecGPU converts worker GPU config to toolexec GPU config.
func toolexecGPU(gpu GPUWorkerConfig) toolexec.GPUConfig {
	return toolexec.GPUConfig{
		Enabled:  gpu.Enabled,
		DeviceID: gpu.DeviceID,
	}
}
