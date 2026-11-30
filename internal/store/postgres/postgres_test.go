package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/ethan-adams/loupe/internal/store"
	"github.com/ethan-adams/loupe/internal/store/storetest"
	"github.com/jackc/pgx/v5"
)

// The Postgres tests need a real database. Set LOUPE_TEST_DATABASE_URL (CI
// does; locally `make db-up` then `make test-db`). Each test gets its own
// schema, so tests never see each other's runs and leave nothing behind.
func TestStoreConformance(t *testing.T) {
	dsn := os.Getenv("LOUPE_TEST_DATABASE_URL")
	if dsn == "" && os.Getenv("CI") != "" {
		t.Fatal("LOUPE_TEST_DATABASE_URL must be set in CI so the Postgres store is tested")
	}
	if dsn == "" {
		t.Skip("LOUPE_TEST_DATABASE_URL not set; skipping Postgres store tests")
	}
	storetest.Run(t, storetest.Harness{
		New:   func(t *testing.T) store.Store { return openIsolated(t, dsn) },
		Lease: 400 * time.Millisecond,
		Advance: func(_ *testing.T, d time.Duration) {
			time.Sleep(d)
		},
	})
}

func openIsolated(t *testing.T, dsn string) *Store {
	t.Helper()
	ctx := context.Background()

	var b [6]byte
	_, _ = rand.Read(b[:])
	schemaName := "loupe_test_" + hex.EncodeToString(b[:])

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE")
		_ = admin.Close(context.Background())
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schemaName)
	u.RawQuery = q.Encode()

	st, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}
