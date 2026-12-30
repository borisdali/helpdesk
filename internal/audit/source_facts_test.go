package audit

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const factsJSON = `{"server_version_num":"160014","database_bytes":31457280,"settings":{"shared_buffers":"128MB","max_connections":"100","wal_level":"replica","lc_messages":"secret-should-not-be-kept"},"extensions":["plpgsql","pg_stat_statements"]}`

func TestParseSourceFacts_ReadsTheJSONHoweverPsqlFramedIt(t *testing.T) {
	now := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	for name, out := range map[string]string{
		"tuples only": factsJSON + "\n",
		"expanded":    "-[ RECORD 1 ]-----\njson_build_object | " + factsJSON + "\n",
		"aligned":     " json_build_object \n-------------------\n " + factsJSON + "\n(1 row)\n",
	} {
		f, err := ParseSourceFacts(out, now)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if f.ServerVersion != "16.14" || f.ServerMajor != 16 || f.DatabaseBytes != 31457280 || !f.CollectedAt.Equal(now) {
			t.Errorf("%s: facts = %+v", name, f)
		}
		if f.Settings["shared_buffers"] != "128MB" || f.Settings["wal_level"] != "replica" {
			t.Errorf("%s: settings = %v", name, f.Settings)
		}
		if _, kept := f.Settings["lc_messages"]; kept {
			t.Errorf("%s: a setting outside the allowlist was kept: %v", name, f.Settings)
		}
		if strings.Join(f.Extensions, ",") != "pg_stat_statements,plpgsql" {
			t.Errorf("%s: extensions = %v (sorted)", name, f.Extensions)
		}
	}
}

func TestParseSourceFacts_RefusesWhatIsNotTheFacts(t *testing.T) {
	for name, out := range map[string]string{
		"an error from psql":    "psql: error: connection refused",
		"no version":            `{"database_bytes":1}`,
		"a version not numeric": `{"server_version_num":"sixteen"}`,
		"not JSON":              `{server_version_num: 160014}`,
		"empty":                 "",
	} {
		if f, err := ParseSourceFacts(out, time.Now()); err == nil {
			t.Errorf("%s: accepted, got %+v", name, f)
		}
	}
	// A pre-10 style version still reads (90624 is 9.6.24 by the old scheme only in text; the number form gives 9.0624): the major is
	// what a replay must match and it is read from the number.
	if f, err := ParseSourceFacts(`{"server_version_num":"90624"}`, time.Now()); err != nil || f.ServerMajor != 9 {
		t.Errorf("an old server: %+v %v", f, err)
	}
}

func TestSourceFacts_ValidateBoundsAndRefusesACredential(t *testing.T) {
	ok := SourceFacts{ServerVersion: "16.14", ServerMajor: 16, Settings: map[string]string{"shared_buffers": "128MB"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("plain facts: %v", err)
	}
	long := ok
	long.Settings = map[string]string{"shared_buffers": strings.Repeat("9", maxFactValueLen+1)}
	cred := ok
	cred.Settings = map[string]string{"shared_buffers": "postgres://u:hunter2@db/x"}
	unknown := ok
	unknown.Settings = map[string]string{"password_encryption": "scram"}
	many := ok
	many.Extensions = make([]string, maxFactExtensions+1)
	for i := range many.Extensions {
		many.Extensions[i] = "e"
	}
	noVersion := SourceFacts{}
	neg := ok
	neg.DatabaseBytes = -1
	for name, f := range map[string]SourceFacts{"a long value": long, "a credential": cred, "a setting not on the list": unknown,
		"too many extensions": many, "no version": noVersion, "a negative size": neg} {
		if err := f.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestSourceFactsSQL_AsksForExactlyTheAllowlist(t *testing.T) {
	q := SourceFactsSQL()
	for _, n := range FactSettings {
		if !strings.Contains(q, "'"+n+"'") {
			t.Errorf("the query does not ask for %s", n)
		}
	}
	for _, banned := range []string{"password", "primary_conninfo", "data_directory", "pg_authid", "query"} {
		if strings.Contains(strings.ToLower(q), banned) {
			t.Errorf("the query mentions %q", banned)
		}
	}
	for _, n := range FactSettings {
		if strings.Contains(n, "password") || strings.Contains(n, "conninfo") || strings.Contains(n, "directory") || strings.Contains(n, "path") {
			t.Errorf("the allowlist holds %q, which can carry a credential or a path", n)
		}
	}
}

func TestIncidentStore_AnOlderTableWithoutTheFactsColumnIsMigratedAndKeepsItsIncidents(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "old.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s, err := NewIncidentStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.Create(ctx, &Incident{TraceID: "tr_old", EntryRunID: "plr_old", TargetKey: "prod"}); err != nil {
		t.Fatal(err)
	}
	// A fresh table must have the column (the migration made it) before there is anything to drop.
	if _, err := store.DB().Exec(`SELECT source_facts FROM incidents LIMIT 1`); err != nil {
		t.Fatalf("a new incidents table has no source_facts column: %v", err)
	}
	if _, err := store.DB().Exec(`ALTER TABLE incidents DROP COLUMN source_facts`); err != nil {
		t.Skipf("this SQLite cannot drop a column, so an older table cannot be made: %v", err)
	}
	s2, err := NewIncidentStore(store.DB(), false)
	if err != nil {
		t.Fatalf("opening a table without the facts column: %v", err)
	}
	got, err := s2.GetByTraceID(ctx, "tr_old")
	if err != nil || got.TargetKey != "prod" || got.SourceFacts != nil {
		t.Fatalf("the incident in the migrated table: %+v %v", got, err)
	}
	facts := &SourceFacts{ServerVersion: "16.14", ServerMajor: 16}
	if err := s2.Update(ctx, got.IncidentID, IncidentUpdate{SourceFacts: facts}); err != nil {
		t.Errorf("facts on the migrated table: %v", err)
	}
}

func TestIncidentStore_SourceFacts_RoundTrip(t *testing.T) {
	s := newIncidentStore(t)
	ctx := context.Background()
	inc := &Incident{TraceID: "tr_facts", EntryRunID: "plr_facts"}
	if err := s.Create(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetByTraceID(ctx, "tr_facts"); got.SourceFacts != nil {
		t.Errorf("facts on an incident that has none: %+v", got.SourceFacts)
	}
	facts, err := ParseSourceFacts(factsJSON, time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	facts.BundleSHA256 = strings.Repeat("a", 64)
	if err := s.Update(ctx, inc.IncidentID, IncidentUpdate{SourceFacts: facts}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetByTraceID(ctx, "tr_facts")
	if err != nil || got.SourceFacts == nil {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if got.SourceFacts.ServerVersion != "16.14" || got.SourceFacts.Settings["max_connections"] != "100" || got.SourceFacts.BundleSHA256 != facts.BundleSHA256 {
		t.Errorf("facts = %+v", got.SourceFacts)
	}
	// An update of something else leaves the facts as they are.
	st := "resolved"
	if err := s.Update(ctx, inc.IncidentID, IncidentUpdate{Status: &st}); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetByTraceID(ctx, "tr_facts"); again.SourceFacts == nil || again.SourceFacts.ServerVersion != "16.14" {
		t.Errorf("facts lost by an unrelated update: %+v", again.SourceFacts)
	}
	// Facts that fail validation are refused by the store itself, not only by the handler.
	bad := &SourceFacts{ServerVersion: "16.14", ServerMajor: 16, Settings: map[string]string{"shared_buffers": "postgres://u:p@h/d"}}
	if err := s.Update(ctx, inc.IncidentID, IncidentUpdate{SourceFacts: bad}); err == nil {
		t.Error("the store accepted facts with a credential")
	}
}
