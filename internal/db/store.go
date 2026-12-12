package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
	ro *sql.DB
}

func isMemorySQLite(path string) bool {
	return path == ":memory:" || strings.Contains(path, "mode=memory")
}

func appendSQLitePragmas(dsn, pragmas string) string {
	if strings.Contains(dsn, "?") {
		return dsn + "&" + pragmas
	}
	return dsn + "?" + pragmas
}

func Open(path string) (*Store, error) {
	rwPragmas := "_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=mmap_size(67108864)" +
		"&_pragma=cache_size(-32000)" +
		"&_pragma=busy_timeout(10000)"
	d, err := sql.Open("sqlite", appendSQLitePragmas(path, rwPragmas))
	if err != nil {
		return nil, err
	}
	// Serialize SQLite writes on a single connection in WAL mode to avoid SQLITE_BUSY under concurrent deploys/syncs.
	d.SetMaxOpenConns(1)
	d.SetMaxIdleConns(1)
	s := &Store{db: d, ro: d}
	if err := s.migrate(); err != nil {
		_ = d.Close()
		return nil, err
	}
	if !isMemorySQLite(path) {
		roPragmas := "_pragma=foreign_keys(1)" +
			"&_pragma=query_only(1)" +
			"&_pragma=temp_store(MEMORY)" +
			"&_pragma=mmap_size(67108864)" +
			"&_pragma=cache_size(-32000)" +
			"&_pragma=busy_timeout(10000)"
		ro, err := sql.Open("sqlite", appendSQLitePragmas(path, roPragmas))
		if err != nil {
			_ = d.Close()
			return nil, err
		}
		ro.SetMaxOpenConns(4)
		ro.SetMaxIdleConns(4)
		if err := ro.Ping(); err != nil {
			_ = ro.Close()
			_ = d.Close()
			return nil, err
		}
		s.ro = ro
	}
	return s, nil
}

func (s *Store) reader() *sql.DB {
	if s.ro != nil {
		return s.ro
	}
	return s.db
}

func (s *Store) Close() error {
	var errRO error
	if s.ro != nil && s.ro != s.db {
		errRO = s.ro.Close()
	}
	errRW := s.db.Close()
	return errors.Join(errRO, errRW)
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) ExecRaw(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	return s.db.ExecContext(ctx, query, args...)
}
