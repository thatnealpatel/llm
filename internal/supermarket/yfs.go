package supermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const yfsMaxFileBytes int64 = 8 << 30

var (
	errYFSConflict = errors.New("YFS namespace conflict")
	errYFSCursor   = errors.New("unusable YFS cursor")
	errYFSSize     = errors.New("YFS file size mismatch or limit exceeded")
	errYFSRestore  = errors.New("YFS index is missing with existing objects; restore the store from backup")
)

type yfsAuthority struct {
	policy  atomic.Pointer[yfsPolicy]
	db      *sql.DB
	objects *os.Root
	mu      sync.Mutex
	epoch   string
}

type yfsEntry struct {
	Seq     int64  `json:"seq"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mode    uint32 `json:"mode"`
	Deleted bool   `json:"deleted"`
}

type yfsPage struct {
	Cursor  string     `json:"cursor"`
	Head    string     `json:"head"`
	More    bool       `json:"more"`
	Entries []yfsEntry `json:"entries"`
}

// SQLite publishes changes to replicas.
// Old revision bytes are pruned after
// seven days; audit rows and tombstones
// are retained unless the path is mapped.
const yfsSchema = `
CREATE TABLE IF NOT EXISTS metadata (id INTEGER PRIMARY KEY CHECK (id=1), epoch TEXT NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS changes (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 path TEXT NOT NULL,
 object TEXT NOT NULL,
 size INTEGER NOT NULL,
 mode INTEGER NOT NULL,
 deleted INTEGER NOT NULL,
 host TEXT NOT NULL,
 accepted INTEGER NOT NULL,
 pruned INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX IF NOT EXISTS changes_path_seq ON changes(path,seq);
CREATE INDEX IF NOT EXISTS changes_unpruned ON changes(seq) WHERE object<>'' AND pruned=0;
CREATE TABLE IF NOT EXISTS current (path TEXT PRIMARY KEY, seq INTEGER NOT NULL REFERENCES changes(seq)) STRICT;
`

// openYFS imports eligible unmanaged files from ~/.yfs/0 only when creating
// the epoch. The seed is immutable and is never replayed on restart. An
// optional ~/.yfs/gerrit maps one seed-relative path to a project per line,
// separated by a tab. Missing or empty seed and map are OK. Manual map edits
// apply on the next successful append or restart without changing the epoch.
// A successful append drops unmanaged rows and objects for newly published
// mappings. Interrupted conversions can leave unused rows and objects. Back up
// objects and SQLite state together; provision disk for current objects, seven
// days of recovery after overwrite or deletion, and unreferenced objects left
// by interrupted publications. Audit rows are retained indefinitely outside
// mapped paths. Pruned revisions return 404; restoring old content means
// uploading it as a new change.
func openYFS(ctx context.Context, policy *yfsPolicy) (_ *yfsAuthority, err error) {
	a := new(yfsAuthority)
	a.policy.Store(policy)
	defer func() {
		if err != nil {
			err = errors.Join(err, a.close())
		}
	}()
	if err := os.MkdirAll(policy.directory, 0o700); err != nil {
		return nil, err
	}
	index := filepath.Join(policy.directory, "index.sqlite")
	objectDir := filepath.Join(policy.directory, "objects")
	if _, err := os.Stat(index); errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(objectDir); err == nil {
			return nil, errYFSRestore
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	// Only trusted code can name files in this directory. Clients supply virtual
	// paths stored in SQL, never filesystem paths or object names.
	dsn := (&url.URL{Scheme: "file", Path: index}).String() + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)"
	a.db, err = sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	a.db.SetMaxOpenConns(1)
	if _, err := a.db.ExecContext(ctx, yfsSchema); err != nil {
		return nil, err
	}
	// The objects directory is evidence of a prior
	// store when the index is missing; create it only
	// after the index.
	if err := os.MkdirAll(objectDir, 0o700); err != nil {
		return nil, err
	}
	a.objects, err = os.OpenRoot(objectDir)
	if err != nil {
		return nil, err
	}
	err = a.db.QueryRowContext(ctx, "SELECT epoch FROM metadata WHERE id=1").Scan(&a.epoch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := a.initialize(ctx); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	return a, nil
}

// Remove bytes before rows so their references remain until removal
// completes. The caller holds mu.
func (a *yfsAuthority) dropMapping(ctx context.Context, name string) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT object FROM changes WHERE (path=? OR (path>=? AND path<?)) AND object<>''", name, name+"/", name+"0")
	if err != nil {
		return err
	}
	var objects []string
	for rows.Next() {
		var object string
		if err := rows.Scan(&object); err != nil {
			rows.Close()
			return err
		}
		objects = append(objects, object)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, object := range objects {
		if err := a.objects.Remove(object); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if len(objects) > 0 {
		dir, err := a.objects.Open(".")
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM current WHERE path=? OR (path>=? AND path<?)", name, name+"/", name+"0"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM changes WHERE path=? OR (path>=? AND path<?)", name, name+"/", name+"0"); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *yfsAuthority) close() error {
	var errs []error
	if a.db != nil {
		errs = append(errs, a.db.Close())
	}
	if a.objects != nil {
		errs = append(errs, a.objects.Close())
	}
	return errors.Join(errs...)
}

func (a *yfsAuthority) initialize(ctx context.Context) (err error) {
	objects, err := os.ReadDir(a.objects.Name())
	if err != nil {
		return err
	}
	// Without an epoch, no import has been published.
	for _, object := range objects {
		if err := a.objects.Remove(object.Name()); err != nil {
			return err
		}
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var staged []string
	defer func() {
		for _, object := range staged {
			err = errors.Join(err, a.objects.Remove(object))
		}
	}()
	policy := a.policy.Load()
	seed := filepath.Join(policy.directory, "0")
	err = filepath.WalkDir(seed, func(name string, d fs.DirEntry, err error) error {
		if name == seed {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(seed, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if !policy.allows(rel, false) {
				return filepath.SkipDir
			}
			for managed := range policy.managed {
				if rel == managed || strings.HasPrefix(rel, managed+"/") {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !d.Type().IsRegular() || !policy.allows(rel, true) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		object, stageErr := a.stage(f, info.Size())
		if object != "" {
			staged = append(staged, object)
		}
		if err := errors.Join(stageErr, f.Close()); err != nil {
			return err
		}
		mode := uint32(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		_, err = a.record(ctx, tx, yfsEntry{
			Path: rel,
			Size: info.Size(),
			Mode: mode,
		}, object, "seed")
		return err
	})
	if err != nil {
		return err
	}
	a.epoch = uuid.NewString()
	if _, err := tx.ExecContext(ctx, "INSERT INTO metadata VALUES (1, ?)", a.epoch); err != nil {
		return err
	}
	// As in accept, a commit error may still
	// have published object references.
	staged = nil
	return tx.Commit()
}

// Streaming is outside the publication lock. Admission order is not acceptance
// order: the server serializes publication after staging.
func (a *yfsAuthority) stage(r io.Reader, size int64) (_ string, err error) {
	if size < 0 || size > yfsMaxFileBytes {
		return "", errYFSSize
	}
	id := uuid.NewString()
	f, err := a.objects.OpenFile(id, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			a.objects.Remove(id)
		}
	}()
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", errYFSSize
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	dir, err := a.objects.Open(".")
	if err != nil {
		return "", err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return "", err
	}
	return id, nil
}

func (a *yfsAuthority) record(ctx context.Context, tx *sql.Tx, entry yfsEntry, object, host string) (int64, error) {
	result, err := tx.ExecContext(ctx, "INSERT INTO changes(path,object,size,mode,deleted,host,accepted) VALUES (?,?,?,?,?,?,?)", entry.Path, object, entry.Size, entry.Mode, entry.Deleted, host, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if entry.Deleted {
		_, err = tx.ExecContext(ctx, "DELETE FROM current WHERE path=?", entry.Path)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO current VALUES (?,?) ON CONFLICT(path) DO UPDATE SET seq=excluded.seq", entry.Path, seq)
	}
	return seq, err
}

// accept takes ownership of the staged object, even on rejection.
func (a *yfsAuthority) accept(ctx context.Context, entry yfsEntry, object, host string) (_ int64, err error) {
	discard := object
	defer func() {
		if discard != "" {
			err = errors.Join(err, a.objects.Remove(discard))
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.policy.Load().allows(entry.Path, true) {
		return 0, fs.ErrPermission
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if !entry.Deleted {
		if err := yfsCheckShape(ctx, tx, entry.Path); err != nil {
			return 0, err
		}
	}
	seq, err := a.record(ctx, tx, entry, object, host)
	if err != nil {
		return 0, err
	}
	// Keep the object even on a commit
	// error: it may be referenced.
	discard = ""
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

func yfsCheckShape(ctx context.Context, tx *sql.Tx, name string) error {
	// Directories are implicit in the published namespace.
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM current WHERE path=?", parent).Scan(&exists)
		if err == nil {
			return errYFSConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM current WHERE path>=? AND path<? LIMIT 1", name+"/", name+"0").Scan(&exists)
	if err == nil {
		return errYFSConflict
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (a *yfsAuthority) cursor(seq int64) string { return fmt.Sprintf("%s:%d", a.epoch, seq) }

func (a *yfsAuthority) discover(ctx context.Context, after *int64, limit int) (*yfsPage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var head int64
	// Mapping conversion can remove the highest row without retiring its cursor.
	if err := a.db.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='changes'),0)").Scan(&head); err != nil {
		return nil, err
	}
	page := &yfsPage{
		Cursor:  a.cursor(head),
		Head:    a.cursor(head),
		Entries: make([]yfsEntry, 0),
	}
	var (
		rows *sql.Rows
		err  error
	)
	if after == nil {
		rows, err = a.db.QueryContext(ctx, "SELECT c.seq,c.path,c.size,c.mode,c.deleted FROM current n JOIN changes c ON c.seq=n.seq ORDER BY c.path")
	} else {
		if *after < 0 || *after > head {
			return nil, errYFSCursor
		}
		page.Cursor = a.cursor(*after)
		rows, err = a.db.QueryContext(ctx, "SELECT c.seq,c.path,c.size,c.mode,c.deleted FROM changes c WHERE c.seq>? AND NOT EXISTS (SELECT 1 FROM changes newer WHERE newer.path=c.path AND newer.seq>c.seq) ORDER BY c.seq LIMIT ?", *after, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	policy := a.policy.Load()
	count := 0
	for rows.Next() {
		count++
		var entry yfsEntry
		if err := rows.Scan(&entry.Seq, &entry.Path, &entry.Size, &entry.Mode, &entry.Deleted); err != nil {
			return nil, err
		}
		// A change outside the current scope
		// still advances replay.
		if after != nil {
			page.Cursor = a.cursor(entry.Seq)
		}
		if policy.allows(entry.Path, false) {
			page.Entries = append(page.Entries, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Exhausting surviving changes also consumes any deleted suffix.
	if after != nil && count < limit {
		page.Cursor = page.Head
	}
	page.More = page.Cursor != page.Head
	return page, nil
}

func (a *yfsAuthority) openFile(ctx context.Context, name string, seq int64) (*os.File, yfsEntry, error) {
	var (
		object string
		entry  yfsEntry
	)
	err := a.db.QueryRowContext(ctx, "SELECT seq,path,size,mode,deleted,object FROM changes WHERE seq=? AND path=? AND deleted=0", seq, name).Scan(&entry.Seq, &entry.Path, &entry.Size, &entry.Mode, &entry.Deleted, &object)
	if err != nil {
		return nil, entry, err
	}
	f, err := a.objects.Open(object)
	return f, entry, err
}

func (a *yfsAuthority) pruneLoop(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := a.prune(ctx); err != nil && ctx.Err() == nil {
				logger.Error("prune YFS history", "err", err)
			}
			timer.Reset(24 * time.Hour)
		}
	}
}

// prune shares the publication lock so a current
// object cannot be removed. Each revision has its own
// UUID object; staged uploads are not in changes yet.
// Recovery starts at supersession, not acceptance of
// the old bytes. Audit rows and tombstones remain even
// after byte removal.
func (a *yfsAuthority) prune(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := a.db.QueryContext(ctx, `SELECT c.seq,c.object FROM changes c
		WHERE c.object<>'' AND c.pruned=0
		AND EXISTS (SELECT 1 FROM changes n WHERE n.path=c.path AND n.seq>c.seq AND n.accepted<?)`, time.Now().Add(-7*24*time.Hour).Unix())
	if err != nil {
		return err
	}
	type revision struct {
		seq    int64
		object string
	}
	var revisions []revision
	for rows.Next() {
		var r revision
		if err := rows.Scan(&r.seq, &r.object); err != nil {
			rows.Close()
			return err
		}
		revisions = append(revisions, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range revisions {
		if err := a.objects.Remove(r.object); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Mark only after removal. A missing object is also complete, including when
		// a previous sweep removed it but failed to persist this marker.
		if _, err := a.db.ExecContext(ctx, "UPDATE changes SET pruned=1 WHERE seq=?", r.seq); err != nil {
			return err
		}
	}
	return nil
}
