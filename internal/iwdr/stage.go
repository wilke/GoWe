package iwdr

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/cwlexpr"
	"github.com/me/gowe/internal/fileliteral"
)

// resolveIWDListing resolves the listing field which can be an array or an expression.
func resolveIWDListing(listingRaw any, inputs map[string]any, evaluator *cwlexpr.Evaluator) ([]any, error) {
	switch v := listingRaw.(type) {
	case []any:
		return v, nil
	case string:
		// listing itself is an expression.
		if cwlexpr.IsExpression(v) {
			ctx := cwlexpr.NewContext(inputs)
			result, err := evaluator.Evaluate(v, ctx)
			if err != nil {
				return nil, fmt.Errorf("evaluate listing expression: %w", err)
			}
			if arr, ok := result.([]any); ok {
				return arr, nil
			}
			// If result is a string that looks like JSON array (from YAML | blocks
			// which append trailing newline causing stringification), try to parse it.
			if str, ok := result.(string); ok {
				str = strings.TrimSpace(str)
				if strings.HasPrefix(str, "[") {
					var arr []any
					if err := json.Unmarshal([]byte(str), &arr); err == nil {
						return arr, nil
					}
				}
			}
			if result == nil {
				return nil, nil
			}
			// Single item.
			return []any{result}, nil
		}
		return nil, nil
	default:
		return nil, nil
	}
}

// stageIWDItem stages a single item from the InitialWorkDirRequirement listing.
// An item can be: a Dirent (map with entry/entryname), a File/Directory object,
// a string expression that evaluates to File/Directory/array, or null.
// Returns ContainerMounts for items with absolute entryname paths.
// allowAbsoluteEntryname controls whether absolute paths in entryname are permitted.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
// toolDoc marks an item written in the tool document's listing (not the
// result of a listing expression).
func stageIWDItem(item any, inputs map[string]any, workDir string, evaluator *cwlexpr.Evaluator, cwlDir string, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy, toolDoc bool) ([]ContainerMount, error) {
	switch v := item.(type) {
	case map[string]any:
		// Check if this is a File or Directory object (has "class" field).
		// A File or Directory written in the tool document (toolDoc) is no input of
		// the job: on a confined run it is copied into the working
		// directory (as a writable entry is), so that outputs naming it stay
		// inside the task's directories.
		if class, ok := v["class"].(string); ok {
			copyLiteral := toolDoc && !policy.trusted()
			lp := policy
			if copyLiteral {
				lp = policy.forToolLiteral() // bounded copies
			}
			switch class {
			case "File":
				resolveIWDObjectPaths(v, cwlDir)
				return stageIWDFile(v, "", copyLiteral, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, lp)
			case "Directory":
				resolveIWDObjectPaths(v, cwlDir)
				return stageIWDDirectory(v, "", copyLiteral, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, lp)
			}
		}
		// Otherwise treat as Dirent.
		return stageIWDDirent(v, inputs, workDir, evaluator, cwlDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)

	case []any:
		// An array in listing — flatten and stage each item.
		var mounts []ContainerMount
		for _, sub := range v {
			if sub == nil {
				continue
			}
			subMounts, err := stageIWDItem(sub, inputs, workDir, evaluator, cwlDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy, toolDoc)
			if err != nil {
				return nil, err
			}
			mounts = append(mounts, subMounts...)
		}
		return mounts, nil

	case string:
		// A bare expression in listing (e.g., "$(inputs.input_file)").
		if cwlexpr.IsExpression(v) {
			ctx := cwlexpr.NewContext(inputs)
			result, err := evaluator.Evaluate(v, ctx)
			if err != nil {
				return nil, fmt.Errorf("evaluate listing item: %w", err)
			}
			return stageIWDEvaluatedResult(result, "", false, workDir, inputs, evaluator, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
		}
		return nil, nil

	default:
		return nil, nil
	}
}

// resolveIWDObjectPaths resolves relative location/path fields in File/Directory
// objects found directly in InitialWorkDirRequirement listing, relative to the CWL file directory.
func resolveIWDObjectPaths(obj map[string]any, cwlDir string) {
	if cwlDir == "" {
		return
	}
	pathResolved := false
	if loc, ok := obj["location"].(string); ok && loc != "" && !filepath.IsAbs(loc) && !isURI(loc) {
		absLoc := filepath.Clean(filepath.Join(cwlDir, loc))
		obj["location"] = absLoc
		if _, hasPath := obj["path"]; !hasPath {
			obj["path"] = absLoc
			pathResolved = true
		}
	}
	if !pathResolved {
		if p, ok := obj["path"].(string); ok && p != "" && !filepath.IsAbs(p) {
			obj["path"] = filepath.Clean(filepath.Join(cwlDir, p))
		}
	}
	// Resolve listing entries recursively.
	if listing, ok := obj["listing"].([]any); ok {
		for _, item := range listing {
			if itemMap, ok := item.(map[string]any); ok {
				resolveIWDObjectPaths(itemMap, cwlDir)
			}
		}
	}
}

// stageIWDDirent stages a Dirent entry (map with entry, optional entryname and writable).
// Returns ContainerMounts for items with absolute entryname paths.
// allowAbsoluteEntryname controls whether absolute paths in entryname are permitted.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
func stageIWDDirent(dirent map[string]any, inputs map[string]any, workDir string, evaluator *cwlexpr.Evaluator, cwlDir string, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy) ([]ContainerMount, error) {
	entryname, _ := dirent["entryname"].(string)
	entryRaw := dirent["entry"]
	writable, _ := dirent["writable"].(bool)

	// entry can be nil (e.g., $(null)).
	if entryRaw == nil {
		return nil, nil
	}

	// Evaluate entryname if it's an expression.
	if entryname != "" && cwlexpr.IsExpression(entryname) {
		ctx := cwlexpr.NewContext(inputs)
		evaluated, err := evaluator.Evaluate(entryname, ctx)
		if err != nil {
			return nil, fmt.Errorf("evaluate entryname %q: %w", entryname, err)
		}
		entryname = fmt.Sprintf("%v", evaluated)
	}

	// Validate the evaluated entryname. Absolute paths are only allowed when
	// DockerRequirement is in requirements; a relative one must stay inside
	// the working directory.
	if strings.HasPrefix(entryname, "/") {
		if !allowAbsoluteEntryname {
			return nil, fmt.Errorf("absolute entryname %q requires DockerRequirement in requirements (not hints)", entryname)
		}
		if !copyForContainer && !filepath.IsLocal(relativeEntryname(entryname)) {
			return nil, fmt.Errorf("entryname %q is invalid: must stay inside the working directory", entryname)
		}
		if copyForContainer {
			if _, err := containerEntryPath(entryname); err != nil {
				return nil, err
			}
		}
	} else if entryname != "" && !filepath.IsLocal(entryname) {
		return nil, fmt.Errorf("entryname %q is invalid: must stay inside the working directory", entryname)
	}

	// Evaluate entry.
	switch v := entryRaw.(type) {
	case string:
		return stageIWDStringEntry(v, entryname, writable, inputs, workDir, evaluator, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
	case map[string]any:
		// File/Directory object literal.
		if class, ok := v["class"].(string); ok {
			switch class {
			case "File":
				return stageIWDFile(v, entryname, writable, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
			case "Directory":
				return stageIWDDirectory(v, entryname, writable, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
			}
		}
		return nil, nil
	default:
		return nil, nil
	}
}

// stageIWDStringEntry handles a Dirent entry that is a string (literal or expression).
// Returns ContainerMounts for items with absolute entryname paths.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
func stageIWDStringEntry(entry, entryname string, writable bool, inputs map[string]any, workDir string, evaluator *cwlexpr.Evaluator, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy) ([]ContainerMount, error) {
	if !cwlexpr.IsExpression(entry) {
		// Pure literal string content — unescape \$( to $(.
		content := strings.ReplaceAll(entry, "\\$(", "$(")
		content = strings.ReplaceAll(content, "\\${", "${")
		if entryname == "" {
			return nil, nil
		}
		return writeIWDFileWithMounts(workDir, entryname, content, copyForContainer, allowAbsoluteEntryname)
	}

	// Check if the entire string is a single expression (no surrounding text).
	// If so, the result type determines behavior (File object vs string content).
	// Important: check on the original entry, not trimmed — YAML | adds trailing \n
	// which makes it NOT a sole expression (content should include the trailing text).
	isSoleExpr := cwlexpr.IsSoleExpression(entry)

	ctx := cwlexpr.NewContext(inputs)
	evaluated, err := evaluator.Evaluate(entry, ctx)
	if err != nil {
		return nil, fmt.Errorf("evaluate entry for %q: %w", entryname, err)
	}

	if isSoleExpr {
		// Single expression — result could be File, Directory, array, string, number, etc.
		return stageIWDEvaluatedResult(evaluated, entryname, writable, workDir, inputs, evaluator, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
	}

	// String interpolation — result is usually string content.
	// However, if the expression returns an array or object (e.g., YAML pipe block with
	// trailing newline makes IsSoleExpression return false), we should JSON serialize it.
	// Per CWL spec test iwd-jsondump*-nl, JSON output should include trailing newline.
	var content string
	switch v := evaluated.(type) {
	case []any:
		// Array result — serialize to JSON with trailing newline.
		content = iwdResultToString(v) + "\n"
	case map[string]any:
		// Object result — check if it's a File/Directory.
		if class, ok := v["class"].(string); ok && (class == "File" || class == "Directory") {
			return stageIWDEvaluatedResult(evaluated, entryname, writable, workDir, inputs, evaluator, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
		}
		content = iwdResultToString(v) + "\n"
	case string:
		// String result — use as-is (includes any trailing text from original expression).
		content = v
	default:
		// Number, boolean, etc. — serialize with trailing newline (for YAML pipe blocks).
		content = iwdResultToString(v) + "\n"
	}
	if entryname == "" {
		return nil, nil
	}
	return writeIWDFileWithMounts(workDir, entryname, content, copyForContainer, allowAbsoluteEntryname)
}

// stageIWDEvaluatedResult stages the result of evaluating an expression.
// The result can be a File, Directory, array, string, number, null, etc.
// Returns ContainerMounts for items with absolute entryname paths.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
func stageIWDEvaluatedResult(result any, entryname string, writable bool, workDir string, inputs map[string]any, evaluator *cwlexpr.Evaluator, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy) ([]ContainerMount, error) {
	if result == nil {
		return nil, nil
	}

	switch v := result.(type) {
	case map[string]any:
		if class, ok := v["class"].(string); ok {
			switch class {
			case "File":
				return stageIWDFile(v, entryname, writable, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
			case "Directory":
				return stageIWDDirectory(v, entryname, writable, workDir, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
			}
		}
		// Object that isn't File/Directory — serialize to JSON.
		if entryname != "" {
			return writeIWDFileWithMounts(workDir, entryname, iwdResultToString(v), copyForContainer, allowAbsoluteEntryname)
		}
		return nil, nil

	case []any:
		// Could be an array of File/Directory objects or a JSON array to serialize.
		if len(v) > 0 {
			if first, ok := v[0].(map[string]any); ok {
				if class, ok := first["class"].(string); ok && (class == "File" || class == "Directory") {
					// Array of File/Directory objects — stage each.
					var mounts []ContainerMount
					for _, item := range v {
						itemMounts, err := stageIWDEvaluatedResult(item, "", writable, workDir, inputs, evaluator, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
						if err != nil {
							return nil, err
						}
						mounts = append(mounts, itemMounts...)
					}
					return mounts, nil
				}
			}
		}
		// JSON array — serialize.
		if entryname != "" {
			return writeIWDFileWithMounts(workDir, entryname, iwdResultToString(v), copyForContainer, allowAbsoluteEntryname)
		}
		return nil, nil

	case string:
		if entryname != "" {
			return writeIWDFileWithMounts(workDir, entryname, v, copyForContainer, allowAbsoluteEntryname)
		}
		return nil, nil

	default:
		// Number, bool, etc.
		if entryname != "" {
			return writeIWDFileWithMounts(workDir, entryname, iwdResultToString(v), copyForContainer, allowAbsoluteEntryname)
		}
		return nil, nil
	}
}

// stageIWDFile stages a CWL File object into the work directory.
// When copyForContainer is true, files are copied instead of symlinked (for Docker/Apptainer).
// If entryname is an absolute path and copyForContainer is true, returns a ContainerMount
// for the file to be mounted at that path inside the container.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
// literalDir: where a file literal is materialized (StageOptions.LiteralDir).
func stageIWDFile(fileObj map[string]any, entryname string, writable bool, workDir string, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy) ([]ContainerMount, error) {
	// A name taken from the object's basename is checked before anything,
	// file literals included, is written.
	if entryname == "" {
		if bn, ok := fileObj["basename"].(string); ok {
			if err := checkPlainName(bn); err != nil {
				return nil, err
			}
		}
	}

	// Handle file literals: File objects with "contents" but no path/location.
	// These need to be materialized as actual files before staging.
	if _, err := fileliteral.MaterializeFileObjectIn(fileObj, literalDir); err != nil {
		return nil, fmt.Errorf("materialize file literal: %w", err)
	}

	// Get source path.
	srcPath := ""
	if p, ok := fileObj["path"].(string); ok {
		srcPath = p
	} else if loc, ok := fileObj["location"].(string); ok {
		srcPath = strings.TrimPrefix(loc, "file://")
	}

	if srcPath == "" {
		return nil, nil
	}
	if err := policy.checkSource(srcPath); err != nil {
		return nil, fmt.Errorf("InitialWorkDirRequirement entry: %w", err)
	}

	// Handle absolute entryname for container execution.
	// Per CWL spec: "When executing in a container, entryname may be an absolute path."
	if copyForContainer && entryname != "" && strings.HasPrefix(entryname, "/") {
		return absoluteEntryMount(srcPath, entryname, false, writable, workDir, inplaceUpdate, policy)
	}

	// Determine destination name (for non-absolute entrynames).
	destName, err := iwdDestName(entryname, fileObj, srcPath)
	if err != nil {
		return nil, err
	}
	destPath, err := localDest(workDir, destName)
	if err != nil {
		return nil, err
	}

	// Record the staging for input path updates.
	if stagedPaths != nil && entryname != "" {
		absSrc, _ := filepath.Abs(srcPath)
		stagedPaths[absSrc] = destPath
	}

	// Copy files when writable or executing in container, but NOT when inplaceUpdate is active.
	// With InplaceUpdateRequirement: files MUST be symlinked so mutations affect the original,
	// regardless of container execution. The container must bind-mount the original location.
	shouldCopy := !inplaceUpdate && (writable || copyForContainer)
	if shouldCopy {
		if err := policy.chargeFile(srcPath); err != nil {
			return nil, fmt.Errorf("stage %q: %w", destName, err)
		}
		if err := copyFile(srcPath, destPath); err != nil {
			return nil, fmt.Errorf("stage %q: %w", destName, err)
		}
		if err := stageIWDSecondaryFiles(fileObj, workDir, destName, writable, stagedPaths, copyForContainer, inplaceUpdate, policy); err != nil {
			return nil, err
		}
		return nil, nil
	}
	// Non-writable or inplaceUpdate: symlink, to the path that was checked.
	absSrc := policy.linkTarget(srcPath)
	// The in-place mount is the directory holding the file, taken from the
	// unclean path (rawDir): only meaningful when its last element names
	// the file itself.
	if inplaceUpdate && copyForContainer && !policy.trusted() && !plainLastElement(absSrc) {
		return nil, fmt.Errorf("InplaceUpdateRequirement: source %q must end in a file name (not \"/\", \".\" or \"..\")", srcPath)
	}
	if err := os.Symlink(absSrc, destPath); err != nil {
		return nil, err
	}
	if err := stageIWDSecondaryFiles(fileObj, workDir, destName, writable, stagedPaths, copyForContainer, inplaceUpdate, policy); err != nil {
		return nil, err
	}

	// When inplaceUpdate + container: the symlink target must be bind-mounted
	// so the container can follow the symlink and write to the original file.
	if inplaceUpdate && copyForContainer {
		srcDir := filepath.Dir(absSrc)
		if !policy.trusted() {
			srcDir = rawDir(absSrc) // judged and mounted as one string
		}
		if _, err := policy.mountSource(srcDir, false); err != nil {
			return nil, fmt.Errorf("InplaceUpdateRequirement: %w", err)
		}
		return []ContainerMount{{
			HostPath:      srcDir,
			ContainerPath: srcDir,
		}}, nil
	}
	return nil, nil
}

// stageIWDSecondaryFiles stages secondaryFiles alongside a staged file.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
// Only a refusal by policy's source check is an error; other failures skip
// the secondary file.
func stageIWDSecondaryFiles(fileObj map[string]any, workDir, destName string, writable bool, stagedPaths map[string]string, copyForContainer bool, inplaceUpdate bool, policy *sourcePolicy) error {
	secFiles, ok := fileObj["secondaryFiles"].([]any)
	if !ok {
		return nil
	}
	for _, sf := range secFiles {
		sfObj, ok := sf.(map[string]any)
		if !ok {
			continue
		}
		sfPath := ""
		if p, ok := sfObj["path"].(string); ok {
			sfPath = p
		} else if loc, ok := sfObj["location"].(string); ok {
			sfPath = strings.TrimPrefix(loc, "file://")
		}
		if sfPath == "" {
			continue
		}
		if err := policy.checkSource(sfPath); err != nil {
			return fmt.Errorf("InitialWorkDirRequirement entry secondary file: %w", err)
		}
		sfDest, err := localDest(workDir, filepath.Base(sfPath))
		if err != nil {
			continue
		}
		// If the primary file was renamed with entryname, don't rename secondaryFiles.
		// Copy when writable or container, but NOT when inplaceUpdate is active.
		shouldCopy := !inplaceUpdate && (writable || copyForContainer)
		if shouldCopy {
			_ = copyFile(sfPath, sfDest)
		} else {
			_ = os.Symlink(policy.linkTarget(sfPath), sfDest)
		}
	}
	return nil
}

// stageIWDDirectory stages a CWL Directory object into the work directory.
// When copyForContainer is true, directories are copied instead of symlinked (for Docker/Apptainer).
// If entryname is an absolute path and copyForContainer is true, returns a ContainerMount.
// inplaceUpdate: if true, writable entries are symlinked instead of copied (InplaceUpdateRequirement).
func stageIWDDirectory(dirObj map[string]any, entryname string, writable bool, workDir string, stagedPaths map[string]string, literalDir string, copyForContainer bool, inplaceUpdate bool, allowAbsoluteEntryname bool, policy *sourcePolicy) ([]ContainerMount, error) {
	// Get source path.
	srcPath := ""
	if p, ok := dirObj["path"].(string); ok {
		srcPath = p
	} else if loc, ok := dirObj["location"].(string); ok {
		srcPath = strings.TrimPrefix(loc, "file://")
	}

	if srcPath != "" {
		if err := policy.checkSource(srcPath); err != nil {
			return nil, fmt.Errorf("InitialWorkDirRequirement entry: %w", err)
		}
	}

	// Handle absolute entryname for container execution.
	if copyForContainer && entryname != "" && strings.HasPrefix(entryname, "/") && srcPath != "" {
		return absoluteEntryMount(srcPath, entryname, true, writable, workDir, inplaceUpdate, policy)
	}

	// Determine destination name. A synthetic directory without a name
	// stages its listing into workDir itself.
	destName, destPath := "", workDir
	if _, hasBasename := dirObj["basename"]; entryname != "" || hasBasename || srcPath != "" {
		var err error
		if destName, err = iwdDestName(entryname, dirObj, srcPath); err != nil {
			return nil, err
		}
		if destPath, err = localDest(workDir, destName); err != nil {
			return nil, err
		}
	}

	// Handle Directory with listing but no source path (synthetic directory).
	if srcPath == "" {
		if err := os.MkdirAll(destPath, 0755); err != nil {
			return nil, fmt.Errorf("create directory %q: %w", destName, err)
		}
		// Stage listing contents if present.
		var mounts []ContainerMount
		if listing, ok := dirObj["listing"].([]any); ok {
			for _, item := range listing {
				if fileObj, ok := item.(map[string]any); ok {
					if class, _ := fileObj["class"].(string); class == "File" {
						itemMounts, err := stageIWDFile(fileObj, "", writable, destPath, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
						if err != nil {
							return nil, err
						}
						mounts = append(mounts, itemMounts...)
					} else if class == "Directory" {
						itemMounts, err := stageIWDDirectory(fileObj, "", writable, destPath, stagedPaths, literalDir, copyForContainer, inplaceUpdate, allowAbsoluteEntryname, policy)
						if err != nil {
							return nil, err
						}
						mounts = append(mounts, itemMounts...)
					}
				}
			}
		}
		return mounts, nil
	}

	// Copy when writable or executing in container, but NOT when inplaceUpdate is active.
	// With InplaceUpdateRequirement: dirs MUST be symlinked so mutations affect the original.
	shouldCopy := !inplaceUpdate && (writable || copyForContainer)
	if shouldCopy {
		if err := copyTree(srcPath, destPath, policy.treeOptions()); err != nil {
			return nil, fmt.Errorf("stage %q: %w", destName, err)
		}
		return nil, nil
	}

	// Non-writable or inplaceUpdate: symlink, to the path that was checked.
	absSrc := policy.linkTarget(srcPath)
	if err := os.Symlink(absSrc, destPath); err != nil {
		return nil, err
	}

	// When inplaceUpdate + container: bind-mount the original directory.
	if inplaceUpdate && copyForContainer {
		if _, err := policy.mountSource(absSrc, false); err != nil {
			return nil, fmt.Errorf("InplaceUpdateRequirement: %w", err)
		}
		return []ContainerMount{{
			HostPath:      absSrc,
			ContainerPath: absSrc,
		}}, nil
	}
	return nil, nil
}

// iwdDestName returns the name, relative to the working directory, at which a
// File or Directory entry is staged: the entryname when given, else the
// object's basename (a plain file name), else the source's base name.
func iwdDestName(entryname string, obj map[string]any, srcPath string) (string, error) {
	if entryname != "" {
		name := relativeEntryname(entryname)
		if !filepath.IsLocal(name) {
			return "", fmt.Errorf("entryname %q is invalid: must stay inside the working directory", entryname)
		}
		return name, nil
	}
	name := ""
	if bn, ok := obj["basename"].(string); ok {
		name = bn
	} else if srcPath != "" {
		name = filepath.Base(srcPath)
	}
	if err := checkPlainName(name); err != nil {
		return "", err
	}
	return name, nil
}

// absoluteEntryMount returns the container mount for a File or Directory
// entry with an absolute entryname. The source is checked by policy; a
// writable entry is copied into the working directory and the copy mounted
// read-write (unless updated in place), anything else is mounted read-only.
func absoluteEntryMount(srcPath, entryname string, isDir, writable bool, workDir string, inplaceUpdate bool, policy *sourcePolicy) ([]ContainerMount, error) {
	containerPath, err := containerEntryPath(entryname)
	if err != nil {
		return nil, err
	}
	if writable && inplaceUpdate {
		src, err := policy.mountSource(srcPath, false)
		if err != nil {
			return nil, fmt.Errorf("InplaceUpdateRequirement entry %q: %w", entryname, err)
		}
		return []ContainerMount{{HostPath: src, ContainerPath: containerPath, IsDirectory: isDir}}, nil
	}
	src, err := policy.mountSource(srcPath, true)
	if err != nil {
		return nil, fmt.Errorf("entry %q: %w", entryname, err)
	}
	if !writable {
		return []ContainerMount{{HostPath: src, ContainerPath: containerPath, IsDirectory: isDir, ReadOnly: true}}, nil
	}
	dest, err := mountStagePath(workDir, containerPath)
	if err != nil {
		return nil, err
	}
	if isDir {
		err = copyTree(src, dest, policy.treeOptions())
	} else {
		err = copyFile(src, dest)
	}
	if err != nil {
		return nil, fmt.Errorf("copy writable entry %q: %w", entryname, err)
	}
	return []ContainerMount{{HostPath: dest, ContainerPath: containerPath, IsDirectory: isDir}}, nil
}

// updateInputPathValue recursively updates paths for staged files.
func updateInputPathValue(v any, workDir string, stagedPaths map[string]string) {
	switch val := v.(type) {
	case map[string]any:
		if class, ok := val["class"].(string); ok && class == "File" {
			if origPath, ok := val["path"].(string); ok {
				// Check if this file was explicitly staged with entryname.
				if newPath, ok := stagedPaths[origPath]; ok {
					val["path"] = newPath
					val["basename"] = filepath.Base(newPath)
					return
				}
				// Otherwise check if staged by basename.
				bn := filepath.Base(origPath)
				stagedPath := filepath.Join(workDir, bn)
				if _, err := os.Lstat(stagedPath); err == nil {
					val["path"] = stagedPath
				}
			}
		}
		if class, ok := val["class"].(string); ok && class == "Directory" {
			if origPath, ok := val["path"].(string); ok {
				if newPath, ok := stagedPaths[origPath]; ok {
					val["path"] = newPath
					val["basename"] = filepath.Base(newPath)
				}
			}
		}
	case []any:
		for _, item := range val {
			updateInputPathValue(item, workDir, stagedPaths)
		}
	}
}

// iwdResultToString converts a value to its string representation for file content.
// Per CWL spec: objects and arrays are JSON-serialized (matching Python json.dumps format),
// numbers/booleans are stringified.
func iwdResultToString(v any) string {
	return cwlexpr.JsonDumps(v)
}

// isURI checks if a string is a URI.
func isURI(s string) bool {
	return len(s) > 5 && (s[:5] == "file:" || s[:5] == "http:" || s[:6] == "https:")
}
