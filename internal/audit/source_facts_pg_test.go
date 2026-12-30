package audit

import (
	"context"
	"testing"
	"time"
)

// The facts query on a real PostgreSQL: it is the one query that reads both a source and a clone, so it must run on the server
// itself (not only parse a canned answer), return what it names and nothing else, and its result must survive the incident store.
func TestSourceFacts_PostgreSQL(t *testing.T) {
	store, err := NewStore(StoreConfig{DSN: pgTestDSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !store.IsPostgres() {
		t.Fatal("the store is not on PostgreSQL")
	}
	var out string
	if err := store.DB().QueryRow(SourceFactsSQL()).Scan(&out); err != nil {
		t.Fatalf("the facts query failed on PostgreSQL: %v", err)
	}
	f, err := ParseSourceFacts(out, time.Now())
	if err != nil {
		t.Fatalf("its answer does not parse: %v\n%s", err, out)
	}
	if f.ServerMajor < 12 || f.DatabaseBytes <= 0 {
		t.Errorf("facts = %+v", f)
	}
	for _, name := range []string{"shared_buffers", "max_connections", "wal_level", "block_size"} {
		if f.Settings[name] == "" {
			t.Errorf("setting %s was not read: %v", name, f.Settings)
		}
	}
	for name := range f.Settings {
		found := false
		for _, a := range FactSettings {
			found = found || a == name
		}
		if !found {
			t.Errorf("a setting outside the allowlist came back: %s", name)
		}
	}

	is, err := NewIncidentStore(store.DB(), true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inc := &Incident{TraceID: "tr_pgfacts_" + time.Now().Format("150405.000"), EntryRunID: "plr_pgfacts_" + time.Now().Format("150405.000")}
	if err := is.Create(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := is.Update(ctx, inc.IncidentID, IncidentUpdate{SourceFacts: f}); err != nil {
		t.Fatal(err)
	}
	got, err := is.GetByTraceID(ctx, inc.TraceID)
	if err != nil || got.SourceFacts == nil || got.SourceFacts.ServerVersion != f.ServerVersion || got.SourceFacts.Settings["shared_buffers"] != f.Settings["shared_buffers"] {
		t.Errorf("round trip on PostgreSQL: %+v %v", got, err)
	}
}
