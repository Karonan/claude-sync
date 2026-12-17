package sync

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
	"github.com/tawanorg/claude-sync/internal/crypto"
	"github.com/tawanorg/claude-sync/internal/storage"

	// Register storage adapters
	_ "github.com/tawanorg/claude-sync/internal/storage/gcs"
	_ "github.com/tawanorg/claude-sync/internal/storage/r2"
	_ "github.com/tawanorg/claude-sync/internal/storage/s3"
)

const defaultWorkers = 10

// maxDecompressedSize is the maximum allowed size for decompressed data (500MB).
// This prevents decompression bomb attacks from consuming excessive memory.
const maxDecompressedSize = 500 * 1024 * 1024

// ManifestKey is the remote storage key for file metadata (mtimes).
const ManifestKey = "_metadata/manifest.json"

// FileManifest stores metadata about synced files, primarily mtimes.
type FileManifest struct {
	Files map[string]FileMetadata `json:"files"`
}

// FileMetadata stores metadata for a single file.
type FileMetadata struct {
	ModTime time.Time `json:"mod_time"`
}

type Syncer struct {
	storage    storage.Storage
	encryptor  *crypto.Encryptor
	state      *SyncState
	claudeDir  string
	quiet      bool
	onProgress ProgressFunc
	cfg        *config.Config
	paths      *PathMapper
}

type SyncResult struct {
	Uploaded   []string
	Downloaded []string
	Deleted    []string
	Conflicts  []string
	Errors     []error
}

type ProgressEvent struct {
	Action   string // "upload", "download", "delete", "encrypt", "decrypt", "scan"
	Path     string
	Size     int64
	Current  int
	Total    int
	Complete bool
	Error    error
}

type ProgressFunc func(event ProgressEvent)

func NewSyncer(cfg *config.Config, quiet bool) (*Syncer, error) {
	storageCfg := cfg.GetStorageConfig()
	store, err := storage.New(storageCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage client: %w", err)
	}

	enc, err := crypto.NewEncryptor(cfg.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create encryptor: %w", err)
	}

	// Use overridden state path if provided, otherwise use default
	var state *SyncState
	if cfg.StateDirOverride != "" {
		state, err = LoadStateFromDir(cfg.StateDirOverride)
	} else {
		state, err = LoadState()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load state: %w", err)
	}

	// Use overridden claude dir if provided, otherwise use default
	claudeDir := config.ClaudeDir()
	if cfg.ClaudeDirOverride != "" {
		claudeDir = cfg.ClaudeDirOverride
	}

	homeDir, _ := os.UserHomeDir()
	mapper, err := NewPathMapper(homeDir, cfg.PathMap)
	if err != nil {
		return nil, err
	}
	state.CanonicalizePaths(mapper.CanonicalRelPath)

	return &Syncer{
		storage:   store,
		encryptor: enc,
		state:     state,
		claudeDir: claudeDir,
		quiet:     quiet,
		cfg:       cfg,
		paths:     mapper,
	}, nil
}

// NewSyncerWith creates a Syncer with pre-built dependencies (for testing).
func NewSyncerWith(cfg *config.Config, store storage.Storage, enc *crypto.Encryptor, state *SyncState, claudeDir string, quiet bool) *Syncer {
	homeDir, _ := os.UserHomeDir()
	mapper, _ := NewPathMapper(homeDir, cfg.PathMap)
	if state != nil {
		state.CanonicalizePaths(mapper.CanonicalRelPath)
	}
	return &Syncer{
		storage:   store,
		encryptor: enc,
		state:     state,
		claudeDir: claudeDir,
		quiet:     quiet,
		cfg:       cfg,
		paths:     mapper,
	}
}

func (s *Syncer) SetProgressFunc(fn ProgressFunc) {
	s.onProgress = fn
}

func (s *Syncer) progress(event ProgressEvent) {
	if s.onProgress != nil {
		s.onProgress(event)
	}
}

func (s *Syncer) isExcluded(relPath string) bool {
	return IsConflictCopy(relPath) || s.cfg.IsExcluded(relPath)
}

// syncPaths returns the set of ~/.claude paths to sync, honoring both the
// configured scope ("full" by default, or "sessions" for portable data only)
// and any sync_paths override, with scope acting as a ceiling.
func (s *Syncer) syncPaths() []string {
	return s.cfg.GetEffectiveSyncPaths()
}

// Scope returns the configured sync scope (empty means the default "full").
func (s *Syncer) Scope() string {
	return s.cfg.Scope
}

// SyncPaths returns the effective ~/.claude paths this syncer operates on, so
// callers such as the pre-pull backup cover exactly the set that pull can
// overwrite rather than recomputing it from scope alone.
func (s *Syncer) SyncPaths() []string {
	return s.syncPaths()
}

func (s *Syncer) log(format string, args ...interface{}) {
	if !s.quiet {
		fmt.Printf(format+"\n", args...)
	}
}

func (s *Syncer) Push(ctx context.Context) (*SyncResult, error) {
	result := &SyncResult{}

	s.progress(ProgressEvent{Action: "scan", Path: "Detecting changes..."})

	localFiles, err := s.localFiles()
	if err != nil {
		return nil, fmt.Errorf("failed to detect changes: %w", err)
	}
	changes, err := s.state.changesIn(s.claudeDir, localFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to detect changes: %w", err)
	}

	if len(changes) == 0 {
		s.progress(ProgressEvent{Action: "scan", Complete: true})
		return result, nil
	}

	// Separate uploads from deletes
	var uploads, deletes []FileChange
	for _, change := range changes {
		switch change.Action {
		case "add", "modify":
			uploads = append(uploads, change)
		case "delete":
			deletes = append(deletes, change)
		}
	}

	total := len(changes)
	var mu sync.Mutex
	var completed atomic.Int32

	// Process uploads concurrently
	if len(uploads) > 0 {
		sem := make(chan struct{}, defaultWorkers)
		var wg sync.WaitGroup

		for _, change := range uploads {
			wg.Add(1)
			go func(change FileChange) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				n := int(completed.Add(1))
				s.progress(ProgressEvent{
					Action:  "upload",
					Path:    change.Path,
					Size:    change.LocalSize,
					Current: n,
					Total:   total,
				})

				if err := s.uploadFile(ctx, change.Path); err != nil {
					s.progress(ProgressEvent{
						Action: "upload",
						Path:   change.Path,
						Error:  err,
					})
					mu.Lock()
					result.Errors = append(result.Errors, fmt.Errorf("%s: %w", change.Path, err))
					mu.Unlock()
					return
				}
				mu.Lock()
				result.Uploaded = append(result.Uploaded, change.Path)
				mu.Unlock()
			}(change)
		}
		wg.Wait()
	}

	// Process deletes (use batch delete if available, otherwise concurrent)
	if len(deletes) > 0 {
		deleteKeys := make([]string, len(deletes))
		for i, change := range deletes {
			deleteKeys[i] = s.remoteKey(change.Path)
		}
		if err := s.storage.DeleteBatch(ctx, deleteKeys); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("batch delete: %w", err))
		} else {
			for _, change := range deletes {
				s.state.RemoveFile(change.Path)
				result.Deleted = append(result.Deleted, change.Path)
			}
		}
	}

	s.progress(ProgressEvent{Action: "upload", Complete: true, Total: total})

	// Upload manifest with file mtimes for cross-device mtime preservation
	if len(result.Uploaded) > 0 || len(result.Deleted) > 0 {
		if err := s.uploadManifest(ctx); err != nil {
			// Log but don't fail - manifest is best-effort
			s.log("Warning: failed to upload manifest: %v", err)
		}
	}

	s.state.LastPush = time.Now()
	s.state.LastSync = time.Now()
	if err := s.state.Save(); err != nil {
		return result, fmt.Errorf("failed to save state: %w", err)
	}

	return result, nil
}

func (s *Syncer) Pull(ctx context.Context) (*SyncResult, error) {
	result := &SyncResult{}

	s.progress(ProgressEvent{Action: "scan", Path: "Fetching remote file list..."})

	// List all remote objects
	remoteObjects, err := s.storage.List(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("failed to list remote objects: %w", err)
	}

	if len(remoteObjects) == 0 {
		s.progress(ProgressEvent{Action: "scan", Complete: true})
		return result, nil
	}

	// Download manifest for mtime restoration (best-effort, may not exist)
	manifest, _ := s.downloadManifest(ctx)

	// Build remote file map
	remoteFiles, skipped := s.buildRemoteMap(remoteObjects)
	for _, key := range skipped {
		result.Errors = append(result.Errors,
			fmt.Errorf("%s: unknown path token; add the matching path_map entry on this device", key))
	}

	// Get current local files
	localFiles, err := s.localFiles()
	if err != nil {
		return nil, fmt.Errorf("failed to get local files: %w", err)
	}

	moved := s.movedChats(ctx, localFiles, remoteFiles)

	// Build list of files to download
	type downloadTask struct {
		localPath string
		remoteObj storage.ObjectInfo
	}
	var toDownload []downloadTask

	for localPath, remoteObj := range remoteFiles {
		localInfo, localExists := localFiles[localPath]
		stateFile := s.state.GetFile(localPath)

		shouldDownload := false

		if !localExists {
			// A chat deleted in the desktop app stays deleted, and one moved to another
			// folder here stays moved; push removes the old copy from remote.
			// (A chat whose delete note arrives in this same pull is removed by removeDeletedChats.)
			shouldDownload = !s.isDeletedChatFile(localPath) && !s.movedChatFile(localPath, moved)
		} else if stateFile != nil {
			// Check if remote changed since the version we last synced
			if stateFile.RemoteChanged(remoteObj.LastModified) {
				// Check if local was also modified
				localHash, _ := HashFile(filepath.Join(s.claudeDir, localPath))
				if localHash != stateFile.Hash {
					switch s.compareTranscript(ctx, localPath, remoteObj) {
					case transcriptLocalAhead:
						// Remote adds nothing: keep local, push uploads it
						s.state.MarkRemote(localPath, remoteObj.LastModified)
						continue
					case transcriptRemoteAhead:
						toDownload = append(toDownload, downloadTask{localPath, remoteObj})
						continue
					}
					// Conflict: both changed
					result.Conflicts = append(result.Conflicts, localPath)
					s.progress(ProgressEvent{
						Action: "conflict",
						Path:   localPath,
					})
					if err := s.handleConflict(ctx, localPath, remoteObj); err != nil {
						result.Errors = append(result.Errors, err)
					} else {
						// This remote version is saved; don't copy it again on every pull
						s.state.MarkRemote(localPath, remoteObj.LastModified)
					}
					continue
				}
				shouldDownload = true
			} else if stateFile.RemoteModTime.IsZero() {
				// Remote is the version we synced: backfill state written by older versions
				s.state.MarkRemote(localPath, remoteObj.LastModified)
			}
		} else if localInfo.ModTime().Before(remoteObj.LastModified) {
			shouldDownload = true
		}

		if shouldDownload {
			toDownload = append(toDownload, downloadTask{localPath, remoteObj})
		}
	}

	// Download files concurrently
	total := len(toDownload)
	if total > 0 {
		sem := make(chan struct{}, defaultWorkers)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var completed atomic.Int32

		for _, task := range toDownload {
			wg.Add(1)
			go func(task downloadTask) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				n := int(completed.Add(1))
				s.progress(ProgressEvent{
					Action:  "download",
					Path:    task.localPath,
					Size:    task.remoteObj.Size,
					Current: n,
					Total:   total,
				})

				// Get original mtime from manifest if available
				var mtime *time.Time
				if manifest != nil {
					if meta, ok := manifest.Files[task.localPath]; ok {
						mtime = &meta.ModTime
					}
				}

				if err := s.downloadFile(ctx, task.localPath, task.remoteObj.Key, mtime); err != nil {
					s.progress(ProgressEvent{
						Action: "download",
						Path:   task.localPath,
						Error:  err,
					})
					mu.Lock()
					result.Errors = append(result.Errors, fmt.Errorf("%s: %w", task.localPath, err))
					mu.Unlock()
					return
				}
				s.state.MarkRemote(task.localPath, task.remoteObj.LastModified)
				mu.Lock()
				result.Downloaded = append(result.Downloaded, task.localPath)
				mu.Unlock()
			}(task)
		}
		wg.Wait()
	}

	s.progress(ProgressEvent{Action: "download", Complete: true, Total: total})

	result.Deleted = s.removeDeletedChats()

	s.state.LastPull = time.Now()
	s.state.LastSync = time.Now()
	if err := s.state.Save(); err != nil {
		return result, fmt.Errorf("failed to save state: %w", err)
	}

	return result, nil
}

func (s *Syncer) Status(ctx context.Context) ([]FileChange, error) {
	localFiles, err := s.localFiles()
	if err != nil {
		return nil, err
	}
	return s.state.changesIn(s.claudeDir, localFiles)
}

// localFiles lists this device's synced files keyed by canonical path, so a
// project folder spelled with a lowercase drive letter lines up with its
// remote copy and its sync record.
func (s *Syncer) localFiles() (map[string]os.FileInfo, error) {
	files, err := GetLocalFiles(s.claudeDir, s.syncPaths(), s.isExcluded)
	if err != nil {
		return nil, err
	}
	canonical := make(map[string]os.FileInfo, len(files))
	for p, fi := range files {
		canonical[s.paths.CanonicalRelPath(p)] = fi
	}
	return canonical, nil
}

func (s *Syncer) uploadFile(ctx context.Context, relativePath string) error {
	fullPath := filepath.Join(s.claudeDir, relativePath)

	// Read file
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	// Replace machine-specific paths with portable tokens in session content
	if IsPortableContentPath(relativePath) {
		data = s.paths.NormalizeContent(relativePath, data)
	}

	// Compress
	compressed, err := gzipCompress(data)
	if err != nil {
		return fmt.Errorf("failed to compress: %w", err)
	}

	// Encrypt
	encrypted, err := s.encryptor.Encrypt(compressed)
	if err != nil {
		return fmt.Errorf("failed to encrypt: %w", err)
	}

	// Upload
	remoteKey := s.remoteKey(relativePath)
	if err := s.storage.Upload(ctx, remoteKey, encrypted); err != nil {
		return fmt.Errorf("failed to upload: %w", err)
	}

	// Update state
	info, _ := os.Stat(fullPath)
	hash, _ := HashFile(fullPath)
	s.state.UpdateFile(relativePath, info, hash)
	s.state.MarkUploaded(relativePath)
	// Best-effort: without it, the next pull falls back to this device's clock
	if obj, err := s.storage.Head(ctx, remoteKey); err == nil {
		s.state.MarkRemote(relativePath, obj.LastModified)
	}

	return nil
}

// downloadFile downloads and decrypts a file from remote storage.
// If originalMtime is non-nil, the file's modification time will be restored to that value.
func (s *Syncer) downloadFile(ctx context.Context, relativePath, remoteKey string, originalMtime *time.Time) error {
	// Download
	encrypted, err := s.storage.Download(ctx, remoteKey)
	if err != nil {
		return fmt.Errorf("failed to download: %w", err)
	}

	// Decrypt
	data, err := s.encryptor.Decrypt(encrypted)
	if err != nil {
		return fmt.Errorf("failed to decrypt: %w", err)
	}

	// Decompress if gzipped (backward-compatible with uncompressed data)
	if isGzipped(data) {
		data, err = gzipDecompress(data)
		if err != nil {
			return fmt.Errorf("failed to decompress: %w", err)
		}
	}

	// Replace portable tokens with this device's paths in session content
	if IsPortableContentPath(relativePath) {
		data = s.paths.ResolveContent(relativePath, data)
	}

	// Guard against path traversal from crafted remote keys
	fullPath := filepath.Join(s.claudeDir, relativePath)
	if !strings.HasPrefix(filepath.Clean(fullPath), filepath.Clean(s.claudeDir)+string(filepath.Separator)) {
		return fmt.Errorf("refusing to write outside %s: %s", s.claudeDir, relativePath)
	}

	// Ensure directory exists
	dir := filepath.Dir(fullPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	// Transcripts can contain secrets echoed by tools: keep them user-only
	if err := os.WriteFile(fullPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	// Restore original modification time if provided
	if originalMtime != nil {
		if err := os.Chtimes(fullPath, *originalMtime, *originalMtime); err != nil {
			// Log but don't fail - mtime restoration is best-effort
			s.log("Warning: failed to restore mtime for %s: %v", relativePath, err)
		}
	}

	// Update state
	info, _ := os.Stat(fullPath)
	hash, _ := HashFile(fullPath)
	s.state.UpdateFile(relativePath, info, hash)
	s.state.MarkUploaded(relativePath)

	return nil
}

type transcriptRelation int

const (
	transcriptDiverged    transcriptRelation = iota // each side has lines the other lacks
	transcriptLocalAhead                            // remote has nothing local lacks (or they match)
	transcriptRemoteAhead                           // local has nothing remote lacks
)

// knownMarketplacesPath gets a fresh lastUpdated from Claude Code whenever it
// checks a marketplace for updates, so both devices change it without the user
// doing anything.
const knownMarketplacesPath = "plugins/known_marketplaces.json"

// compareTranscript compares a .jsonl file on this device with a remote copy:
// its own, or for a moved chat (movedChats) the one left in its old folder.
// Transcripts only grow, so when one side holds every line of the other,
// keeping that side loses nothing. Both are compared with paths in remote form,
// ignoring the bookkeeping lines Claude Code writes on its own (session
// duration and cost totals, a bookmark of the last prompt, records of which
// messages a reply used, the link for following the chat from another device). known_marketplaces.json copies that differ only
// in lastUpdated take the remote one. Any other file, or a failed read, is
// diverged.
func (s *Syncer) compareTranscript(ctx context.Context, relPath string, obj storage.ObjectInfo) transcriptRelation {
	marketplaces := relPath == knownMarketplacesPath
	if !strings.HasSuffix(relPath, ".jsonl") && !marketplaces {
		return transcriptDiverged
	}
	local, err := os.ReadFile(filepath.Join(s.claudeDir, filepath.FromSlash(relPath)))
	if err != nil {
		return transcriptDiverged
	}
	if IsPortableContentPath(relPath) {
		local = s.paths.NormalizeContent(relPath, local)
	}
	remote, err := s.decryptRemote(ctx, obj.Key)
	if err != nil {
		return transcriptDiverged
	}
	if marketplaces {
		if sameIgnoringLastUpdated(local, remote) {
			return transcriptRemoteAhead
		}
		return transcriptDiverged
	}
	l, r := transcriptLines(local), transcriptLines(remote)
	switch {
	case containsAll(l, r):
		return transcriptLocalAhead
	case containsAll(r, l):
		return transcriptRemoteAhead
	}
	return transcriptDiverged
}

// transcriptLines keys each line by what identifies it: a message by its uuid
// (path spellings inside it can differ between devices after path mapping), a
// request blob by its hash, anything else by its text.
func transcriptLines(data []byte) map[string]bool {
	lines := map[string]bool{}
	for _, l := range bytes.Split(data, []byte("\n")) {
		l = bytes.TrimSuffix(l, []byte("\r"))
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		var id struct {
			Type string `json:"type"`
			UUID string `json:"uuid"`
			Hash string `json:"hash"`
		}
		_ = json.Unmarshal(l, &id)
		switch {
		case id.Type == "cost-state", id.Type == "last-prompt", id.Type == "data-flow-records", id.Type == "bridge-session":
			continue
		case id.UUID != "":
			lines["uuid:"+id.UUID] = true
		case id.Hash != "":
			lines[id.Type+":"+id.Hash] = true
		default:
			lines["text:"+string(l)] = true
		}
	}
	return lines
}

// sameIgnoringLastUpdated reports whether two JSON documents are equal once
// every "lastUpdated" field is left out.
func sameIgnoringLastUpdated(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(withoutLastUpdated(x), withoutLastUpdated(y))
}

func withoutLastUpdated(v any) any {
	switch v := v.(type) {
	case map[string]any:
		delete(v, "lastUpdated")
		for k, e := range v {
			v[k] = withoutLastUpdated(e)
		}
	case []any:
		for i, e := range v {
			v[i] = withoutLastUpdated(e)
		}
	}
	return v
}

func containsAll(have, want map[string]bool) bool {
	for l := range want {
		if !have[l] {
			return false
		}
	}
	return true
}

func (s *Syncer) handleConflict(ctx context.Context, relativePath string, remoteObj storage.ObjectInfo) error {
	s.log("Conflict detected: %s (keeping local, saving remote as .conflict)", relativePath)

	// Download remote version with conflict suffix
	conflictPath := relativePath + ".conflict." + time.Now().Format("20060102-150405")
	if err := s.downloadFile(ctx, conflictPath, remoteObj.Key, nil); err != nil {
		return fmt.Errorf("failed to save conflict file: %w", err)
	}

	return nil
}

// uploadManifest builds and uploads a manifest containing file mtimes from current state.
func (s *Syncer) uploadManifest(ctx context.Context) error {
	manifest := FileManifest{
		Files: make(map[string]FileMetadata),
	}

	// Build manifest from current state
	s.state.mu.Lock()
	for path, fs := range s.state.Files {
		manifest.Files[path] = FileMetadata{
			ModTime: fs.ModTime,
		}
	}
	s.state.mu.Unlock()

	// Serialize manifest
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to serialize manifest: %w", err)
	}

	// Compress
	compressed, err := gzipCompress(data)
	if err != nil {
		return fmt.Errorf("failed to compress manifest: %w", err)
	}

	// Encrypt
	encrypted, err := s.encryptor.Encrypt(compressed)
	if err != nil {
		return fmt.Errorf("failed to encrypt manifest: %w", err)
	}

	// Upload
	remoteKey := ManifestKey + ".age"
	if err := s.storage.Upload(ctx, remoteKey, encrypted); err != nil {
		return fmt.Errorf("failed to upload manifest: %w", err)
	}

	return nil
}

// downloadManifest downloads and parses the file manifest from remote storage.
// Returns nil if no manifest exists (backward compatibility with older syncs).
func (s *Syncer) downloadManifest(ctx context.Context) (*FileManifest, error) {
	remoteKey := ManifestKey + ".age"

	// Download
	encrypted, err := s.storage.Download(ctx, remoteKey)
	if err != nil {
		// Manifest may not exist for older syncs - that's OK
		return nil, nil
	}

	// Decrypt
	data, err := s.encryptor.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt manifest: %w", err)
	}

	// Decompress if gzipped
	if isGzipped(data) {
		data, err = gzipDecompress(data)
		if err != nil {
			return nil, fmt.Errorf("failed to decompress manifest: %w", err)
		}
	}

	// Parse
	var manifest FileManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse manifest: %w", err)
	}

	return &manifest, nil
}

func (s *Syncer) remoteKey(relativePath string) string {
	// Normalize machine-specific path segments, add .age extension
	return s.paths.NormalizeRelPath(relativePath) + ".age"
}

// localPath maps a remote key back to a local relative path. ok is false when
// the key uses a path_map token this device doesn't define.
func (s *Syncer) localPath(remoteKey string) (string, bool) {
	p, ok := s.paths.ResolveRelPath(strings.TrimSuffix(remoteKey, ".age"))
	return s.paths.CanonicalRelPath(p), ok
}

// buildRemoteMap maps remote objects to local relative paths, skipping
// non-encrypted keys, MCP data, excluded paths, and keys with unknown path
// tokens (reported via skipped). When a legacy un-normalized key and its
// normalized replacement both exist, the normalized one wins.
func (s *Syncer) buildRemoteMap(remoteObjects []storage.ObjectInfo) (remoteFiles map[string]storage.ObjectInfo, skipped []string) {
	remoteFiles = make(map[string]storage.ObjectInfo)
	for _, obj := range remoteObjects {
		// Skip non-encrypted files
		if !strings.HasSuffix(obj.Key, ".age") {
			continue
		}
		localPath, ok := s.localPath(obj.Key)
		if !ok {
			skipped = append(skipped, obj.Key)
			continue
		}
		// Skip external files (handled by MCP sync)
		if strings.HasPrefix(localPath, "_external/") {
			continue
		}
		// Skip metadata files (manifest, etc.)
		if strings.HasPrefix(localPath, "_metadata/") {
			continue
		}
		// Skip excluded paths
		if s.isExcluded(localPath) {
			continue
		}
		if existing, dup := remoteFiles[localPath]; dup {
			// Prefer the canonical (normalized) key over a legacy duplicate
			if existing.Key == s.remoteKey(localPath) {
				continue
			}
		}
		remoteFiles[localPath] = obj
	}
	return remoteFiles, skipped
}

func (s *Syncer) GetState() *SyncState {
	return s.state
}

// HasState returns true if the syncer has existing sync state (not first sync)
func (s *Syncer) HasState() bool {
	return !s.state.IsEmpty()
}

// FilePreview represents a file that would be affected by a pull operation
type FilePreview struct {
	Path       string
	LocalTime  time.Time
	RemoteTime time.Time
	LocalSize  int64
	RemoteSize int64
	LocalOnly  bool // File exists only locally
	RemoteOnly bool // File exists only remotely
}

// PullPreview represents what would happen during a pull operation
type PullPreview struct {
	WouldDownload  []FilePreview // New remote files that would be downloaded
	WouldOverwrite []FilePreview // Existing local files that would be replaced
	WouldKeep      []FilePreview // Local files that would be kept (local newer)
	WouldConflict  []FilePreview // Files that would create a conflict
	LocalOnlyFiles []FilePreview // Files that exist only locally
}

// PreviewPull returns a preview of what would happen during a pull operation
// without actually making any changes
func (s *Syncer) PreviewPull(ctx context.Context) (*PullPreview, error) {
	preview := &PullPreview{}

	// List all remote objects
	remoteObjects, err := s.storage.List(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("failed to list remote objects: %w", err)
	}

	// Build remote file map
	remoteFiles, _ := s.buildRemoteMap(remoteObjects)

	// Get current local files
	localFiles, err := s.localFiles()
	if err != nil {
		return nil, fmt.Errorf("failed to get local files: %w", err)
	}

	moved := s.movedChats(ctx, localFiles, remoteFiles)

	// Analyze each remote file
	for localPath, remoteObj := range remoteFiles {
		localInfo, localExists := localFiles[localPath]
		stateFile := s.state.GetFile(localPath)

		fp := FilePreview{
			Path:       localPath,
			RemoteTime: remoteObj.LastModified,
			RemoteSize: remoteObj.Size,
		}

		if localExists {
			fp.LocalTime = localInfo.ModTime()
			fp.LocalSize = localInfo.Size()
		}

		if !localExists {
			if s.isDeletedChatFile(localPath) || s.movedChatFile(localPath, moved) {
				continue // pull leaves deleted chats deleted and moved chats moved
			}
			// New file from remote
			fp.RemoteOnly = true
			preview.WouldDownload = append(preview.WouldDownload, fp)
		} else if stateFile != nil {
			// Check if remote changed since the version we last synced
			if stateFile.RemoteChanged(remoteObj.LastModified) {
				localHash, _ := HashFile(filepath.Join(s.claudeDir, localPath))
				if localHash != stateFile.Hash {
					// Conflict: both changed
					preview.WouldConflict = append(preview.WouldConflict, fp)
				} else {
					// Only remote changed
					preview.WouldOverwrite = append(preview.WouldOverwrite, fp)
				}
			} else {
				// Local is current
				preview.WouldKeep = append(preview.WouldKeep, fp)
			}
		} else {
			// No state - compare timestamps
			if localInfo.ModTime().Before(remoteObj.LastModified) {
				preview.WouldOverwrite = append(preview.WouldOverwrite, fp)
			} else {
				preview.WouldKeep = append(preview.WouldKeep, fp)
			}
		}
	}

	// Find local-only files
	for localPath, localInfo := range localFiles {
		if _, exists := remoteFiles[localPath]; !exists {
			preview.LocalOnlyFiles = append(preview.LocalOnlyFiles, FilePreview{
				Path:      localPath,
				LocalTime: localInfo.ModTime(),
				LocalSize: localInfo.Size(),
				LocalOnly: true,
			})
		}
	}

	return preview, nil
}

type DiffEntry struct {
	Path       string
	Status     string // see the Diff* constants
	Title      string // name of the chat the path belongs to, "" if unknown
	LocalSize  int64
	RemoteSize int64
	LocalTime  time.Time
	RemoteTime time.Time
}

// Diff statuses, named by what push/pull will do with the file.
const (
	DiffSynced        = "synced"
	DiffLocalNew      = "local_new"      // push uploads it
	DiffLocalChanged  = "local_changed"  // push uploads it
	DiffLocalDeleted  = "local_deleted"  // push deletes it from remote; pull restores it
	DiffChatDeleted   = "chat_deleted"   // deleted in the desktop app: push deletes it from remote, pull leaves it
	DiffExcluded      = "excluded"       // excluded since it was synced: push deletes it from remote, pull ignores it
	DiffRemoteNew     = "remote_new"     // pull downloads it
	DiffRemoteChanged = "remote_changed" // pull downloads it
	DiffBothChanged   = "both_changed"   // pull keeps local, saves remote as .conflict
	DiffUnknown       = "unknown"        // differs, but no sync record says which side changed
)

func (s *Syncer) Diff(ctx context.Context) ([]DiffEntry, error) {
	var entries []DiffEntry

	// Get local files
	localFiles, err := s.localFiles()
	if err != nil {
		return nil, fmt.Errorf("failed to get local files: %w", err)
	}

	// Get remote files
	remoteObjects, err := s.storage.List(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("failed to list remote objects: %w", err)
	}

	remoteFiles, _ := s.buildRemoteMap(remoteObjects)

	for relPath, info := range localFiles {
		e := DiffEntry{Path: relPath, Status: DiffLocalNew, LocalSize: info.Size(), LocalTime: info.ModTime()}
		if remoteObj, exists := remoteFiles[relPath]; exists {
			e.RemoteSize, e.RemoteTime = remoteObj.Size, remoteObj.LastModified
			e.Status = DiffUnknown
			if stateFile := s.state.GetFile(relPath); stateFile != nil {
				localHash, _ := HashFile(filepath.Join(s.claudeDir, relPath))
				localChanged := localHash != stateFile.Hash
				remoteChanged := stateFile.RemoteChanged(remoteObj.LastModified)
				switch {
				case localChanged && remoteChanged:
					// Same check pull makes before saving a .conflict copy
					switch s.compareTranscript(ctx, relPath, remoteObj) {
					case transcriptLocalAhead:
						e.Status = DiffLocalChanged
					case transcriptRemoteAhead:
						e.Status = DiffRemoteChanged
					default:
						e.Status = DiffBothChanged
					}
				case localChanged:
					e.Status = DiffLocalChanged
				case remoteChanged:
					e.Status = DiffRemoteChanged
				default:
					e.Status = DiffSynced
				}
			}
		}
		entries = append(entries, e)
	}

	for relPath, obj := range remoteFiles {
		if _, exists := localFiles[relPath]; !exists {
			status := DiffRemoteNew
			synced := s.state.GetFile(relPath) != nil
			switch {
			case s.isDeletedChatFile(relPath):
				if !synced {
					continue // never here, and pull won't fetch it: nothing to do
				}
				status = DiffChatDeleted
			// Synced before and gone now: deleted here (push keeps delete notes)
			case synced && !strings.HasSuffix(relPath, ".desktop-released.json"):
				status = DiffLocalDeleted
			}
			entries = append(entries, DiffEntry{Path: relPath, Status: status, RemoteSize: obj.Size, RemoteTime: obj.LastModified})
		}
	}

	// buildRemoteMap hides excluded files, but push still deletes the ones it
	// synced before the exclude, since they're in state and no longer local.
	for _, obj := range remoteObjects {
		relPath, ok := s.localPath(obj.Key)
		if ok && strings.HasSuffix(obj.Key, ".age") && !IsConflictCopy(relPath) && s.isExcluded(relPath) && s.state.GetFile(relPath) != nil {
			entries = append(entries, DiffEntry{Path: relPath, Status: DiffExcluded, RemoteSize: obj.Size, RemoteTime: obj.LastModified})
		}
	}

	s.nameChats(ctx, entries, remoteFiles)
	return entries, nil
}

// maxRemoteTitles caps how many transcripts one diff downloads just to read
// chat names.
// shortcut: chats past the cap show their id; cache titles in state if that bites.
const maxRemoteTitles = 50

var chatIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ChatID returns the project folder and chat id that relPath belongs to: the
// chat's transcript, a file in its folder, or its delete note.
func ChatID(relPath string) (project, id string, ok bool) {
	parts := strings.Split(relPath, "/")
	if len(parts) < 3 || parts[0] != "projects" {
		return "", "", false
	}
	id = parts[2]
	if len(parts) == 3 {
		id, _, _ = strings.Cut(id, ".")
	}
	return parts[1], id, chatIDRe.MatchString(id)
}

// movedChats returns the chats ("project/id") whose old copy pull must not
// restore. Claude Code moves a chat's files to another project folder when the
// chat enters a worktree; restored, the old copy is the one the desktop app
// opens, hiding everything said since. A chat counts as moved when this device
// synced its transcript, the transcript is gone from that folder, and a
// transcript of the same chat in another folder here holds every line of the
// remote copy, so leaving that copy out loses nothing. Push then removes it.
func (s *Syncer) movedChats(ctx context.Context, localFiles map[string]os.FileInfo, remoteFiles map[string]storage.ObjectInfo) map[string]bool {
	isTranscript := func(p, project, id string) bool { return p == "projects/"+project+"/"+id+".jsonl" }
	here := map[string][]string{} // chat id -> its transcripts on this device
	for p := range localFiles {
		if project, id, ok := ChatID(p); ok && isTranscript(p, project, id) {
			here[id] = append(here[id], p)
		}
	}
	moved := map[string]bool{}
	for p, obj := range remoteFiles {
		project, id, ok := ChatID(p)
		if _, local := localFiles[p]; !ok || local || !isTranscript(p, project, id) || s.state.GetFile(p) == nil {
			continue
		}
		for _, other := range here[id] {
			if s.compareTranscript(ctx, other, obj) == transcriptLocalAhead {
				moved[project+"/"+id] = true
				break
			}
		}
	}
	return moved
}

// movedChatFile reports whether relPath belongs to a chat in moved and this
// device synced it before: a file it never had still comes down.
func (s *Syncer) movedChatFile(relPath string, moved map[string]bool) bool {
	project, id, ok := ChatID(relPath)
	return ok && moved[project+"/"+id] && s.state.GetFile(relPath) != nil
}

// nameChats sets Title on pending entries that belong to a chat: the name it
// was renamed to (custom-title.json), else the transcript's title. Each is read
// locally, else from the remote copy: a deleted chat's files stay there until
// push removes them.
func (s *Syncer) nameChats(ctx context.Context, entries []DiffEntry, remoteFiles map[string]storage.ObjectInfo) {
	titles := map[string]string{} // "project/id" -> title
	fetch := map[string]string{}  // "project/id" -> remote path to read the title from
	for _, e := range entries {
		project, id, ok := ChatID(e.Path)
		if !ok || e.Status == DiffSynced {
			continue
		}
		k := project + "/" + id
		if _, seen := titles[k]; seen {
			continue
		}
		titles[k] = ""
		custom := "projects/" + k + "/custom-title.json"
		transcript := "projects/" + k + ".jsonl"
		if data, err := os.ReadFile(filepath.Join(s.claudeDir, filepath.FromSlash(custom))); err == nil && customTitle(data) != "" {
			titles[k] = customTitle(data)
		} else if _, ok := remoteFiles[custom]; ok {
			fetch[k] = custom
		} else if info, err := readTranscriptInfo(filepath.Join(s.claudeDir, filepath.FromSlash(transcript))); err == nil {
			titles[k] = info.title
		} else if _, ok := remoteFiles[transcript]; ok && len(fetch) < maxRemoteTitles {
			fetch[k] = transcript
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, defaultWorkers)
	for k, path := range fetch {
		wg.Add(1)
		go func(k, path string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			data, err := s.decryptRemote(ctx, remoteFiles[path].Key)
			if err != nil {
				return // name stays unknown; diff still works
			}
			title := customTitle(data)
			if strings.HasSuffix(path, ".jsonl") {
				title = parseTranscriptInfo(bytes.NewReader(data)).title
			}
			mu.Lock()
			titles[k] = title
			mu.Unlock()
		}(k, path)
	}
	wg.Wait()

	for i := range entries {
		if project, id, ok := ChatID(entries[i].Path); ok {
			entries[i].Title = titles[project+"/"+id]
		}
	}
}

func customTitle(data []byte) string {
	var c struct {
		CustomTitle string `json:"customTitle"`
	}
	_ = json.Unmarshal(data, &c)
	return c.CustomTitle
}

// claudeJSONPath returns the path to ~/.claude.json, respecting test overrides.
func (s *Syncer) claudeJSONPath() string {
	if s.cfg.ClaudeJSONOverride != "" {
		return s.cfg.ClaudeJSONOverride
	}
	return config.ClaudeJSONPath()
}

// PushMCP reads local MCP server configs, normalizes paths, and uploads them.
func (s *Syncer) PushMCP(ctx context.Context) (*MCPPushResult, error) {
	result := &MCPPushResult{}

	claudeJSON := s.claudeJSONPath()
	servers, err := ReadMCPServers(claudeJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP servers: %w", err)
	}
	if len(servers) == 0 {
		result.Unchanged = true
		return result, nil
	}

	homeDir, _ := os.UserHomeDir()
	normalized, err := NormalizeMCPServers(servers, homeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to normalize MCP paths: %w", err)
	}

	// Check if anything changed vs last push
	newHash, err := HashMCPServers(normalized)
	if err != nil {
		return nil, fmt.Errorf("failed to hash MCP servers: %w", err)
	}

	stateFile := s.state.GetFile(config.MCPRemoteKey)
	if stateFile != nil && stateFile.Hash == newHash {
		result.Unchanged = true
		return result, nil
	}

	// Serialize, compress, encrypt, upload
	data, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize MCP servers: %w", err)
	}

	compressed, err := gzipCompress(data)
	if err != nil {
		return nil, fmt.Errorf("failed to compress: %w", err)
	}

	encrypted, err := s.encryptor.Encrypt(compressed)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt: %w", err)
	}

	remoteKey := config.MCPRemoteKey + ".age"
	if err := s.storage.Upload(ctx, remoteKey, encrypted); err != nil {
		return nil, fmt.Errorf("failed to upload MCP servers: %w", err)
	}

	// Update state
	s.state.mu.Lock()
	s.state.Files[config.MCPRemoteKey] = &FileState{
		Path:     config.MCPRemoteKey,
		Hash:     newHash,
		Size:     int64(len(data)),
		ModTime:  time.Now(),
		Uploaded: time.Now(),
	}
	s.state.mu.Unlock()

	if err := s.state.SetMCPBaseline(normalized); err != nil {
		return nil, fmt.Errorf("failed to save MCP baseline: %w", err)
	}

	if err := s.state.Save(); err != nil {
		return nil, fmt.Errorf("failed to save state: %w", err)
	}

	result.ServersPushed = len(normalized)
	return result, nil
}

// PullMCP downloads remote MCP server configs and merges them with local configs.
func (s *Syncer) PullMCP(ctx context.Context) (*MCPPullResult, error) {
	result := &MCPPullResult{}

	// Download remote MCP data
	remoteKey := config.MCPRemoteKey + ".age"
	encrypted, err := s.storage.Download(ctx, remoteKey)
	if err != nil {
		// If the key doesn't exist, no remote MCP data
		result.NoRemote = true
		return result, nil
	}

	decrypted, err := s.encryptor.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt MCP data: %w", err)
	}

	if isGzipped(decrypted) {
		decrypted, err = gzipDecompress(decrypted)
		if err != nil {
			return nil, fmt.Errorf("failed to decompress MCP data: %w", err)
		}
	}

	var remoteServers MCPServers
	if err := json.Unmarshal(decrypted, &remoteServers); err != nil {
		return nil, fmt.Errorf("failed to parse remote MCP servers: %w", err)
	}

	// Read local servers
	claudeJSON := s.claudeJSONPath()
	localServers, err := ReadMCPServers(claudeJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to read local MCP servers: %w", err)
	}
	if localServers == nil {
		localServers = make(MCPServers)
	}

	// Normalize local for comparison
	homeDir, _ := os.UserHomeDir()
	localNormalized, err := NormalizeMCPServers(localServers, homeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to normalize local MCP paths: %w", err)
	}

	// Load baseline
	baseline, err := s.state.GetMCPBaseline()
	if err != nil {
		return nil, fmt.Errorf("failed to load MCP baseline: %w", err)
	}
	if baseline == nil {
		baseline = make(MCPServers)
	}

	// Three-way merge
	mergeResult := MergeMCPServers(localNormalized, remoteServers, baseline)

	// Resolve paths in merged result
	resolved, err := ResolveMCPServers(mergeResult.Merged, homeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve MCP paths: %w", err)
	}

	// Write merged result back to claude.json
	if err := WriteMCPServers(claudeJSON, resolved); err != nil {
		return nil, fmt.Errorf("failed to write MCP servers: %w", err)
	}

	// Update baseline to the merged normalized state
	if err := s.state.SetMCPBaseline(mergeResult.Merged); err != nil {
		return nil, fmt.Errorf("failed to save MCP baseline: %w", err)
	}

	// Update file state
	newHash, _ := HashMCPServers(mergeResult.Merged)
	s.state.mu.Lock()
	s.state.Files[config.MCPRemoteKey] = &FileState{
		Path:     config.MCPRemoteKey,
		Hash:     newHash,
		Size:     int64(len(decrypted)),
		ModTime:  time.Now(),
		Uploaded: time.Now(),
	}
	s.state.mu.Unlock()

	if err := s.state.Save(); err != nil {
		return nil, fmt.Errorf("failed to save state: %w", err)
	}

	result.Added = mergeResult.Added
	result.Updated = mergeResult.Updated
	result.Kept = mergeResult.Kept
	result.Conflicts = mergeResult.Conflicts
	return result, nil
}

// MCPStatus returns the current state of local MCP servers compared to the last sync.
type MCPStatusResult struct {
	Servers     MCPServers
	HasChanges  bool
	ServerCount int
}

func (s *Syncer) MCPStatus(ctx context.Context) (*MCPStatusResult, error) {
	claudeJSON := s.claudeJSONPath()
	servers, err := ReadMCPServers(claudeJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP servers: %w", err)
	}

	result := &MCPStatusResult{
		Servers:     servers,
		ServerCount: len(servers),
	}

	if servers == nil {
		return result, nil
	}

	homeDir, _ := os.UserHomeDir()
	normalized, err := NormalizeMCPServers(servers, homeDir)
	if err != nil {
		return nil, err
	}

	newHash, err := HashMCPServers(normalized)
	if err != nil {
		return nil, err
	}

	stateFile := s.state.GetFile(config.MCPRemoteKey)
	result.HasChanges = stateFile == nil || stateFile.Hash != newHash

	return result, nil
}

// isGzipped checks if data starts with the gzip magic number (0x1f 0x8b).
func isGzipped(data []byte) bool {
	return len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gzipDecompress(data []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	// Limit decompressed size to prevent decompression bomb attacks
	limited := io.LimitReader(r, maxDecompressedSize+1)
	result, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(result)) > maxDecompressedSize {
		return nil, fmt.Errorf("decompressed data exceeds %d bytes limit", maxDecompressedSize)
	}
	return result, nil
}
