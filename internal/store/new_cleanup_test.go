package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type failingInitConnector struct {
	execs    atomic.Int64
	closes   atomic.Int64
	failAt   int64
	execErr  error
	closeErr error
}

func (c *failingInitConnector) Connect(context.Context) (driver.Conn, error) {
	return &failingInitConn{c}, nil
}

func (c *failingInitConnector) Driver() driver.Driver { return failingInitDriver{c} }

type failingInitDriver struct{ connector *failingInitConnector }

func (d failingInitDriver) Open(string) (driver.Conn, error) {
	return &failingInitConn{d.connector}, nil
}

type failingInitConn struct{ connector *failingInitConnector }

func (c *failingInitConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}

func (c *failingInitConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}

func (c *failingInitConn) Close() error {
	c.connector.closes.Add(1)
	return c.connector.closeErr
}

func (c *failingInitConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if c.connector.execs.Add(1) == c.connector.failAt {
		return nil, c.connector.execErr
	}
	return driver.RowsAffected(0), nil
}

func TestNewClosesDBOnPragmaAndConnectionPrimingFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stage      string
		failAt     int64
		maxConns   int
		wantCloses int64
		closeError bool
	}{
		{"pragma", "pragma", 1, 1, 1, false},
		{"prime", "prime benchmark sqlite connections", 11, 2, 2, false},
		{"close error", "pragma", 1, 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execErr := errors.New("injected initialization failure")
			closeErr := errors.New("injected close failure")
			connector := &failingInitConnector{failAt: tc.failAt, execErr: execErr}
			if tc.closeError {
				connector.closeErr = closeErr
			}
			originalOpen := openDB
			t.Cleanup(func() { openDB = originalOpen })
			openDB = func(string, string) (*sql.DB, error) {
				return sql.OpenDB(connector), nil
			}
			cfg := FallbackConfig(t.TempDir())
			cfg.MaxOpenConns = tc.maxConns
			cfg.NoJobWorker = true
			_, err := New(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.stage) || !errors.Is(err, execErr) {
				t.Fatalf("expected %s failure, got %v", tc.stage, err)
			}
			if got := connector.closes.Load(); got != tc.wantCloses {
				t.Errorf("closed %d connections, want %d", got, tc.wantCloses)
			}
			if tc.closeError && !errors.Is(err, closeErr) {
				t.Errorf("missing close error: %v", err)
			}
		})
	}
}

func TestNewClosesDBOnInitializationFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		stage  string
	}{
		{"migration", `CREATE TABLE user_prompts (id INTEGER PRIMARY KEY, session_id TEXT, content TEXT, created_at TEXT)`, "migration"},
		{"journal repair", `CREATE TABLE sync_enrolled_projects (other TEXT)`, "repair enrolled sync journal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seed, err := sql.Open("sqlite", filepath.Join(dir, "ohara.db"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := seed.Exec(tc.schema); err != nil {
				seed.Close()
				t.Fatal(err)
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			originalOpen := openDB
			t.Cleanup(func() { openDB = originalOpen })
			var opened *sql.DB
			openDB = func(driver, path string) (*sql.DB, error) {
				var err error
				opened, err = originalOpen(driver, path)
				if opened != nil {
					t.Cleanup(func() { _ = opened.Close() })
				}
				return opened, err
			}
			cfg := FallbackConfig(dir)
			cfg.NoJobWorker = true
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), tc.stage) {
				t.Fatalf("expected %s failure, got %v", tc.stage, err)
			}
			if opened == nil {
				t.Fatal("database was not opened")
			}
			if err := opened.Ping(); err == nil {
				t.Fatal("database remained open after initialization failed")
			}
		})
	}
}
