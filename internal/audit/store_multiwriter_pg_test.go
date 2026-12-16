package audit

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// pgTestDSN returns the DSN of a new, empty PostgreSQL database that is dropped when the test
// ends. It needs HELPDESK_TEST_PG_ADMIN_DSN, an account that may create databases on a server
// that can be thrown away (the test project's postgres-auditd on 15434 is one; the dev audit
// database on 15440 is NOT: it holds history). Without it the test is skipped.
//
//	HELPDESK_TEST_PG_ADMIN_DSN="postgres://postgres:auditdtestpass@localhost:15434/postgres?sslmode=disable" \
//	    go test ./internal/audit/ -run PostgreSQL
func pgTestDSN(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("HELPDESK_TEST_PG_ADMIN_DSN")
	if admin == "" {
		// HELPDESK_REQUIRE_INFRA is how the rest of the suite says "a skip is a failure here": the
		// writers test is the one that shows the chain lock holds, and a run that skipped it said nothing.
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN is not set and HELPDESK_REQUIRE_INFRA is: the multi-writer test must run on a real PostgreSQL")
		}
		t.Skip("HELPDESK_TEST_PG_ADMIN_DSN is not set: no PostgreSQL to create a throwaway database on")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("HELPDESK_TEST_PG_ADMIN_DSN: %v", err)
	}
	if strings.Contains(u.Host, ":15440") {
		t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN points at the dev audit database (15440), which holds history: use a disposable server")
	}
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatalf("PostgreSQL not reachable and HELPDESK_REQUIRE_INFRA is set: %v", err)
		}
		t.Skipf("PostgreSQL not reachable: %v", err)
	}
	name := "audit_mw_" + strings.ReplaceAll(uuid.New().String()[:12], "-", "")
	if _, err := db.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		db.Close()
		t.Fatalf("create throwaway database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
		db.Close()
	})
	u.Path = "/" + name
	return u.String()
}

func TestStore_ManyWritersOnOnePostgreSQLDatabaseKeepOneChain(t *testing.T) {
	dsn := pgTestDSN(t)
	var stores []*Store
	for i := 0; i < 4; i++ {
		s, err := NewStore(StoreConfig{DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	total := writeConcurrently(t, stores, 60)

	status, err := stores[0].VerifyIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.TotalEvents != total {
		t.Fatalf("recorded %d events, the database holds %d", total, status.TotalEvents)
	}
	if !status.Valid {
		t.Fatalf("four writers on one PostgreSQL database forked the chain: %s", status.Error)
	}
}

func TestStore_PostgreSQLWriterThatStartedEarlierChainsToWhatIsThereNow(t *testing.T) {
	dsn := pgTestDSN(t)
	old, err := NewStore(StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	fresh, err := NewStore(StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()

	ctx := context.Background()
	for i, s := range []*Store{old, fresh, old, fresh, old} {
		if err := s.Record(ctx, &Event{EventID: fmt.Sprintf("evt_%d", i), EventType: EventTypeToolExecution, Session: Session{ID: "s"}}); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := old.VerifyIntegrity(ctx); !status.Valid || status.TotalEvents != 5 {
		t.Errorf("alternating writers: valid=%v events=%d: %s", status.Valid, status.TotalEvents, status.Error)
	}
}
