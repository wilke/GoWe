package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// FileUploadConfig configures the file upload proxy endpoint.
type FileUploadConfig struct {
	// Enabled enables the /api/v1/files upload endpoint.
	Enabled bool

	// Backend specifies where uploaded files are stored.
	// Supported values: "shock", "s3", "local"
	Backend string

	// MaxSize is the maximum upload size in bytes (default: 1GB).
	MaxSize int64

	// TempDir is the temporary directory for buffering uploads.
	// If empty, uses os.TempDir().
	TempDir string

	// AllowedDownloadDirs is the list of directories from which files
	// can be downloaded via the GET /api/v1/files/download endpoint.
	// Paths are validated to prevent directory traversal.
	AllowedDownloadDirs []string

	// Shock configuration (when Backend == "shock")
	Shock ShockUploadConfig

	// S3 configuration (when Backend == "s3")
	S3 S3UploadConfig

	// Local configuration (when Backend == "local")
	Local LocalUploadConfig
}

// ShockUploadConfig configures Shock uploads.
type ShockUploadConfig struct {
	Host    string // Shock server host (e.g., "localhost:7445")
	UseHTTP bool   // Use HTTP instead of HTTPS
	Token   string // Default authentication token (optional)
}

// S3UploadConfig configures S3 uploads.
type S3UploadConfig struct {
	Endpoint        string // Custom endpoint for MinIO/Wasabi (empty = AWS)
	Region          string // AWS region (default: us-east-1)
	Bucket          string // Target bucket for uploads
	Prefix          string // Key prefix (default: "uploads/")
	AccessKeyID     string // AWS access key
	SecretAccessKey string // AWS secret key
	UsePathStyle    bool   // Required for MinIO
	DisableSSL      bool   // For local development
}

// LocalUploadConfig configures local filesystem uploads.
type LocalUploadConfig struct {
	Dir string // Directory to store uploaded files
}

// DefaultFileUploadConfig returns sensible defaults.
func DefaultFileUploadConfig() FileUploadConfig {
	return FileUploadConfig{
		Enabled: false,
		Backend: "local",
		MaxSize: 1 << 30, // 1GB
		S3: S3UploadConfig{
			Region: "us-east-1",
			Prefix: "uploads/",
		},
	}
}

// WithFileUploadConfig sets the file upload configuration.
func WithFileUploadConfig(cfg *FileUploadConfig) Option {
	return func(s *Server) {
		s.fileUploadConfig = cfg
	}
}

// handleUploadFile handles POST /api/v1/files
// Accepts multipart form with a "file" field.
// Returns the location URI of the uploaded file.
func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	if s.fileUploadConfig == nil || !s.fileUploadConfig.Enabled {
		respondError(w, reqID, http.StatusNotFound, &model.APIError{
			Code:    "FILE_UPLOAD_DISABLED",
			Message: "file upload endpoint is not enabled",
		})
		return
	}

	cfg := s.fileUploadConfig

	// Limit request size
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxSize)

	// Parse multipart form
	if err := r.ParseMultipartForm(32 << 20); err != nil { // 32MB memory limit
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: fmt.Sprintf("parse form: %v", err),
		})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "no file provided in 'file' field",
		})
		return
	}
	defer file.Close()

	// Create temporary file
	tempDir := cfg.TempDir
	if tempDir == "" {
		tempDir = os.TempDir()
	}
	tmpFile, err := os.CreateTemp(tempDir, "upload-*")
	if err != nil {
		s.logger.Error("create temp file", "error", err)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: "failed to create temp file",
		})
		return
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	// Copy uploaded file to temp. A completed copy and a correct copy are
	// different claims: io.Copy succeeding only means the write syscalls
	// were accepted, not that the bytes reached stable storage (a delayed
	// write can fail at fsync/Close) and not that the byte count matches
	// what the client sent. Sync and check Close, then verify the temp
	// file's on-disk size against the multipart part's known size
	// (header.Size, already known because ParseMultipartForm fully
	// materialized the part before handing it back).
	written, err := io.Copy(tmpFile, file)
	if err != nil {
		tmpFile.Close()
		s.logger.Error("write temp file", "error", err)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("failed to write temp file: %v", err),
		})
		return
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		s.logger.Error("sync temp file", "error", err)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("failed to sync temp file: %v", err),
		})
		return
	}
	if err := tmpFile.Close(); err != nil {
		s.logger.Error("close temp file", "error", err)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("failed to close temp file: %v", err),
		})
		return
	}
	if info, statErr := os.Stat(tmpPath); statErr == nil {
		if info.Size() != written {
			s.logger.Error("upload short write", "filename", header.Filename, "copied", written, "on_disk", info.Size())
			respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
				Code:    model.ErrInternal,
				Message: fmt.Sprintf("upload truncated for %s: copied %d bytes but %d bytes on disk", header.Filename, written, info.Size()),
			})
			return
		}
	}
	if header.Size > 0 && written != header.Size {
		s.logger.Error("upload size mismatch", "filename", header.Filename, "expected", header.Size, "got", written)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("upload truncated for %s: expected %d bytes, got %d bytes", header.Filename, header.Size, written),
		})
		return
	}

	// Stage to configured backend
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	var location string
	switch cfg.Backend {
	case "shock":
		location, err = s.uploadToShock(ctx, tmpPath, header.Filename, cfg)
	case "s3":
		location, err = s.uploadToS3(ctx, tmpPath, header.Filename, cfg)
	case "local":
		location, err = s.uploadToLocal(ctx, tmpPath, header.Filename, callerName(UserFromContext(r.Context())), cfg)
	default:
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("unknown upload backend: %s", cfg.Backend),
		})
		return
	}

	if err != nil {
		s.logger.Error("upload file", "backend", cfg.Backend, "error", err)
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    "UPLOAD_FAILED",
			Message: fmt.Sprintf("upload failed: %v", err),
		})
		return
	}

	s.logger.Info("file uploaded", "backend", cfg.Backend, "filename", header.Filename, "location", location)

	respondCreated(w, reqID, map[string]any{
		"location": location,
		"filename": header.Filename,
		"size":     header.Size,
	})
}

// uploadToShock uploads a file to Shock and returns the location URI.
func (s *Server) uploadToShock(ctx context.Context, tmpPath, filename string, cfg *FileUploadConfig) (string, error) {
	stager := staging.NewShockStager(staging.ShockConfig{
		DefaultHost: cfg.Shock.Host,
		Token:       cfg.Shock.Token,
		UseHTTP:     cfg.Shock.UseHTTP,
		Timeout:     5 * time.Minute,
		MaxRetries:  3,
	})

	// Use filename as "taskID" for metadata
	location, err := stager.StageOut(ctx, tmpPath, "upload-"+filepath.Base(filename), staging.StageOptions{
		Metadata: map[string]string{
			"original_filename": filename,
			"upload_time":       time.Now().UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return "", fmt.Errorf("shock upload: %w", err)
	}

	return location, nil
}

// uploadToS3 uploads a file to S3 and returns the location URI.
func (s *Server) uploadToS3(ctx context.Context, tmpPath, filename string, cfg *FileUploadConfig) (string, error) {
	stager, err := staging.NewS3Stager(staging.S3Config{
		Endpoint:        cfg.S3.Endpoint,
		Region:          cfg.S3.Region,
		AccessKeyID:     cfg.S3.AccessKeyID,
		SecretAccessKey: cfg.S3.SecretAccessKey,
		UsePathStyle:    cfg.S3.UsePathStyle,
		DisableSSL:      cfg.S3.DisableSSL,
		DefaultBucket:   cfg.S3.Bucket,
		StageOutPrefix:  cfg.S3.Prefix,
	})
	if err != nil {
		return "", fmt.Errorf("create s3 stager: %w", err)
	}

	// Key the object <prefix><timestamp>-<random>/<filename>: unique per upload
	// and ending in the original name, which CWL File.basename is derived from
	// (#349). Without RelPath the stager would name it after the temp file.
	// A prefix containing {taskID} already carries the unique part.
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", fmt.Errorf("upload id: %w", err)
	}
	uploadID := time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(rnd[:])
	relPath := filepath.Base(filename)
	if !strings.Contains(cfg.S3.Prefix, "{taskID}") {
		relPath = uploadID + "/" + relPath
	}
	location, err := stager.StageOut(ctx, tmpPath, uploadID, staging.StageOptions{RelPath: relPath})
	if err != nil {
		return "", fmt.Errorf("s3 upload: %w", err)
	}

	return location, nil
}

// uploadTimeLayout starts the name of a local upload's folder.
const uploadTimeLayout = "20060102-150405"

// uploadOwnerTag names the uploader in the folder of a local upload:
// "u" and the first 128 bits of the SHA-256 of the username.
func uploadOwnerTag(username string) string {
	sum := sha256.Sum256([]byte(username))
	return "u" + hex.EncodeToString(sum[:16])
}

// isOwnUploadDir reports whether name is the folder of a local upload
// made by username (<time>-<owner tag>-<random>).
func isOwnUploadDir(name, username string) bool {
	rest, ok := strings.CutPrefix(name[min(len(name), len(uploadTimeLayout)):], "-"+uploadOwnerTag(username)+"-")
	if !ok || rest == "" {
		return false
	}
	_, err := time.Parse(uploadTimeLayout, name[:len(uploadTimeLayout)])
	return err == nil
}

// PrepareLocalUploadDir creates the local upload directory if missing and
// checks that it, symlinks resolved, is a directory owned by the server
// account, restricting it to that account (0700). The server calls it at
// start-up (an unusable directory stops it) and before each upload.
func PrepareLocalUploadDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	return serverfs.CheckPrivateDir(real)
}

// uploadToLocal copies a file to local storage and returns a file:// URI.
// The upload directory is private to the server account; each upload gets
// its own folder (0700) whose name records the uploader (uploadOwnerTag).
func (s *Server) uploadToLocal(ctx context.Context, tmpPath, filename, owner string, cfg *FileUploadConfig) (string, error) {
	if cfg.Local.Dir == "" {
		return "", fmt.Errorf("local upload directory not configured")
	}

	// Each upload gets its own folder, created atomically, so concurrent
	// uploads of the same file name never share a path (#349). The file keeps
	// its name because CWL derives File.basename from the location.
	if err := PrepareLocalUploadDir(cfg.Local.Dir); err != nil {
		return "", fmt.Errorf("upload directory: %w", err)
	}
	destDir, err := os.MkdirTemp(cfg.Local.Dir, time.Now().UTC().Format(uploadTimeLayout)+"-"+uploadOwnerTag(owner)+"-*")
	if err != nil {
		return "", fmt.Errorf("create dir: %w", err)
	}

	destPath := filepath.Join(destDir, filepath.Base(filename))

	// Copy file
	if err := staging.CopyFile(tmpPath, destPath); err != nil {
		os.RemoveAll(destDir)
		return "", fmt.Errorf("copy file: %w", err)
	}

	return "file://" + destPath, nil
}

// handleDownloadFile handles GET /api/v1/files/download?location=file:///path/to/file
// (and submission_id=<id> for the outputs of a submission). A regular file
// is served as raw bytes, a directory the caller may list as a JSON listing
// of its entries; what the caller may read is decided by downloadGrant.
func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	if s.fileUploadConfig == nil || !s.fileUploadConfig.Enabled {
		respondError(w, reqID, http.StatusNotFound, &model.APIError{
			Code:    "FILE_DOWNLOAD_DISABLED",
			Message: "file download endpoint is not enabled",
		})
		return
	}

	location := r.URL.Query().Get("location")
	if location == "" {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "missing 'location' query parameter",
		})
		return
	}

	// The path as given, cleaned: what is granted is decided on it, and a
	// listing names its entries below it.
	filePath := filepath.Clean(strings.TrimPrefix(location, "file://"))
	forbidden := func() {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    "DOWNLOAD_FORBIDDEN",
			Message: "location is not in an allowed download directory or not yours to read",
		})
	}
	notFound := func() {
		respondError(w, reqID, http.StatusNotFound, &model.APIError{
			Code:    "FILE_NOT_FOUND",
			Message: fmt.Sprintf("file not found: %s", location),
		})
	}
	if !filepath.IsAbs(filePath) {
		forbidden()
		return
	}

	grant, err := s.downloadGrant(r.Context(), UserFromContext(r.Context()), filePath, r.URL.Query().Get("submission_id"))
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("check download: %v", err),
		})
		return
	}
	if grant == nil {
		forbidden()
		return
	}
	// The granted directory, symlinks resolved, must lie in a download
	// directory; below it the path is opened through os.Root, so no link
	// leads out of it. A task or upload folder must itself be no link, and
	// still the directory opened.
	var rootInfo os.FileInfo
	if grant.plainRoot {
		if rootInfo, err = os.Lstat(grant.root); err != nil || !rootInfo.IsDir() {
			if errors.Is(err, fs.ErrNotExist) {
				notFound()
			} else {
				forbidden()
			}
			return
		}
	}
	rootDir, err := filepath.EvalSymlinks(grant.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			notFound()
		} else {
			forbidden()
		}
		return
	}
	if !pathUnderAny(rootDir, s.fileUploadConfig.AllowedDownloadDirs) {
		forbidden()
		return
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		forbidden()
		return
	}
	defer root.Close()
	if rootInfo != nil {
		if opened, err := root.Stat("."); err != nil || !os.SameFile(rootInfo, opened) {
			forbidden()
			return
		}
	}
	f, err := root.OpenFile(grant.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			notFound()
		} else {
			forbidden()
		}
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("stat file: %v", err),
		})
		return
	}

	switch {
	case info.IsDir() && grant.list:
		s.serveDirectoryListing(w, reqID, f, filePath)
	case info.Mode().IsRegular():
		s.logger.Debug("serving file download", "path", filePath, "size", info.Size())
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	default:
		forbidden()
	}
}

// downloadGrant is what a download request may read: rel below root
// (opened through os.Root), and whether a directory there may be listed.
type downloadGrant struct {
	root string
	rel  string
	list bool
	// plainRoot: root itself must not be a symlink (a task or upload
	// folder; a configured download directory may be one).
	plainRoot bool
}

// downloadGrant decides what the caller may read at path (absolute,
// cleaned); nil: nothing.
//
//   - A server admin: anything below a download directory, listings
//     included.
//   - Anyone else (anonymous and service identities included): their own
//     local uploads (the upload's folder records the uploader); and, with
//     submissionID naming a submission they may read, a location that is
//     one of its outputs (submission or task outputs) or lies below an
//     output Directory, and whose outermost task-named ancestor (<task id>,
//     or its _output, _staging, _tmp siblings; taskDirOf) is a directory,
//     not a link, of one of the submission tree's tasks or of a task of
//     another submission they may read; that directory becomes the root. Only a directory at or below an
//     output Directory or an upload folder is listed.
func (s *Server) downloadGrant(ctx context.Context, uc *UserContext, path, submissionID string) (*downloadGrant, error) {
	if uc == nil || uc.User == nil {
		return nil, nil
	}
	cfg := s.fileUploadConfig
	if uc.User.IsAdmin() {
		for _, d := range cfg.AllowedDownloadDirs {
			if abs, err := filepath.Abs(d); err == nil {
				if rel, ok := relBelow(abs, path); ok {
					return &downloadGrant{root: abs, rel: rel, list: true}, nil
				}
			}
		}
		// A path reaching a download directory through a link.
		if real, err := filepath.EvalSymlinks(path); err == nil {
			for _, d := range cfg.AllowedDownloadDirs {
				if dReal, err := filepath.EvalSymlinks(d); err == nil {
					if rel, ok := relBelow(dReal, real); ok {
						return &downloadGrant{root: dReal, rel: rel, list: true}, nil
					}
				}
			}
		}
		return nil, nil
	}

	if cfg.Backend == "local" && cfg.Local.Dir != "" {
		if up, err := filepath.Abs(cfg.Local.Dir); err == nil {
			if rel, ok := relBelow(up, path); ok && rel != "." {
				folder, rest, _ := strings.Cut(rel, string(filepath.Separator))
				if isOwnUploadDir(folder, uc.User.Username) {
					if rest == "" {
						rest = "."
					}
					return &downloadGrant{root: filepath.Join(up, folder), rel: rest, list: true, plainRoot: true}, nil
				}
			}
		}
	}

	if submissionID == "" {
		return nil, nil
	}
	sub, err := s.store.GetSubmission(ctx, submissionID)
	if err != nil {
		return nil, err
	}
	if sub == nil || !requireSubmissionAccess(sub, uc) {
		return nil, nil
	}
	values := []any{sub.Outputs}
	taskIDs := map[string]bool{}
	for _, t := range sub.Tasks {
		values = append(values, t.Outputs)
		taskIDs[t.ID] = true
	}
	listable, ok := matchOutput(path, values)
	if !ok {
		return nil, nil
	}
	dir, err := s.taskDirOf(ctx, uc, path, sub.ID, taskIDs)
	if err != nil || dir == "" {
		return nil, err
	}
	rel, _ := relBelow(dir, path)
	return &downloadGrant{root: dir, rel: rel, list: listable, plainRoot: true}, nil
}

// relBelow returns p relative to dir when p is dir or lies below it
// (lexically).
func relBelow(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// matchOutput reports whether path is a local location (or path) of an
// output in values, or lies below an output Directory, and whether it is
// such a Directory or below one (listable).
func matchOutput(path string, values []any) (listable, ok bool) {
	consider := func(loc string, dir bool) {
		p := strings.TrimPrefix(loc, "file://")
		if !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		if p == path {
			ok = true
			listable = listable || dir
		} else if _, below := relBelow(p, path); below && dir {
			ok, listable = true, true
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			class, _ := x["class"].(string)
			for _, key := range []string{"location", "path"} {
				if loc, isStr := x[key].(string); isStr {
					consider(loc, class == "Directory")
				}
			}
			for _, item := range x {
				walk(item)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		case string:
			consider(x, false)
		}
	}
	for _, v := range values {
		walk(v)
	}
	return listable, ok
}

// taskDirSuffixes name a task's own directories: <task id> and its
// _output, _staging and _tmp siblings (worker and server executor task
// directories, stage-out directories).
var taskDirSuffixes = []string{"", "_output", "_staging", "_tmp"}

// taskDirOf returns the outermost directory at or above path named like a
// task's own directory (taskDirSuffixes), when that task belongs to the
// submission tree of top or to a submission the caller uc may read ("" otherwise).
// Outermost, so that whatever a tool can create in its directory, links
// named like a task directory included, lies below the returned directory.
// taskIDs are the tasks of top itself; another name is looked up only when
// it has the scheduler's task id form, and at most maxTaskLookups times.
func (s *Server) taskDirOf(ctx context.Context, uc *UserContext, path, top string, taskIDs map[string]bool) (string, error) {
	var dirs []string
	for p := path; ; p = filepath.Dir(p) {
		dirs = append(dirs, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	lookups := 0
	for i := len(dirs) - 1; i >= 0; i-- {
		name := filepath.Base(dirs[i])
		for _, suffix := range taskDirSuffixes {
			id, ok := strings.CutSuffix(name, suffix)
			if !ok || id == "" {
				continue
			}
			if taskIDs[id] {
				return dirs[i], nil
			}
			if !isTaskIDForm(id) {
				continue
			}
			if lookups++; lookups > maxTaskLookups {
				return "", nil
			}
			t, err := s.store.GetTask(ctx, id)
			if err != nil {
				return "", err
			}
			if t == nil {
				continue
			}
			// The outermost task directory decides: a directory of a task
			// the caller may not read is never entered.
			in, err := s.taskInTree(ctx, t, top)
			if err != nil {
				return "", err
			}
			if !in {
				// An output passed through from another submission of
				// the caller (an earlier one, say).
				sub, err := s.store.GetSubmission(ctx, t.SubmissionID)
				if err != nil || sub == nil || !requireSubmissionAccess(sub, uc) {
					return "", err
				}
			}
			return dirs[i], nil
		}
	}
	return "", nil
}

// isTaskIDForm reports whether id has the scheduler's task id form:
// "task_" and a UUID in lower case.
func isTaskIDForm(id string) bool {
	u, ok := strings.CutPrefix(id, "task_")
	if !ok || len(u) != 36 {
		return false
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
				return false
			}
		}
	}
	return true
}

// maxTaskLookups bounds the task lookups of one download check.
const maxTaskLookups = 8

// maxTreeDepth bounds the walk up a submission tree.
const maxTreeDepth = 64

// taskInTree reports whether t belongs to the submission top or to one of
// its descendants, walking up from t's submission through the parent
// (sub-workflow proxy) tasks.
func (s *Server) taskInTree(ctx context.Context, t *model.Task, top string) (bool, error) {
	for range maxTreeDepth {
		if t.SubmissionID == top {
			return true, nil
		}
		sub, err := s.store.GetSubmission(ctx, t.SubmissionID)
		if err != nil || sub == nil || sub.ParentTaskID == "" {
			return false, err
		}
		if t, err = s.store.GetTask(ctx, sub.ParentTaskID); err != nil || t == nil {
			return false, err
		}
	}
	return false, nil
}

// serveDirectoryListing returns a JSON listing of the entries of dir,
// opened at dirPath, named below dirPath.
func (s *Server) serveDirectoryListing(w http.ResponseWriter, reqID string, dir *os.File, dirPath string) {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError, &model.APIError{
			Code:    model.ErrInternal,
			Message: fmt.Sprintf("read directory: %v", err),
		})
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	listing := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		entryPath := filepath.Join(dirPath, entry.Name())
		item := map[string]any{
			"basename": entry.Name(),
			"location": "file://" + entryPath,
			"is_dir":   entry.IsDir(),
		}
		if info, err := entry.Info(); err == nil {
			item["size"] = info.Size()
		}
		listing = append(listing, item)
	}

	respondOK(w, reqID, listing)
}

// serverFileRootsSetter is the scheduler side of the loadContents roots
// wiring (scheduler.Loop.SetServerFileRoots).
type serverFileRootsSetter interface {
	SetServerFileRoots(roots []string)
}

// serverFileRoots returns the directories below which the scheduler may
// apply loadContents to a submitter's files: with the file proxy enabled,
// the local upload directory (files clients uploaded, e.g. by gowe run) and
// the download directories (files any client may already download, such as
// worker stage-out directories). None otherwise.
func (s *Server) serverFileRoots() []string {
	cfg := s.fileUploadConfig
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	var dirs []string
	if cfg.Backend == "local" && cfg.Local.Dir != "" {
		dirs = append(dirs, cfg.Local.Dir)
	}
	dirs = append(dirs, cfg.AllowedDownloadDirs...)
	// A relative directory is taken relative to the server's working
	// directory, as the download check (pathUnderAny) takes it.
	roots := make([]string, 0, len(dirs))
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			slog.Default().Warn("server file root ignored", "dir", d, "error", err)
			continue
		}
		roots = append(roots, abs)
	}
	return roots
}

// callerName is the username of uc ("" without one).
func callerName(uc *UserContext) string {
	if uc == nil || uc.User == nil {
		return ""
	}
	return uc.User.Username
}

// pathUnderAny reports whether filePath, with symlinks resolved, lies under
// one of dirs (also symlink-resolved; prefix + separator check, so a sibling
// with a shared name prefix never matches). An empty dirs allows nothing;
// a path that does not exist is never allowed.
func pathUnderAny(filePath string, dirs []string) bool {
	if len(dirs) == 0 {
		return false
	}

	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return false
	}
	cleanPath := filepath.Clean(resolved)
	for _, dir := range dirs {
		resolvedDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		cleanDir := filepath.Clean(resolvedDir)
		// Path must be under the allowed directory (prefix + separator check).
		if cleanPath == cleanDir || strings.HasPrefix(cleanPath, cleanDir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
