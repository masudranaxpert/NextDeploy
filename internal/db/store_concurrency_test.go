package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestSQLiteReadWritePoolSeparationAndConcurrency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "conc.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open file db: %v", err)
	}
	defer st.Close()

	if st.ro == nil || st.ro == st.db {
		t.Fatalf("expected dedicated read-only pool for file-backed SQLite")
	}

	ctx := context.Background()
	if _, err := st.reader().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES('bad', 'x')`); err == nil {
		t.Fatalf("expected query_only reader pool to reject writes")
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// Writer goroutine performing serial writes
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			if err := st.SetSetting(ctx, "conc_key", fmt.Sprintf("v%d", i)); err != nil {
				errCh <- fmt.Errorf("write %d: %w", i, err)
				return
			}
		}
	}()

	// 8 concurrent reader goroutines reading simultaneously
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := st.ListApps(ctx); err != nil {
					errCh <- fmt.Errorf("reader %d ListApps: %w", id, err)
					return
				}
				_ = st.GetSetting(ctx, "conc_key")
				if _, err := st.GetAllSettings(ctx); err != nil {
					errCh <- fmt.Errorf("reader %d GetAllSettings: %w", id, err)
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestMemorySQLiteSharesReadWriteHandle(t *testing.T) {
	for _, dsn := range []string{":memory:", "file:memdb_test_share?mode=memory&cache=shared"} {
		st, err := Open(dsn)
		if err != nil {
			t.Fatalf("Open(%q): %v", dsn, err)
		}
		if st.ro != st.db {
			_ = st.Close()
			t.Fatalf("expected in-memory dsn %q to share handle", dsn)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close(%q): %v", dsn, err)
		}
	}
}
