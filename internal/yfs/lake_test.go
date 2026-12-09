package yfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"golang.org/x/sys/unix"
)

func TestWorkspaceLakeSharesPackagesAndCleansCache(t *testing.T) {
	home, projection, workspace := lakeFixture(t)
	packages := filepath.Join(projection, ".lake", "packages")
	if err := os.MkdirAll(packages, 0o700); err != nil {
		t.Fatalf("create projection packages: %v", err)
	}
	manifest := filepath.Join(packages, "keep")
	if err := os.WriteFile(manifest, []byte("package data"), 0o600); err != nil {
		t.Fatalf("write projection package: %v", err)
	}
	dir := filepath.Join(workspace, "subdir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("create workspace subdirectory: %v", err)
	}
	if err := PrepareWorkspaceLake(t.Context(), home, dir); err != nil {
		t.Fatalf("prepare workspace Lake: %v", err)
	}
	lake := filepath.Join(workspace, ".lake")
	if got, err := os.Readlink(filepath.Join(lake, "packages")); err != nil || got != packages {
		t.Errorf("workspace packages link = %q, %v, want %q, nil", got, err, packages)
	}
	if _, err := os.Stat(filepath.Join(lake, "lockfile")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace lockfile stat error = %v, want %v", err, os.ErrNotExist)
	}
	lock := holdProjectionLakeLock(t, projection)
	defer lock.Close()
	if err := CleanupWorkspaceLake(home, dir); err != nil {
		t.Fatalf("clean workspace Lake: %v", err)
	}
	if _, err := os.Lstat(lake); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace .lake stat error = %v, want %v", err, os.ErrNotExist)
	}
	if got, err := os.ReadFile(manifest); err != nil || string(got) != "package data" {
		t.Errorf("projection package = %q, %v, want %q, nil", got, err, "package data")
	}
}

func lakeFixture(t *testing.T) (home, projection, workspace string) {
	t.Helper()
	home = t.TempDir()
	projection = filepath.Join(home, "p", "lean")
	workspace = filepath.Join(home, ".yah", "jj", "01953ee0-8b8a-77de-9419-f32ead4603c1", "workspaces", "leanxyz")
	backing := filepath.Join(workspaceStore(home, projection), ".jj", "repo")
	for _, dir := range []string{projection, filepath.Join(workspace, ".jj"), backing} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create fixture directory %q: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, ".jj", "repo"), []byte(backing), 0o600); err != nil {
		t.Fatalf("write workspace repo pointer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projection, "lakefile.toml"), []byte("name = 'lean'\n"), 0o600); err != nil {
		t.Fatalf("write lakefile: %v", err)
	}
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	defer d.close()
	if err := d.save(&state{
		Policy: policy{Projects: map[string]string{"p/lean": "project/lean"}},
		Files:  map[string]record{},
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	return home, projection, workspace
}

func holdProjectionLakeLock(t *testing.T, projection string) *os.File {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(projection, ".lake", "lockfile"), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open projection lockfile: %v", err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		t.Fatalf("acquire projection lock: %v", err)
	}
	return lock
}

func TestWorkspaceLakeColdProjection(t *testing.T) {
	home, projection, workspace := lakeFixture(t)
	if err := PrepareWorkspaceLake(t.Context(), home, workspace); err != nil {
		t.Fatalf("prepare workspace Lake from cold projection: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workspace, ".lake")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace .lake stat error = %v, want %v", err, os.ErrNotExist)
	}
	if _, err := os.Stat(filepath.Join(projection, ".lake", "lockfile")); err != nil {
		t.Errorf("projection lockfile stat error = %v, want nil", err)
	}
}

func TestWorkspaceLakeWaitCancelsAndExistingCacheSkipsLock(t *testing.T) {
	home, projection, workspace := lakeFixture(t)
	if err := PrepareWorkspaceLake(t.Context(), home, workspace); err != nil {
		t.Fatal(err)
	}
	lock := holdProjectionLakeLock(t, projection)
	defer lock.Close()
	cache := filepath.Join(workspace, ".lake")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- PrepareWorkspaceLake(ctx, home, workspace) }()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("preparation returned while projection lock was held: %v", err)
		default:
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("preparation error after cancellation = %v, want %v", err, context.Canceled)
		}
	})
	if _, err := os.Lstat(cache); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace .lake stat error = %v, want %v after cancelled preparation", err, os.ErrNotExist)
	}
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatalf("create existing workspace cache: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancel()
	if err := PrepareWorkspaceLake(ctx, home, workspace); err != nil {
		t.Errorf("prepare existing cache while projection is locked = %v, want nil", err)
	}
}
