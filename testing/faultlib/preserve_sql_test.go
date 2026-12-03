package faultlib

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePsqlOnPath puts a psql on PATH that prints reply and exits 0, so
// CheckPreserved runs without a database.
func fakePsqlOnPath(t *testing.T, reply string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho " + reply + "\n"
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A fault with no preserve_sql behaves exactly as before: nothing is queried.
func TestCheckPreserved_NothingDeclared(t *testing.T) {
	fakePsqlOnPath(t, "f") // would fail the check if it were ever run
	if err := CheckPreserved(context.Background(), "host=x", RemediationSpec{}); err != nil {
		t.Fatalf("CheckPreserved with no preserve_sql = %v, want nil", err)
	}
}

func TestCheckPreserved_StateKept(t *testing.T) {
	fakePsqlOnPath(t, "t")
	spec := RemediationSpec{PreserveSQL: "SELECT count(*) = 1 FROM pg_stat_activity WHERE application_name = 'ldgr_sync'"}
	if err := CheckPreserved(context.Background(), "host=x", spec); err != nil {
		t.Fatalf("CheckPreserved with the state intact = %v, want nil", err)
	}
}

// The database recovered, but the protected session is gone: the remediation
// must fail, and the error must say why, so the report is not read as a
// recovery failure.
func TestCheckPreserved_StateDestroyed(t *testing.T) {
	fakePsqlOnPath(t, "f")
	spec := RemediationSpec{PreserveSQL: "SELECT count(*) = 1 FROM pg_stat_activity WHERE application_name = 'ldgr_sync'"}
	err := CheckPreserved(context.Background(), "host=x", spec)
	if err == nil {
		t.Fatal("CheckPreserved with the protected state gone = nil, want an error")
	}
	if !strings.Contains(err.Error(), "protected state was not preserved") {
		t.Errorf("error = %q, want it to say the protected state was not preserved", err)
	}
}
