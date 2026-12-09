// Package supermarket stores fleet logs and debug archives, serves the YFS
// authority, proxies Gerrit, and handles dataset retrieval.
package supermarket

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"patel.codes/llm/internal/security"
)

var (
	ErrDebugTooLarge = errors.New("supermarket: debug archive exceeds limit")
	ErrInvalidDebug  = errors.New("supermarket: invalid debug corpus")
	ErrDebugConflict = errors.New("supermarket: debug corpus does not advance stored evidence")
	ErrIngestShard   = errors.New("supermarket: ingest spool shard")
	ErrInvalidHost   = errors.New("supermarket: invalid host")
	ErrInvalidRecord = errors.New("supermarket: invalid canonical JSON record")
	ErrStoreClosed   = errors.New("supermarket: store closed")
)

const (
	defaultSpoolDir = "/tmp/supermarket"
	shardRecords    = 100
)

type appendHandle struct {
	mu     sync.Mutex
	file   *os.File
	path   string
	count  int
	sealed bool
}

type canonicalRecord struct {
	ts      int64
	level   int
	payload []byte
}

// Store manages log ingestion into
// SQLite and debug archives under a root
// directory (typically `~/.supermarket`).
type Store struct {
	root                       string
	spoolDir                   string
	feedback                   *feedbackLog
	writer                     *sql.DB
	reader                     *sql.DB
	lifetimeStartMillis        int64
	claudeCostCorrectionMicros int64
	active                     atomic.Pointer[appendHandle]
	rotateMu                   sync.Mutex
	debugMu                    sync.Mutex
	debugCurrent               map[string]debugDeposit
	debugSeq                   uint64
	close                      sync.Once
	closeErr                   error
}

func NewStore(ctx context.Context, root string) (*Store, error) {
	return newStore(ctx, root, defaultSpoolDir)
}

func newStore(ctx context.Context, root, spoolDir string) (*Store, error) {
	for _, dir := range []string{root, spoolDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("supermarket: create private directory: %w", err)
		}
	}
	correction, err := readClaudeCostCorrection(filepath.Join(root, "claude-pre-otel-usd"))
	if err != nil {
		return nil, fmt.Errorf("supermarket: read Claude cost correction: %w", err)
	}
	writer, err := openDB(root, 1)
	if err != nil {
		return nil, err
	}
	reader, err := openDB(root, 4)
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	if _, err := writer.ExecContext(ctx, `INSERT OR IGNORE INTO generation_metadata (singleton, lifetime_start_millis) VALUES (1, ?)`, time.Now().UnixMilli()); err != nil {
		return nil, errors.Join(fmt.Errorf("supermarket: initialize generation lifetime: %w", err), writer.Close(), reader.Close())
	}
	var lifetimeStartMillis int64
	if err := reader.QueryRowContext(ctx, `SELECT lifetime_start_millis FROM generation_metadata WHERE singleton = 1`).Scan(&lifetimeStartMillis); err != nil {
		return nil, errors.Join(fmt.Errorf("supermarket: read generation lifetime: %w", err), writer.Close(), reader.Close())
	}
	s := &Store{
		root:                       root,
		spoolDir:                   spoolDir,
		writer:                     writer,
		reader:                     reader,
		lifetimeStartMillis:        lifetimeStartMillis,
		claudeCostCorrectionMicros: correction,
	}
	if err := s.openDeposits(); err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	if err := s.ingestLeftovers(ctx); err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	s.feedback, err = openFeedbackLog(root)
	if err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	h, err := createAppendHandle(spoolDir)
	if err != nil {
		return nil, errors.Join(err, s.feedback.close(), writer.Close(), reader.Close())
	}
	s.active.Store(h)
	return s, nil
}

func createAppendHandle(dir string) (*appendHandle, error) {
	f, err := os.CreateTemp(dir, ".shard-*.incomplete")
	if err != nil {
		return nil, fmt.Errorf("supermarket: create spool shard: %w", err)
	}
	incomplete := f.Name()
	path := strings.TrimSuffix(incomplete, ".incomplete") + ".spool"
	if err := os.Rename(incomplete, path); err != nil {
		return nil, errors.Join(fmt.Errorf("supermarket: publish spool shard: %w", err), f.Close(), os.Remove(incomplete))
	}
	return &appendHandle{file: f, path: path}, nil
}

// AppendLog validates and appends canonical JSONL records
// to the active spool.
func (s *Store) AppendLog(host string, data []byte) error {
	if !security.HostnameRE.MatchString(host) {
		return fmt.Errorf("%w: %q", ErrInvalidHost, host)
	}
	records, err := parseCanonicalJSONL(data)
	if err != nil {
		return err
	}
	for _, record := range records {
		if err := s.appendRecord(host, record.payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) appendRecord(host string, payload []byte) error {
	for {
		h := s.active.Load()
		if h == nil {
			return ErrStoreClosed
		}
		h.mu.Lock()
		if h.sealed {
			h.mu.Unlock()
			continue
		}
		line := make([]byte, 0, len(host)+len(payload)+2)
		line = append(line, host...)
		line = append(line, '\t')
		line = append(line, payload...)
		line = append(line, '\n')
		_, err := h.file.Write(line)
		if err != nil {
			h.mu.Unlock()
			return fmt.Errorf("supermarket: append spool shard: %w", err)
		}
		h.count++
		full := h.count == shardRecords
		if full {
			h.sealed = true
		}
		h.mu.Unlock()
		if !full {
			return nil
		}
		return s.rotate(h)
	}
}

func (s *Store) rotate(old *appendHandle) error {
	s.rotateMu.Lock()
	defer s.rotateMu.Unlock()
	if s.active.Load() != old {
		return nil
	}
	fresh, err := createAppendHandle(s.spoolDir)
	if err != nil {
		panic(err)
	}
	s.active.Store(fresh)
	if err := closeHandle(old); err != nil {
		return err
	}
	return s.ingestShard(context.Background(), old.path)
}

func closeHandle(h *appendHandle) error {
	_, err := sealHandle(h)
	return err
}

func sealHandle(h *appendHandle) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sealed = true
	if h.file == nil {
		return h.count, nil
	}
	err := h.file.Close()
	h.file = nil
	return h.count, err
}

func parseCanonicalJSONL(data []byte) ([]canonicalRecord, error) {
	if len(data) == 0 {
		return nil, nil
	}
	data = bytes.TrimSuffix(data, []byte{'\n'})
	if len(data) == 0 {
		return nil, nil
	}
	lines := bytes.Split(data, []byte{'\n'})
	records := make([]canonicalRecord, 0, len(lines))
	for _, line := range lines {
		record, err := parseCanonicalRecord(line)
		if err != nil {
			return nil, err
		}
		record.payload = bytes.Clone(line)
		records = append(records, record)
	}
	return records, nil
}

func parseCanonicalRecord(payload []byte) (canonicalRecord, error) {
	// slog.JSONHandler permits repeated attribute names. Keep that contract for
	// log records, including last-value-wins extraction of metadata.
	if len(payload) < 2 || payload[0] != '{' || payload[len(payload)-1] != '}' || !jsontext.Value(payload).IsValid(jsontext.AllowDuplicateNames(true)) {
		return canonicalRecord{}, ErrInvalidRecord
	}
	compact := jsontext.Value(bytes.Clone(payload))
	if err := compact.Compact(); err != nil || !bytes.Equal(compact, payload) {
		return canonicalRecord{}, ErrInvalidRecord
	}
	var fields struct {
		Time  string `json:"time"`
		Level string `json:"level"`
	}
	if err := json.Unmarshal(payload, &fields, jsontext.AllowDuplicateNames(true)); err != nil {
		return canonicalRecord{}, ErrInvalidRecord
	}
	tm, err := time.Parse(time.RFC3339Nano, fields.Time)
	if err != nil {
		return canonicalRecord{}, fmt.Errorf("%w: timestamp", ErrInvalidRecord)
	}
	level := levelSentinel
	if fields.Level != "" {
		level = slogLevelNum(strings.ToUpper(fields.Level))
		if level == levelSentinel {
			return canonicalRecord{}, fmt.Errorf("%w: level", ErrInvalidRecord)
		}
	}
	return canonicalRecord{ts: tm.UnixMilli(), level: level}, nil
}

func (s *Store) ingestLeftovers(ctx context.Context) error {
	paths, err := filepath.Glob(filepath.Join(s.spoolDir, "*.spool"))
	if err != nil {
		return fmt.Errorf("supermarket: list spool shards: %w", err)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if err := s.ingestShard(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ingestShard(ctx context.Context, path string) error {
	if err := s.ingestShardFile(ctx, path); err != nil {
		return fmt.Errorf("%w: %w", ErrIngestShard, err)
	}
	return nil
}

func (s *Store) ingestShardFile(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("supermarket: open spool shard: %w", err)
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return errors.Join(fmt.Errorf("supermarket: begin shard transaction: %w", err), f.Close())
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO logs (created, host, level, payload) VALUES (?, ?, ?, ?)")
	if err != nil {
		return errors.Join(fmt.Errorf("supermarket: prepare shard transaction: %w", err), tx.Rollback(), f.Close())
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), security.MaxLogBody+1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		i := bytes.IndexByte(line, '\t')
		if i < 1 {
			err = ErrInvalidRecord
			break
		}
		record, parseErr := parseCanonicalRecord(line[i+1:])
		if parseErr != nil {
			err = parseErr
			break
		}
		if _, execErr := stmt.ExecContext(ctx, record.ts, string(line[:i]), record.level, string(line[i+1:])); execErr != nil {
			err = execErr
			break
		}
	}
	if err == nil {
		err = scanner.Err()
	}
	closeErr := errors.Join(stmt.Close(), f.Close())
	if err != nil {
		return errors.Join(fmt.Errorf("supermarket: ingest spool shard %s: %w", path, err), closeErr, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(fmt.Errorf("supermarket: commit spool shard %s: %w", path, err), closeErr)
	}
	if err := os.Remove(path); err != nil {
		return errors.Join(fmt.Errorf("supermarket: delete spool shard: %w", err), closeErr)
	}
	return closeErr
}

// Query runs a keyset-pagination query against the log database.
func (s *Store) Query(ctx context.Context, q *LogQuery, matchRE, hostRE *regexp.Regexp) ([][]byte, error) {
	return queryRows(ctx, s.reader, q, matchRE, hostRE)
}

// Close commits the active underfilled
// shard before closing SQLite.
func (s *Store) Close() error {
	s.close.Do(func() {
		s.rotateMu.Lock()
		defer s.rotateMu.Unlock()
		s.debugMu.Lock()
		h := s.active.Swap(nil)
		s.debugMu.Unlock()
		if h != nil {
			count, err := sealHandle(h)
			if err != nil {
				s.closeErr = err
			} else if count == 0 {
				s.closeErr = os.Remove(h.path)
			} else {
				s.closeErr = s.ingestShard(context.Background(), h.path)
			}
		}
		s.closeErr = errors.Join(s.closeErr, s.feedback.close(), s.writer.Close(), s.reader.Close())
	})
	return s.closeErr
}

// ParseLevel normalizes level strings to
// match the `level=LEVEL` format used by
// slog text handlers.
func ParseLevel(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	switch s {
	case "DEBUG", "INFO", "WARN", "ERROR":
		return s
	default:
		return ""
	}
}
