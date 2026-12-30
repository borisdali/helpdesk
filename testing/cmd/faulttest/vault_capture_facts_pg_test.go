package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The real readers (psql, the real facts query) against a real PostgreSQL: the stubs elsewhere prove the comparison, this proves that
// what is read from a server is what is compared, and that a server compared with itself is the same on every fact. It runs when
// HELPDESK_TEST_PG_ADMIN_DSN names a server that may be queried (the disposable one on 15434); a skip is a failure under
// HELPDESK_REQUIRE_INFRA.
func TestCloneFacts_RealReadersOnPostgreSQL(t *testing.T) {
	dsn := os.Getenv("HELPDESK_TEST_PG_ADMIN_DSN")
	if _, err := exec.LookPath("psql"); err != nil || dsn == "" {
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatal("the real readers need psql and HELPDESK_TEST_PG_ADMIN_DSN, and HELPDESK_REQUIRE_INFRA is set")
		}
		t.Skip("needs psql and HELPDESK_TEST_PG_ADMIN_DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	facts, err := readCloneFacts(ctx, dsn)
	if err != nil {
		t.Fatalf("the real facts reader: %v", err)
	}
	if facts.ServerMajor < 12 || facts.Settings["shared_buffers"] == "" {
		t.Errorf("facts = %+v", facts)
	}
	id, err := readCloneSystemID(ctx, dsn)
	if err != nil || strings.TrimSpace(id) == "" {
		t.Errorf("the system id: %q %v", id, err)
	}
	again, err := readCloneFacts(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	c := compareFacts(facts, again)
	if !c.MajorSame || len(c.differing()) != 0 {
		t.Errorf("a server compared with itself differs: %+v", c.differing())
	}
	// The connection string is never part of what comes back, whatever the server says.
	if _, err := readCloneFacts(ctx, "host=127.0.0.1 port=1 user=nobody password=hunter2 connect_timeout=2"); err == nil {
		t.Error("a connection to nothing was read")
	} else if m := scrub(err, "host=127.0.0.1 port=1 user=nobody password=hunter2 connect_timeout=2"); strings.Contains(m, "hunter2") {
		t.Errorf("the password is in the error: %s", m)
	}
}
