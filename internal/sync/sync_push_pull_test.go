package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
	"github.com/tawanorg/claude-sync/internal/crypto"
	"github.com/tawanorg/claude-sync/internal/storage"
)

// mockStorage implements storage.Storage in-memory for testing.
type mockStorage struct {
	mu      sync.Mutex
	objects map[string]mockObject
	clock   time.Time
}

type mockObject struct {
	data         []byte
	lastModified time.Time
}

func newMockStorage() *mockStorage {
	return &mockStorage{objects: make(map[string]mockObject)}
}

func (m *mockStorage) Upload(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	// Like R2's Head, distinguish uploads only to the second: each upload lands a second later.
	if now := time.Now(); now.After(m.clock.Add(time.Second)) {
		m.clock = now
	} else {
		m.clock = m.clock.Add(time.Second)
	}
	m.objects[key] = mockObject{data: cp, lastModified: m.clock}
	return nil
}

func (m *mockStorage) Download(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("object not found: %s", key)
	}
	cp := make([]byte, len(obj.data))
	copy(cp, obj.data)
	return cp, nil
}

func (m *mockStorage) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *mockStorage) DeleteBatch(_ context.Context, keys []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.objects, k)
	}
	return nil
}

func (m *mockStorage) List(_ context.Context, prefix string) ([]storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []storage.ObjectInfo
	for key, obj := range m.objects {
		if strings.HasPrefix(key, prefix) {
			result = append(result, storage.ObjectInfo{
				Key:          key,
				Size:         int64(len(obj.data)),
				LastModified: obj.lastModified,
			})
		}
	}
	return result, nil
}

func (m *mockStorage) Head(_ context.Context, key string) (*storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("object not found: %s", key)
	}
	return &storage.ObjectInfo{
		Key:          key,
		Size:         int64(len(obj.data)),
		LastModified: obj.lastModified,
	}, nil
}

func (m *mockStorage) BucketExists(_ context.Context) (bool, error) {
	return true, nil
}

// ListUserObjects returns objects excluding metadata (_metadata/) and external (_external/) files.
// Use this in tests to count only actual synced user files.
func (m *mockStorage) ListUserObjects(ctx context.Context) ([]storage.ObjectInfo, error) {
	objs, err := m.List(ctx, "")
	if err != nil {
		return nil, err
	}
	var result []storage.ObjectInfo
	for _, obj := range objs {
		if strings.HasPrefix(obj.Key, "_metadata/") || strings.HasPrefix(obj.Key, "_external/") {
			continue
		}
		result = append(result, obj)
	}
	return result, nil
}

// helper to create a test syncer with mock storage and temp dirs
type testEnv struct {
	syncer    *Syncer
	store     *mockStorage
	claudeDir string
	stateDir  string
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	tmpDir := t.TempDir()
	claudeDir := filepath.Join(tmpDir, ".claude")
	stateDir := filepath.Join(tmpDir, ".claude-sync")

	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatalf("Failed to create claude dir: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatalf("Failed to create state dir: %v", err)
	}

	// Generate encryption key
	keyPath := filepath.Join(stateDir, "age-key.txt")
	if err := crypto.GenerateKeyFromPassphrase(keyPath, "test-passphrase"); err != nil {
		t.Fatalf("Failed to generate key: %v", err)
	}
	enc, err := crypto.NewEncryptor(keyPath)
	if err != nil {
		t.Fatalf("Failed to create encryptor: %v", err)
	}

	state, err := LoadStateFromDir(stateDir)
	if err != nil {
		t.Fatalf("Failed to load state: %v", err)
	}

	store := newMockStorage()
	syncer := &Syncer{
		storage:   store,
		encryptor: enc,
		state:     state,
		claudeDir: claudeDir,
		quiet:     true,
		cfg:       &config.Config{},
	}

	return &testEnv{
		syncer:    syncer,
		store:     store,
		claudeDir: claudeDir,
		stateDir:  stateDir,
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("Failed to create dir for %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to write %s: %v", name, err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("Failed to read %s: %v", name, err)
	}
	return string(data)
}

func TestPushUploadsNewFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# My Settings")
	writeFile(t, env.claudeDir, "settings.json", `{"theme":"dark"}`)

	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	if len(result.Uploaded) != 2 {
		t.Errorf("Expected 2 uploads, got %d: %v", len(result.Uploaded), result.Uploaded)
	}
	if len(result.Errors) > 0 {
		t.Errorf("Unexpected errors: %v", result.Errors)
	}

	// Verify files exist in mock storage with .age suffix (excluding metadata)
	objs, _ := env.store.ListUserObjects(ctx)
	if len(objs) != 2 {
		t.Errorf("Expected 2 objects in storage, got %d", len(objs))
	}
	for _, obj := range objs {
		if !strings.HasSuffix(obj.Key, ".age") {
			t.Errorf("Expected .age suffix on key %s", obj.Key)
		}
	}
}

func TestPushUploadsModifiedFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# V1")

	// Initial push
	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Initial push failed: %v", err)
	}
	if len(result.Uploaded) != 1 {
		t.Fatalf("Expected 1 upload, got %d", len(result.Uploaded))
	}

	// Modify the file
	writeFile(t, env.claudeDir, "CLAUDE.md", "# V2 - modified")

	// Second push
	result, err = env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Second push failed: %v", err)
	}
	if len(result.Uploaded) != 1 {
		t.Errorf("Expected 1 modified upload, got %d", len(result.Uploaded))
	}
}

func TestPushDeletesRemovedFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# Settings")

	// Push
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Delete local file
	_ = os.Remove(filepath.Join(env.claudeDir, "CLAUDE.md"))

	// Push again
	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Delete push failed: %v", err)
	}
	if len(result.Deleted) != 1 {
		t.Errorf("Expected 1 delete, got %d", len(result.Deleted))
	}

	// Verify removed from storage (excluding metadata)
	objs, _ := env.store.ListUserObjects(ctx)
	if len(objs) != 0 {
		t.Errorf("Expected 0 objects in storage after delete, got %d", len(objs))
	}
}

func TestPullDownloadsNewRemoteFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Simulate remote files by encrypting and uploading directly to mock storage
	content := []byte("# Remote Settings")
	encrypted, err := env.syncer.encryptor.Encrypt(content)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	if err := env.store.Upload(ctx, "CLAUDE.md.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	// Pull
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Downloaded) != 1 {
		t.Errorf("Expected 1 download, got %d: %v", len(result.Downloaded), result.Downloaded)
	}

	// Verify local file
	got := readFile(t, env.claudeDir, "CLAUDE.md")
	if got != "# Remote Settings" {
		t.Errorf("Expected '# Remote Settings', got %q", got)
	}
}

func TestPullSkipsUnchangedFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# Synced")

	// Push to establish state
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Pull — nothing should be downloaded since remote hasn't changed beyond our push
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Downloaded) != 0 {
		t.Errorf("Expected 0 downloads (unchanged), got %d: %v", len(result.Downloaded), result.Downloaded)
	}
}

func TestPullDetectsConflicts(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "history.jsonl", `{"event":"local-v1"}`)

	// Push to establish baseline
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Modify local file (simulating local changes)
	writeFile(t, env.claudeDir, "history.jsonl", `{"event":"local-v2"}`)

	// Modify remote file (simulating another device pushing)
	remoteContent := []byte(`{"event":"remote-v2"}`)
	encrypted, err := env.syncer.encryptor.Encrypt(remoteContent)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	// Small delay to ensure remote timestamp is after the state's Uploaded time
	time.Sleep(10 * time.Millisecond)
	if err := env.store.Upload(ctx, "history.jsonl.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	// Pull — should detect conflict
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Conflicts) != 1 {
		t.Errorf("Expected 1 conflict, got %d: %v", len(result.Conflicts), result.Conflicts)
	}

	// Local file should be preserved
	got := readFile(t, env.claudeDir, "history.jsonl")
	if got != `{"event":"local-v2"}` {
		t.Errorf("Local file should be preserved, got %q", got)
	}

	// A .conflict file should exist
	entries, err := os.ReadDir(env.claudeDir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	conflictFound := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "history.jsonl.conflict.") {
			conflictFound = true
			// Verify conflict file contains remote content
			data, _ := os.ReadFile(filepath.Join(env.claudeDir, e.Name()))
			if string(data) != `{"event":"remote-v2"}` {
				t.Errorf("Conflict file should contain remote content, got %q", string(data))
			}
		}
	}
	if !conflictFound {
		t.Error("Expected a .conflict file to be created")
	}
}

func TestNoConflictWhenOnlyRemoteChanged(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# V1")

	// Push to establish baseline
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Remote changes (another device pushes a new version)
	remoteContent := []byte("# V2 from other device")
	encrypted, err := env.syncer.encryptor.Encrypt(remoteContent)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := env.store.Upload(ctx, "CLAUDE.md.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	// Local file NOT modified (hash matches state)
	// Pull — should download without conflict
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Conflicts) != 0 {
		t.Errorf("Expected 0 conflicts, got %d", len(result.Conflicts))
	}
	if len(result.Downloaded) != 1 {
		t.Errorf("Expected 1 download, got %d", len(result.Downloaded))
	}

	got := readFile(t, env.claudeDir, "CLAUDE.md")
	if got != "# V2 from other device" {
		t.Errorf("Expected remote content, got %q", got)
	}
}

func TestPushThenPullRoundTrip(t *testing.T) {
	// Device A pushes, Device B (fresh) pulls — content should match
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "shared-state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatalf("Failed to create state dir: %v", err)
	}

	// Shared encryption key
	keyPath := filepath.Join(stateDir, "age-key.txt")
	if err := crypto.GenerateKeyFromPassphrase(keyPath, "round-trip-test"); err != nil {
		t.Fatalf("Failed to generate key: %v", err)
	}
	enc, err := crypto.NewEncryptor(keyPath)
	if err != nil {
		t.Fatalf("Failed to create encryptor: %v", err)
	}

	sharedStore := newMockStorage()

	// Device A setup
	deviceADir := filepath.Join(tmpDir, "deviceA", ".claude")
	deviceAStateDir := filepath.Join(tmpDir, "deviceA", ".claude-sync")
	if err := os.MkdirAll(deviceADir, 0755); err != nil {
		t.Fatalf("Failed to create deviceA claude dir: %v", err)
	}
	if err := os.MkdirAll(deviceAStateDir, 0700); err != nil {
		t.Fatalf("Failed to create deviceA state dir: %v", err)
	}

	stateA, _ := LoadStateFromDir(deviceAStateDir)
	syncerA := &Syncer{
		storage:   sharedStore,
		encryptor: enc,
		state:     stateA,
		claudeDir: deviceADir,
		quiet:     true,
		cfg:       &config.Config{},
	}

	// Device A creates files and pushes
	writeFile(t, deviceADir, "CLAUDE.md", "# Shared config")
	writeFile(t, deviceADir, "settings.json", `{"theme":"dark","fontSize":14}`)
	writeFile(t, deviceADir, "agents/helper.json", `{"name":"helper","model":"opus"}`)

	ctx := context.Background()
	resultA, err := syncerA.Push(ctx)
	if err != nil {
		t.Fatalf("Device A push failed: %v", err)
	}
	if len(resultA.Uploaded) != 3 {
		t.Fatalf("Device A expected 3 uploads, got %d", len(resultA.Uploaded))
	}

	// Device B setup (fresh, no local files)
	deviceBDir := filepath.Join(tmpDir, "deviceB", ".claude")
	deviceBStateDir := filepath.Join(tmpDir, "deviceB", ".claude-sync")
	if err := os.MkdirAll(deviceBDir, 0755); err != nil {
		t.Fatalf("Failed to create deviceB claude dir: %v", err)
	}
	if err := os.MkdirAll(deviceBStateDir, 0700); err != nil {
		t.Fatalf("Failed to create deviceB state dir: %v", err)
	}

	stateB, _ := LoadStateFromDir(deviceBStateDir)
	syncerB := &Syncer{
		storage:   sharedStore,
		encryptor: enc,
		state:     stateB,
		claudeDir: deviceBDir,
		quiet:     true,
		cfg:       &config.Config{},
	}

	// Device B pulls
	resultB, err := syncerB.Pull(ctx)
	if err != nil {
		t.Fatalf("Device B pull failed: %v", err)
	}
	if len(resultB.Downloaded) != 3 {
		t.Errorf("Device B expected 3 downloads, got %d: %v", len(resultB.Downloaded), resultB.Downloaded)
	}

	// Verify content matches
	if got := readFile(t, deviceBDir, "CLAUDE.md"); got != "# Shared config" {
		t.Errorf("CLAUDE.md mismatch: %q", got)
	}
	if got := readFile(t, deviceBDir, "settings.json"); got != `{"theme":"dark","fontSize":14}` {
		t.Errorf("settings.json mismatch: %q", got)
	}
	if got := readFile(t, deviceBDir, "agents/helper.json"); got != `{"name":"helper","model":"opus"}` {
		t.Errorf("agents/helper.json mismatch: %q", got)
	}
}

func TestConflictCreatesConflictFile(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Push initial version of history.jsonl
	writeFile(t, env.claudeDir, "history.jsonl", "line1\n")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Local appends
	writeFile(t, env.claudeDir, "history.jsonl", "line1\nline2-local\n")

	// Remote also changed
	remoteData := []byte("line1\nline2-remote\n")
	encrypted, _ := env.syncer.encryptor.Encrypt(remoteData)
	time.Sleep(10 * time.Millisecond)
	if err := env.store.Upload(ctx, "history.jsonl.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	// Pull
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}

	// Should have conflict
	if len(result.Conflicts) != 1 {
		t.Fatalf("Expected 1 conflict, got %d", len(result.Conflicts))
	}
	if result.Conflicts[0] != "history.jsonl" {
		t.Errorf("Expected conflict on history.jsonl, got %s", result.Conflicts[0])
	}

	// Local preserved
	local := readFile(t, env.claudeDir, "history.jsonl")
	if local != "line1\nline2-local\n" {
		t.Errorf("Local should be preserved, got %q", local)
	}

	// Conflict file has remote content
	entries, _ := os.ReadDir(env.claudeDir)
	found := false
	for _, e := range entries {
		if strings.Contains(e.Name(), "history.jsonl.conflict.") {
			found = true
			data, _ := os.ReadFile(filepath.Join(env.claudeDir, e.Name()))
			if string(data) != "line1\nline2-remote\n" {
				t.Errorf("Conflict file content mismatch: %q", string(data))
			}
		}
	}
	if !found {
		t.Error("No .conflict file created")
	}
}

func TestPushNoChangesIsNoop(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Push with no files — should be a no-op
	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if len(result.Uploaded) != 0 {
		t.Errorf("Expected 0 uploads, got %d", len(result.Uploaded))
	}
	if len(result.Deleted) != 0 {
		t.Errorf("Expected 0 deletes, got %d", len(result.Deleted))
	}
}

func TestPullEmptyRemoteIsNoop(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Pull with nothing in remote
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Downloaded) != 0 {
		t.Errorf("Expected 0 downloads, got %d", len(result.Downloaded))
	}
}

// TestPullSetsRestrictivePermissions verifies that files created by a pull are
// 0600 and directories created by a pull are 0700. ~/.claude can contain API
// keys, prompts, and personal context, so it must not be world-readable.
//
// Uses a nested remote path (agents/helper.json) so the pull actually has to
// create the parent directory — os.MkdirAll does not modify the mode of
// pre-existing directories, and env.claudeDir was created at 0755 by setup.
func TestPullSetsRestrictivePermissions(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	content := []byte(`{"name":"helper","model":"opus"}`)
	encrypted, err := env.syncer.encryptor.Encrypt(content)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	if err := env.store.Upload(ctx, "agents/helper.json.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	if _, err := env.syncer.Pull(ctx); err != nil {
		t.Fatalf("Pull failed: %v", err)
	}

	// File created by pull must be user-only readable/writable.
	filePath := filepath.Join(env.claudeDir, "agents/helper.json")
	fi, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("Stat file failed: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("Expected file mode 0600, got %o", got)
	}

	// Directory created by pull must be user-only.
	dirPath := filepath.Join(env.claudeDir, "agents")
	di, err := os.Stat(dirPath)
	if err != nil {
		t.Fatalf("Stat dir failed: %v", err)
	}
	if got := di.Mode().Perm(); got != 0700 {
		t.Errorf("Expected dir mode 0700, got %o", got)
	}
}

// A device whose clock lags the storage server must not see its own push as a
// remote change: that faked conflicts for chats still being written.
func TestNoConflictFromClockSkewOnOwnPush(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "history.jsonl", "line1\n")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Server clock runs a minute ahead of this device's
	env.syncer.state.Files["history.jsonl"].Uploaded = time.Now().Add(-time.Minute)

	writeFile(t, env.claudeDir, "history.jsonl", "line1\nline2\n")
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Conflicts) != 0 {
		t.Errorf("Expected no conflict, got %v", result.Conflicts)
	}
}

func TestConflictNotRecreatedOnEveryPull(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "history.jsonl", "line1\n")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	writeFile(t, env.claudeDir, "history.jsonl", "line1\nlocal\n")
	encrypted, _ := env.syncer.encryptor.Encrypt([]byte("line1\nremote\n"))
	time.Sleep(10 * time.Millisecond)
	if err := env.store.Upload(ctx, "history.jsonl.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}

	first, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	second, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Second pull failed: %v", err)
	}
	if len(first.Conflicts) != 1 || len(second.Conflicts) != 0 {
		t.Errorf("Expected 1 then 0 conflicts, got %v then %v", first.Conflicts, second.Conflicts)
	}
}

func TestConflictCopiesStayLocal(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const copyName = "history.jsonl.conflict.20260101-000000"

	// Push never uploads a local conflict copy
	writeFile(t, env.claudeDir, copyName, "old\n")
	writeFile(t, env.claudeDir, "CLAUDE.md", "# x")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if _, err := env.store.Head(ctx, copyName+".age"); err == nil {
		t.Error("Conflict copy was uploaded")
	}

	// One synced by an older version is neither pulled nor deleted from remote
	encrypted, _ := env.syncer.encryptor.Encrypt([]byte("stale\n"))
	if err := env.store.Upload(ctx, "projects/p/s.jsonl.conflict.20260101-000000.age", encrypted); err != nil {
		t.Fatalf("Upload to mock failed: %v", err)
	}
	env.syncer.state.Files["projects/p/s.jsonl.conflict.20260101-000000"] = &FileState{Path: "projects/p/s.jsonl.conflict.20260101-000000"}
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Downloaded) != 0 {
		t.Errorf("Expected no downloads, got %v", result.Downloaded)
	}
	writeFile(t, env.claudeDir, "CLAUDE.md", "# y")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if _, err := env.store.Head(ctx, "projects/p/s.jsonl.conflict.20260101-000000.age"); err != nil {
		t.Error("Remote conflict copy was deleted by push")
	}
}

// The desktop app can drop a delete note locally; push must keep it remote so
// other devices still learn the chat was deleted.
func TestPushKeepsDesktopDeleteNotes(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const note = "projects/p/abc.desktop-released.json"

	writeFile(t, env.claudeDir, note, `{"reason":"delete"}`)
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if err := os.Remove(filepath.Join(env.claudeDir, note)); err != nil {
		t.Fatal(err)
	}
	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if len(result.Deleted) != 0 {
		t.Errorf("push deleted %v", result.Deleted)
	}
	if _, err := env.store.Head(ctx, note+".age"); err != nil {
		t.Error("delete note was removed from remote")
	}
}

// A chat deleted in the desktop app must not come back on pull; push removes
// it from remote. Other deleted files are still restored by pull.
func TestPullLeavesDeletedChatDeleted(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const chat = "projects/p/abc.jsonl"
	const title = "projects/p/abc/custom-title.json"
	const other = "projects/p/notes.md"

	writeFile(t, env.claudeDir, chat, `{"type":"user"}`+"\n")
	writeFile(t, env.claudeDir, title, `{}`)
	writeFile(t, env.claudeDir, other, "x")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	for _, p := range []string{chat, title, other} {
		if err := os.Remove(filepath.Join(env.claudeDir, p)); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, env.claudeDir, "projects/p/abc.desktop-released.json", `{"reason":"delete"}`)

	entries, err := env.syncer.Diff(ctx)
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	want := map[string]string{chat: DiffChatDeleted, title: DiffChatDeleted, other: DiffLocalDeleted}
	for _, e := range entries {
		if w, ok := want[e.Path]; ok && e.Status != w {
			t.Errorf("diff %s = %s, want %s", e.Path, e.Status, w)
		}
	}

	if _, err := env.syncer.Pull(ctx); err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	for _, p := range []string{chat, title} {
		if _, err := os.Stat(filepath.Join(env.claudeDir, p)); err == nil {
			t.Errorf("pull restored deleted chat file %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(env.claudeDir, other)); err != nil {
		t.Errorf("pull should still restore other deleted files: %v", err)
	}

	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if _, err := env.store.Head(ctx, chat+".age"); err == nil {
		t.Error("push left the deleted chat in remote")
	}
}

// When another device deletes a chat, pull removes this device's copy too,
// except files changed here since the last sync.
func TestPullRemovesChatDeletedElsewhere(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const chat = "projects/p/abc.jsonl"
	const sub = "projects/p/abc/subagents/a.jsonl"
	const edited = "projects/p/abc/custom-title.json"
	const note = "projects/p/abc.desktop-released.json"

	writeFile(t, env.claudeDir, chat, `{"type":"user"}`+"\n")
	writeFile(t, env.claudeDir, sub, "{}\n")
	writeFile(t, env.claudeDir, edited, `{}`)
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	writeFile(t, env.claudeDir, edited, `{"title":"renamed here"}`)

	// The other device deletes the chat and pushes its delete note
	encrypted, _ := env.syncer.encryptor.Encrypt([]byte(`{"reason":"delete"}`))
	if err := env.store.Upload(ctx, env.syncer.remoteKey(note), encrypted); err != nil {
		t.Fatal(err)
	}

	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Deleted) != 2 {
		t.Errorf("Deleted = %v, want the transcript and subagent file", result.Deleted)
	}
	for _, p := range []string{chat, sub} {
		if _, err := os.Stat(filepath.Join(env.claudeDir, p)); err == nil {
			t.Errorf("pull kept %s of a deleted chat", p)
		}
	}
	if _, err := os.Stat(filepath.Join(env.claudeDir, "projects/p/abc/subagents")); err == nil {
		t.Error("empty folder of deleted chat left behind")
	}
	if got := readFile(t, env.claudeDir, edited); got != `{"title":"renamed here"}` {
		t.Errorf("file changed on this device was removed or altered: %q", got)
	}
}

// diff names chats by title, reading a deleted chat's name from its remote copy.
func TestDiffNamesDeletedChatsFromRemote(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const id = "0b5e4c1a-1111-4222-8333-944455556666"
	chat := "projects/p/" + id + ".jsonl"

	writeFile(t, env.claudeDir, chat, `{"type":"user","message":{"content":"Plan the dragon fight"}}`+"\n")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if err := os.Remove(filepath.Join(env.claudeDir, chat)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, env.claudeDir, "projects/p/"+id+".desktop-released.json", `{"reason":"delete"}`)

	entries, err := env.syncer.Diff(ctx)
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	named := 0
	for _, e := range entries {
		if _, got, ok := ChatID(e.Path); ok && got == id {
			if e.Title != "Plan the dragon fight" {
				t.Errorf("%s: Title = %q", e.Path, e.Title)
			}
			named++
		}
	}
	if named != 2 {
		t.Errorf("expected the transcript and its note to be named, got %d entries", named)
	}
}

func TestDiffPrefersRenamedChatTitle(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const id = "1c2d3e4f-1111-4222-8333-944455556666"

	writeFile(t, env.claudeDir, "projects/p/"+id+".jsonl", `{"type":"user","message":{"content":"first message"}}`+"\n")
	writeFile(t, env.claudeDir, "projects/p/"+id+"/custom-title.json", `{"customTitle":"Renamed chat"}`)
	entries, err := env.syncer.Diff(ctx)
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	for _, e := range entries {
		if _, got, ok := ChatID(e.Path); ok && got == id && e.Title != "Renamed chat" {
			t.Errorf("%s: Title = %q, want the renamed title", e.Path, e.Title)
		}
	}
}

// A project folder with a lowercase drive letter is the same Windows folder as
// the uppercase spelling: push must not upload it twice or delete its remote copy.
func TestWindowsLowercaseDriveFolderSyncsAsOne(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows folders ignore case")
	}
	env := setupTestEnv(t)
	ctx := context.Background()
	env.syncer.paths, _ = NewPathMapper(`C:\Users\Alice`, nil)
	const lower = "projects/c--Users-Alice-proj/a.jsonl"
	const canonical = "projects/C--Users-Alice-proj/a.jsonl"

	writeFile(t, env.claudeDir, lower, `{"type":"user"}`+"\n")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if _, err := env.store.Head(ctx, env.syncer.remoteKey(canonical)); err != nil {
		t.Fatalf("not uploaded under the home token: %v", err)
	}

	// A sync record written before the fix holds the lowercase spelling
	env.syncer.state.Files[lower] = env.syncer.state.Files[canonical]
	delete(env.syncer.state.Files, canonical)
	env.syncer.state.CanonicalizePaths(env.syncer.paths.CanonicalRelPath)

	if _, err := env.syncer.Pull(ctx); err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	entries, err := env.syncer.Diff(ctx)
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	for _, e := range entries {
		if e.Status != DiffSynced {
			t.Errorf("diff %s = %s, want synced", e.Path, e.Status)
		}
	}
	result, err := env.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	if len(result.Uploaded)+len(result.Deleted) != 0 {
		t.Errorf("second push uploaded %v, deleted %v", result.Uploaded, result.Deleted)
	}
}

// A transcript changed on both sides is a conflict only when each side has
// messages the other lacks; a newer cost-state line alone never counts.
func TestDiffShowsExcludedFilesPushWillDelete(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	writeFile(t, env.claudeDir, "plugins/cachey/a.json", "{}")
	writeFile(t, env.claudeDir, "CLAUDE.md", "hi")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}
	env.syncer.cfg.Exclude = []string{"plugins/cachey/**"}

	statusOf := func() string {
		entries, err := env.syncer.Diff(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Path == "plugins/cachey/a.json" {
				return e.Status
			}
		}
		return ""
	}
	if got := statusOf(); got != DiffExcluded {
		t.Fatalf("before push: status = %q, want %q", got, DiffExcluded)
	}
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(); got != "" {
		t.Errorf("after push: status = %q, want it gone", got)
	}
}

func TestPullConflictOnlyWhenTranscriptsDiverge(t *testing.T) {
	const (
		m1   = `{"type":"user","uuid":"u1","message":{"content":"hi"}}` + "\n"
		m2   = `{"type":"assistant","uuid":"u2","message":{"content":"hello"}}` + "\n"
		m3   = `{"type":"user","uuid":"u3","message":{"content":"local only"}}` + "\n"
		m4   = `{"type":"user","uuid":"u4","message":{"content":"remote only"}}` + "\n"
		cost = `{"type":"cost-state","totalDuration":%d}` + "\n"
		mp   = `{"official":{"repo":"a/b","lastUpdated":"%s"}%s}`
	)
	cases := []struct {
		name, local, remote string
		wantDiff            string
		wantConflict        bool
		wantLocal           string // file content after pull
		path                string // default: a chat transcript
	}{
		{"only cost-state differs", m1 + m2 + fmt.Sprintf(cost, 2), m1 + m2 + fmt.Sprintf(cost, 3), DiffLocalChanged, false, m1 + m2 + fmt.Sprintf(cost, 2), ""},
		{"local ahead", m1 + m2 + m3, m1 + m2, DiffLocalChanged, false, m1 + m2 + m3, ""},
		{"remote ahead", m1 + m2 + fmt.Sprintf(cost, 2), m1 + m2 + m4, DiffRemoteChanged, false, m1 + m2 + m4, ""},
		{"diverged", m1 + m2 + m3, m1 + m2 + m4, DiffBothChanged, true, m1 + m2 + m3, ""},
		{"local only adds a last-prompt line", m1 + `{"type":"last-prompt","lastPrompt":"hi"}` + "\n", m1 + m2 + m4, DiffRemoteChanged, false, m1 + m2 + m4, ""},
		{"local only adds data-flow and bridge lines", m1 + `{"type":"data-flow-records","records":[]}` + "\n" + `{"type":"bridge-session","lastSequenceNum":1}` + "\n", m1 + m2 + m4, DiffRemoteChanged, false, m1 + m2 + m4, ""},
		{"marketplaces only lastUpdated differs", fmt.Sprintf(mp, "1", ""), fmt.Sprintf(mp, "2", ""), DiffRemoteChanged, false, fmt.Sprintf(mp, "2", ""), knownMarketplacesPath},
		{"marketplaces really differ", fmt.Sprintf(mp, "1", `,"mine":{}`), fmt.Sprintf(mp, "2", `,"theirs":{}`), DiffBothChanged, true, fmt.Sprintf(mp, "1", `,"mine":{}`), knownMarketplacesPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			ctx := context.Background()
			chat := "projects/p/abc.jsonl"
			if tc.path != "" {
				chat = tc.path
			}

			writeFile(t, env.claudeDir, chat, m1)
			if _, err := env.syncer.Push(ctx); err != nil {
				t.Fatalf("Push failed: %v", err)
			}
			writeFile(t, env.claudeDir, chat, tc.local)
			encrypted, _ := env.syncer.encryptor.Encrypt([]byte(tc.remote))
			if err := env.store.Upload(ctx, env.syncer.remoteKey(chat), encrypted); err != nil {
				t.Fatal(err)
			}

			entries, err := env.syncer.Diff(ctx)
			if err != nil {
				t.Fatalf("Diff failed: %v", err)
			}
			for _, e := range entries {
				if e.Path == chat && e.Status != tc.wantDiff {
					t.Errorf("diff = %s, want %s", e.Status, tc.wantDiff)
				}
			}

			result, err := env.syncer.Pull(ctx)
			if err != nil {
				t.Fatalf("Pull failed: %v", err)
			}
			if got := len(result.Conflicts) > 0; got != tc.wantConflict {
				t.Errorf("conflict = %v, want %v", got, tc.wantConflict)
			}
			if got := readFile(t, env.claudeDir, chat); got != tc.wantLocal {
				t.Errorf("local after pull = %q, want %q", got, tc.wantLocal)
			}
			copies, _ := filepath.Glob(filepath.Join(env.claudeDir, filepath.FromSlash(chat)+".conflict.*"))
			if (len(copies) > 0) != tc.wantConflict {
				t.Errorf("conflict copies = %v", copies)
			}
		})
	}
}

// Claude Code moves a chat's files to the worktree's project folder when the
// chat enters a worktree. Pull must not put the old copy back, even after
// another device uploaded it again, or the desktop app opens that copy instead
// of the moved one. If the remote copy has a message the moved one lacks, pull
// still restores it, so nothing is lost.
func TestPullLeavesMovedChatMoved(t *testing.T) {
	const (
		id    = "f972a2c9-feaf-4a19-87d4-b0575c8d9e52"
		old   = "projects/repo/" + id + ".jsonl"
		side  = "projects/repo/" + id + "/subagents/agent-a.jsonl"
		moved = "projects/repo-wt/" + id + ".jsonl"
		m1    = `{"type":"user","uuid":"u1","message":{"content":"hi"}}` + "\n"
		m2    = `{"type":"user","uuid":"u2","message":{"content":"in the worktree"}}` + "\n"
		m3    = `{"type":"user","uuid":"u3","message":{"content":"on the other device"}}` + "\n"
		cost  = `{"type":"cost-state","totalDuration":5}` + "\n"
	)
	cases := []struct {
		name, remote string
		wantRestored bool
	}{
		{"moved copy holds the remote one", m1 + cost, false},
		{"remote has a message the moved copy lacks", m1 + m3, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			ctx := context.Background()

			writeFile(t, env.claudeDir, old, m1)
			writeFile(t, env.claudeDir, side, "agent")
			if _, err := env.syncer.Push(ctx); err != nil {
				t.Fatalf("Push failed: %v", err)
			}
			// The chat enters a worktree and goes on in the moved copy
			for _, p := range []string{old, side} {
				if err := os.Remove(filepath.Join(env.claudeDir, filepath.FromSlash(p))); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, env.claudeDir, moved, m1+m2)
			// Another device uploads its copy of the old file again
			encrypted, _ := env.syncer.encryptor.Encrypt([]byte(tc.remote))
			if err := env.store.Upload(ctx, env.syncer.remoteKey(old), encrypted); err != nil {
				t.Fatal(err)
			}

			preview, err := env.syncer.PreviewPull(ctx)
			if err != nil {
				t.Fatalf("PreviewPull failed: %v", err)
			}
			listed := map[string]bool{}
			for _, fp := range preview.WouldDownload {
				listed[fp.Path] = true
			}
			if _, err := env.syncer.Pull(ctx); err != nil {
				t.Fatalf("Pull failed: %v", err)
			}
			for _, p := range []string{old, side} {
				_, err := os.Stat(filepath.Join(env.claudeDir, filepath.FromSlash(p)))
				if restored := err == nil; restored != tc.wantRestored {
					t.Errorf("%s restored = %v, want %v", p, restored, tc.wantRestored)
				}
				if listed[p] != tc.wantRestored {
					t.Errorf("preview lists %s = %v, want %v", p, listed[p], tc.wantRestored)
				}
			}
			if got := readFile(t, env.claudeDir, moved); got != m1+m2 {
				t.Errorf("moved copy changed: %q", got)
			}

			if tc.wantRestored {
				return
			}
			if _, err := env.syncer.Push(ctx); err != nil {
				t.Fatalf("Push failed: %v", err)
			}
			if _, err := env.store.Head(ctx, env.syncer.remoteKey(old)); err == nil {
				t.Error("push left the old copy in remote")
			}
			if _, err := env.store.Head(ctx, env.syncer.remoteKey(moved)); err != nil {
				t.Errorf("push did not upload the moved copy: %v", err)
			}
		})
	}
}
