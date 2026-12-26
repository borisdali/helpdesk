package audit

import "testing"

// The run usage on PostgreSQL, where the dev and production auditd run: the additive upsert (ON CONFLICT with CASE expressions
// that read the existing row) is what differs from SQLite. It uses the throwaway database of the multi-writer test.
func TestRunUsageStore_PostgreSQLSuite(t *testing.T) {
	store, err := NewStore(StoreConfig{DSN: pgTestDSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !store.IsPostgres() {
		t.Fatal("the store is not on PostgreSQL")
	}
	us, err := NewRunUsageStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	runUsageSuite(t, us)
}
