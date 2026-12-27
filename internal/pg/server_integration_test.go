//go:build integration

package pg

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func startServer(t *testing.T, ctx context.Context) *Server {
	t.Helper()
	s, err := Start(ctx, "17")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return s
}

func countRows(t *testing.T, s *Server, db, table string) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, s.DSN(db))
	if err != nil {
		t.Fatalf("connect to %s: %v", db, err)
	}
	defer conn.Close(ctx)
	var n int
	query := "SELECT count(*) FROM " + pgx.Identifier{table}.Sanitize()
	if err := conn.QueryRow(ctx, query).Scan(&n); err != nil {
		t.Fatalf("count rows of %s in %s: %v", table, db, err)
	}
	return n
}

func containers(t *testing.T, filter string) string {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", filter).Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestPsqlVariables(t *testing.T) {
	ctx := context.Background()
	s := startServer(t, ctx)

	err := s.Psql(ctx, "postgres", "CREATE TABLE t AS SELECT generate_series(1, :rows) g;", map[string]string{"rows": "5"})
	if err != nil {
		t.Fatalf("Psql: %v", err)
	}

	if n := countRows(t, s, "postgres", "t"); n != 5 {
		t.Errorf("rows = %d, want 5", n)
	}
}

func TestPsqlStopsOnError(t *testing.T) {
	ctx := context.Background()
	s := startServer(t, ctx)

	err := s.Psql(ctx, "postgres", "SELECT 1; SELECT nope; CREATE TABLE after_error ();", nil)
	if err == nil {
		t.Fatal("Psql succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("error = %q, want it to mention nope", err)
	}
	if err := s.Psql(ctx, "postgres", "SELECT * FROM after_error;", nil); err == nil {
		t.Error("the statement after the failing one was executed")
	}
}

func TestTemplateCopy(t *testing.T) {
	ctx := context.Background()
	s := startServer(t, ctx)
	// Names that only work when they are quoted.
	const template, copied = "Base Template", `copy-"1"`

	if err := s.CreateDB(ctx, template, ""); err != nil {
		t.Fatalf("CreateDB template: %v", err)
	}
	if err := s.Psql(ctx, template, "CREATE TABLE t AS SELECT generate_series(1, 3) g;", nil); err != nil {
		t.Fatalf("Psql: %v", err)
	}
	if err := s.CreateDB(ctx, copied, template); err != nil {
		t.Fatalf("CreateDB copy: %v", err)
	}
	if n := countRows(t, s, copied, "t"); n != 3 {
		t.Errorf("rows in the copy = %d, want 3", n)
	}

	// An open connection must not keep the copy from being dropped.
	conn, err := pgx.Connect(ctx, s.DSN(copied))
	if err != nil {
		t.Fatalf("connect to the copy: %v", err)
	}
	defer conn.Close(ctx)
	if err := s.DropDB(ctx, copied); err != nil {
		t.Fatalf("DropDB: %v", err)
	}
	if n := countRows(t, s, template, "t"); n != 3 {
		t.Errorf("rows in the template after the drop = %d, want 3", n)
	}
}

func TestStopAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := startServer(t, ctx)
	if containers(t, "id="+s.container) == "" {
		t.Fatal("the container is not listed while the server runs")
	}

	cancel()
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if left := containers(t, "id="+s.container); left != "" {
		t.Errorf("container %s is still there after Stop", left)
	}
	if err := s.Stop(); err != nil {
		t.Errorf("second Stop: %v", err)
	}
}

func TestStartCancelledRemovesContainer(t *testing.T) {
	const filter = "label=migcheck=1"
	before := containers(t, filter)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel as soon as the container exists, while Start still waits for Postgres.
	seen := make(chan bool, 1)
	go func() {
		defer cancel()
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", filter).Output()
			if err == nil && strings.TrimSpace(string(out)) != before {
				seen <- true
				return
			}
		}
		seen <- false
	}()

	s, err := Start(ctx, "17")
	if err == nil {
		s.Stop()
		t.Fatal("Start succeeded, want it to be cancelled")
	}
	if !<-seen {
		t.Fatalf("no container appeared; Start: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if after := containers(t, filter); after != before {
		t.Errorf("containers after Start = %q, want %q", after, before)
	}
}

func TestStartUnknownImage(t *testing.T) {
	s, err := Start(context.Background(), "0.0.0-missing")
	if err == nil {
		s.Stop()
		t.Fatal("Start succeeded, want an error")
	}
	if errors.Is(err, ErrDockerUnavailable) {
		t.Errorf("error = %v, want Docker's own error", err)
	}
	if !strings.Contains(err.Error(), "0.0.0-missing") {
		t.Errorf("error = %q, want it to name the image", err)
	}
}
