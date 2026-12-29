package audit

import "testing"

// The captured-fault store on PostgreSQL, where the dev and production auditd run: the partial unique index (one live capture per
// incident) and the conditional review update are what the database must enforce, and they are the parts that could differ.
func TestCaptureStore_PostgreSQLSuite(t *testing.T) {
	store, err := NewStore(StoreConfig{DSN: pgTestDSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !store.IsPostgres() {
		t.Fatal("the store is not on PostgreSQL")
	}
	cs, err := NewCaptureStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	captureSuite(t, cs)
	criteriaSuite(t, cs)
	staleShapeSuite(t, store)
}
