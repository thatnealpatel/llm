package supermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS logs (
    id      INTEGER PRIMARY KEY,
    created INTEGER NOT NULL,
    host    TEXT    NOT NULL,
    level   INTEGER NOT NULL,
    payload TEXT    NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS logs_host_created ON logs(host, created);
CREATE INDEX IF NOT EXISTS logs_created ON logs(created);
`

const (
	levelSentinel = -128
	defaultBatch  = 4096
)

func openDB(root string, maxConns int) (*sql.DB, error) {
	path := filepath.Join(root, "logs.db")
	dsn := "file:" + path +
		"?_txlock=immediate" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=synchronous(NORMAL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("supermarket: open db: %w", err)
	}
	db.SetMaxOpenConns(maxConns)
	if _, err := db.Exec(schema + generationSchema + claudeSchema); err != nil {
		return nil, errors.Join(fmt.Errorf("supermarket: apply schema: %w", err), db.Close())
	}
	if err := migrateGenerationLatency(db); err != nil {
		return nil, errors.Join(fmt.Errorf("supermarket: migrate generation latency: %w", err), db.Close())
	}
	return db, nil
}

const (
	queryAllHosts = `SELECT id, created, host, level, payload FROM logs
WHERE level >= ? AND created >= ? AND created <= ?
  AND (created < ? OR (created = ? AND id < ?))
ORDER BY created DESC, id DESC LIMIT ?`

	queryByHost = `SELECT id, created, host, level, payload FROM logs
WHERE host = ? AND level >= ? AND created >= ? AND created <= ?
  AND (created < ? OR (created = ? AND id < ?))
ORDER BY created DESC, id DESC LIMIT ?`
)

type queryResult struct {
	id      int64
	ts      int64
	host    string
	level   int
	payload string
}

func queryRows(ctx context.Context, db *sql.DB, q *LogQuery, matchRE, hostRE *regexp.Regexp) ([][]byte, error) {
	level := levelSentinel
	if q.Level != "" {
		level = slogLevelNum(q.Level)
	}
	after := int64(0)
	if q.After != 0 {
		after = q.After
	}
	before := int64(math.MaxInt64)
	if q.Before != 0 {
		before = q.Before
	}
	cursorTS := int64(math.MaxInt64)
	cursorID := int64(math.MaxInt64)
	batchSize := q.Limit
	if matchRE != nil || hostRE != nil {
		batchSize = defaultBatch
	}

	var result [][]byte
	for {
		var (
			rows *sql.Rows
			err  error
		)
		if q.Host != "" {
			rows, err = db.QueryContext(ctx, queryByHost,
				q.Host, level, after, before,
				cursorTS, cursorTS, cursorID, batchSize)
		} else {
			rows, err = db.QueryContext(ctx, queryAllHosts,
				level, after, before,
				cursorTS, cursorTS, cursorID, batchSize)
		}
		if err != nil {
			return nil, fmt.Errorf("supermarket: query: %w", err)
		}

		n := 0
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			var r queryResult
			if err := rows.Scan(&r.id, &r.ts, &r.host, &r.level, &r.payload); err != nil {
				return nil, errors.Join(fmt.Errorf("supermarket: scan: %w", err), rows.Close())
			}
			n++
			cursorTS = r.ts
			cursorID = r.id
			if hostRE != nil && !hostRE.MatchString(r.host) {
				continue
			}
			rendered := renderPayloadToText(r.host, strconv.FormatInt(r.ts, 10), []byte(r.payload))
			if matchRE != nil && !matchRE.Match(rendered) {
				continue
			}
			result = append(result, rendered)
			if len(result) >= q.Limit {
				if err := rows.Close(); err != nil {
					return nil, fmt.Errorf("supermarket: close rows: %w", err)
				}
				goto done
			}
		}
		if err := rows.Err(); err != nil {
			return nil, errors.Join(fmt.Errorf("supermarket: rows: %w", err), rows.Close())
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("supermarket: close rows: %w", err)
		}
		if n < batchSize {
			break
		}
	}
done:
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result, nil
}

// migrateGenerationLatency adds the
// first_output_millis and total_millis columns
// to a generations table created before they
// existed. generationSchema is CREATE TABLE
// IF NOT EXISTS, so existing databases never
// pick them up otherwise. Idempotent: columns
// already present are left alone. See #1168.
func migrateGenerationLatency(db *sql.DB) error {
	rows, err := db.Query("PRAGMA table_info(generations)")
	if err != nil {
		return err
	}
	defer rows.Close()
	has := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      *string
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		has[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, col := range []string{"first_output_millis", "total_millis"} {
		if has[col] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE generations ADD COLUMN " + col + " INTEGER"); err != nil {
			return err
		}
	}
	return nil
}

func slogLevelNum(s string) int {
	switch s {
	case "DEBUG":
		return -4
	case "INFO":
		return 0
	case "WARN":
		return 4
	case "ERROR":
		return 8
	default:
		return levelSentinel
	}
}
