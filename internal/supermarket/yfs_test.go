package supermarket

import (
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func yfsHome(t *testing.T) string {
	t.Helper()
	home := yfsPolicyHome(t, "a/managed\tproject\nb/managed\tother-project\nscratch/hidden\tprivate-project\n")
	yfsSeed(t, home, "a/bin", "program", 0o755)
	yfsSeed(t, home, "a/note", "seed", 0o644)
	return home
}

func yfsSeed(t *testing.T, home, name, data string, mode os.FileMode) {
	t.Helper()
	name = filepath.Join(home, ".yfs", "0", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func yfsOpen(t *testing.T, home string) (*yfsAuthority, func() error) {
	t.Helper()
	policy, err := loadYFSPolicy(home)
	if err != nil {
		t.Fatal(err)
	}
	a, err := openYFS(t.Context(), policy)
	if err != nil {
		t.Fatal(err)
	}
	closeA := sync.OnceValue(a.close)
	t.Cleanup(func() {
		if err := closeA(); err != nil {
			t.Error(err)
		}
	})
	return a, closeA
}

func TestYFSBootstrap(t *testing.T) {
	for _, emptySeed := range []bool{false, true} {
		name := "MissingSeed"
		if emptySeed {
			name = "EmptySeed"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if emptySeed {
				if err := os.MkdirAll(filepath.Join(home, ".yfs", "0"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			root := filepath.Join(home, "a")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "note"), []byte("not imported"), 0o600); err != nil {
				t.Fatal(err)
			}
			a, _ := yfsOpen(t, home)
			for _, dir := range []string{filepath.Join(home, ".yfs"), filepath.Join(home, ".yfs", "objects")} {
				info, err := os.Stat(dir)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != 0o700 {
					t.Errorf("%s mode = %o, want 700", dir, got)
				}
			}
			if info, err := os.Stat(filepath.Join(home, ".yfs", "index.sqlite")); err != nil {
				t.Errorf("index.sqlite stat = %v, want nil", err)
			} else if !info.Mode().IsRegular() {
				t.Errorf("index.sqlite mode = %v, want regular file", info.Mode())
			}
			snap, err := a.discover(t.Context(), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			if a.epoch == "" || len(snap.Entries) != 0 || snap.Head != a.cursor(0) {
				t.Errorf("initial snapshot = %+v, want empty snapshot with new epoch", snap)
			}
		})
	}
}

func TestYFSSeedImport(t *testing.T) {
	home := yfsPolicyHome(t, "a/repos/managed\tproject\na/mapped-file\tfile-project\nb\tother-project\n")
	files := []struct {
		name      string
		data      string
		mode      os.FileMode
		published uint32
	}{
		{"a/bin", "", 0o700, 0o755}, {"a/hard", "hardlink", 0o600, 0o644}, {"a/hard2", "hardlink", 0o600, 0o644},
		{"a/note", "", 0o600, 0o644}, {"a/repos/other/readme", "", 0o640, 0o644},
		{"a/s/hidden", "nested seed", 0o600, 0o644}, {"z/empty", "", 0o644, 0o644},
	}
	for _, file := range files {
		yfsSeed(t, home, file.name, file.data, file.mode)
	}
	excluded := []string{
		"a/.git", "a/.jj", "a/.lake", "a/.yah", "a/.yfs",
		"a/repos/managed", "b", "s", "A", "scratch",
	}
	seed := filepath.Join(home, ".yfs", "0")
	for _, dir := range excluded {
		yfsSeed(t, home, dir+"/hidden", "excluded", 0o600)
		name := filepath.Join(seed, dir)
		if err := os.Chmod(name, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(name, 0o700); err != nil {
				t.Error(err)
			}
		})
	}
	yfsSeed(t, home, "a/mapped-file", "excluded", 0o600)
	yfsSeed(t, home, "a/.yfs-upload.swp", "excluded", 0o600)
	if err := os.Remove(filepath.Join(seed, "a/hard2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(seed, "a/hard"), filepath.Join(seed, "a/hard2")); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"a/link": "bin", "c": "a", "a/dirlink": "repos"} {
		if err := os.Symlink(target, filepath.Join(seed, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(seed, "a/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "d"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ := yfsOpen(t, home)
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []yfsEntry
	for i, file := range files {
		want = append(want, yfsEntry{
			Seq:  int64(i + 1),
			Path: file.name,
			Size: int64(len(file.data)),
			Mode: file.published,
		})
		f, entry, err := a.openFile(t.Context(), file.name, int64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(f)
		if err := errors.Join(readErr, f.Close()); err != nil {
			t.Fatal(err)
		}
		if string(data) != file.data || entry.Mode != file.published {
			t.Errorf("imported %s = %q, mode %o; want %q, mode %o", file.name, data, entry.Mode, file.data, file.published)
		}
		info, err := os.Stat(filepath.Join(seed, file.name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != file.mode {
			t.Errorf("seed %s mode = %o, want %o", file.name, info.Mode().Perm(), file.mode)
		}
	}
	if !reflect.DeepEqual(page.Entries, want) {
		t.Errorf("imported snapshot = %+v, want %+v", page.Entries, want)
	}
}

func TestYFSSeedRestart(t *testing.T) {
	home := yfsHome(t)
	a, closeA := yfsOpen(t, home)
	epoch := a.epoch
	object, err := a.stage(strings.NewReader("edited"), 6)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.accept(t.Context(), yfsEntry{
		Path: "a/bin",
		Size: 6,
		Mode: 0o644,
	}, object, "sandbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.accept(t.Context(), yfsEntry{Path: "a/note", Deleted: true}, "", "sandbox"); err != nil {
		t.Fatal(err)
	}
	if err := closeA(); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(home, ".yfs", "0")
	if err := os.Chmod(seed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(seed, 0o700); err != nil {
			t.Error(err)
		}
	})
	a, _ = yfsOpen(t, home)
	if err := os.Chmod(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []yfsEntry{{
		Seq:  3,
		Path: "a/bin",
		Size: 6,
		Mode: 0o644,
	}}
	if a.epoch != epoch || page.Head != a.cursor(4) || !reflect.DeepEqual(page.Entries, want) {
		t.Errorf("restarted snapshot = %+v, epoch %q; want %+v, head 4, epoch %q", page, a.epoch, want, epoch)
	}
	after := int64(2)
	changes, err := a.discover(t.Context(), &after, 10)
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, yfsEntry{
		Seq:     4,
		Path:    "a/note",
		Deleted: true,
	})
	if !reflect.DeepEqual(changes.Entries, want) {
		t.Errorf("restarted changes = %+v, want %+v", changes.Entries, want)
	}
	for _, file := range []struct {
		name, data string
		mode       os.FileMode
	}{
		{"a/bin", "program", 0o755}, {"a/note", "seed", 0o644},
	} {
		name := filepath.Join(home, ".yfs", "0", file.name)
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != file.data || info.Mode().Perm() != file.mode {
			t.Errorf("seed %s = %q, mode %o; want %q, mode %o", file.name, data, info.Mode().Perm(), file.data, file.mode)
		}
	}
	f, _, err := a.openFile(t.Context(), "a/bin", 3)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(f)
	if err := errors.Join(readErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	if string(data) != "edited" {
		t.Errorf("restarted file = %q, want edited", data)
	}
}

func TestYFSMappingConvertsUnmanagedFiles(t *testing.T) {
	home := t.TempDir()
	yfsSeed(t, home, "a/repos/new-other", "sibling", 0o644)
	yfsSeed(t, home, "a/repos/new/file", "accepted before mapping", 0o644)
	yfsSeed(t, home, "a/repos/new/live", "current", 0o644)
	yfsSeed(t, home, "b/manual/file", "manual mapping", 0o644)
	a, _ := yfsOpen(t, home)
	if err := os.WriteFile(a.policy.Load().mapFile, []byte("b/manual\tmanual-project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var head int64
	for _, name := range []string{"a/repos/new", "a/repos/new/file"} {
		seq, err := a.accept(t.Context(), yfsEntry{Path: name, Deleted: true}, "", "sandbox")
		if err != nil {
			t.Fatal(err)
		}
		head = seq
	}
	object, err := a.stage(strings.NewReader("pending upload"), 14)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.appendMapping("a/repos/new\tproject"); err != nil {
		t.Fatal(err)
	}
	before, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := &yfsPage{
		Cursor: a.cursor(head), Head: a.cursor(head),
		Entries: []yfsEntry{{
			Seq:  3,
			Path: "a/repos/new-other",
			Size: 7,
			Mode: 0o644,
		}},
	}
	if !reflect.DeepEqual(before, want) {
		t.Errorf("converted snapshot = %+v, want %+v", before, want)
	}
	for _, table := range []string{"changes", "current"} {
		var count int
		if err := a.db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("%s rows = %d, want 1", table, count)
		}
	}
	// An upload staged before conversion must not republish the
	// mapped file.
	entry := yfsEntry{
		Path: "a/repos/new/file",
		Size: 14,
		Mode: 0o755,
	}
	if _, err := a.accept(t.Context(), entry, object, "sandbox"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("accept staged upload = %v, want permission denied", err)
	}
	remaining, err := os.ReadDir(a.objects.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Errorf("objects after conversion = %v, want one sibling object", remaining)
	}
	cursor := int64(0)
	after, err := a.discover(t.Context(), &cursor, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("replay crossing removed suffix = %+v, want %+v", after, before)
	}
}

func TestYFSMissingIndex(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "WithObjects"
		if empty {
			name = "EmptyObjects"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if !empty {
				home = yfsHome(t)
			}
			a, closeA := yfsOpen(t, home)
			if err := closeA(); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(home, ".yfs", "index.sqlite")
			if err := os.Remove(index); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				got, err := openYFS(t.Context(), a.policy.Load())
				if !errors.Is(err, errYFSRestore) || got != nil {
					t.Errorf("open without index = %v, %v; want nil, %v", got, err, errYFSRestore)
				}
			}
			if _, err := os.Stat(index); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("index after refused open = %v, want %v", err, os.ErrNotExist)
			}
		})
	}
}

func TestYFSUnreadableSeed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file read permissions")
	}
	home := yfsHome(t)
	note := filepath.Join(home, ".yfs", "0", "a", "note")
	if err := os.Chmod(note, 0); err != nil {
		t.Fatal(err)
	}
	policy, err := loadYFSPolicy(home)
	if err != nil {
		t.Fatal(err)
	}
	a, err := openYFS(t.Context(), policy)
	if a != nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("open with unreadable file = %v, %v; want nil, %v", a, err, os.ErrPermission)
	}
	if err := os.Chmod(note, 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ = yfsOpen(t, home)
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 || page.Head != a.cursor(2) {
		t.Errorf("retried import = %+v, want two seed entries", page)
	}
}

func TestYFSSeedAtomic(t *testing.T) {
	home := yfsHome(t)
	policy, err := loadYFSPolicy(home)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(policy.directory, "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), yfsSchema+`
        CREATE TRIGGER refuse BEFORE INSERT ON changes WHEN NEW.path='a/note'
        BEGIN SELECT RAISE(ABORT, 'refused'); END;`); err != nil {
		t.Fatal(err)
	}
	if a, err := openYFS(t.Context(), policy); err == nil || a != nil {
		t.Fatalf("open with failed import = %v, %v; want nil, error", a, err)
	}
	for _, table := range []string{"metadata", "changes", "current"} {
		var count int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("%s rows after failed import = %d, want 0", table, count)
		}
	}
	objects, err := os.ReadDir(filepath.Join(policy.directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 0 {
		t.Errorf("objects after failed import = %v, want empty", objects)
	}
	if _, err := db.ExecContext(t.Context(), "DROP TRIGGER refuse"); err != nil {
		t.Fatal(err)
	}
	// An interrupted import can leave bytes without publishing an epoch.
	leftover := filepath.Join(policy.directory, "objects", "interrupted")
	if err := os.WriteFile(leftover, []byte("partial import"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ := yfsOpen(t, home)
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unpublished object after retry = %v, want %v", err, os.ErrNotExist)
	}
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 || page.Head != a.cursor(2) {
		t.Errorf("retried import = %+v, want two seed entries", page)
	}
}

func TestYFSInterruptionAndBootstrap(t *testing.T) {
	home := yfsHome(t)
	a, closeA := yfsOpen(t, home)
	objects := filepath.Join(a.policy.Load().directory, "objects")
	before, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		reader io.Reader
		size   int64
	}{
		{
			name:   "Truncated",
			reader: strings.NewReader("part"),
			size:   10,
		},
		{
			name:   "Overlong",
			reader: strings.NewReader("long"),
			size:   2,
		},
		{
			name:   "ReaderError",
			reader: io.MultiReader(strings.NewReader("part"), yfsBrokenReader{}),
			size:   10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if object, err := a.stage(tc.reader, tc.size); err == nil || object != "" {
				t.Errorf("interrupted stage = %q, %v", object, err)
			}
		})
	}
	if err := closeA(); err != nil {
		t.Fatal(err)
	}
	a, _ = yfsOpen(t, home)
	snap, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 2 || snap.Cursor != a.cursor(2) {
		t.Errorf("interruption published state: %+v", snap)
	}
	entries, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(entries), len(before); got != want {
		t.Errorf("object count = %d, want %d", got, want)
	}
}

type yfsBrokenReader struct{}

func (yfsBrokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
