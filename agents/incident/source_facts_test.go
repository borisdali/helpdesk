package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"helpdesk/internal/audit"
)

const agentFactsJSON = `{"server_version_num":"160014","database_bytes":31457280,"settings":{"shared_buffers":"128MB","max_connections":"100"},"extensions":["plpgsql"]}`

// recordedPatches is an auditd that keeps what it was sent.
type recordedPatches struct {
	mu     sync.Mutex
	bodies []map[string]json.RawMessage
}

func (p *recordedPatches) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		p.bodies = append(p.bodies, body)
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stubPsql answers the facts query with the facts and every other query with plain text, so the layers are collected.
func stubPsql(t *testing.T, factsOut string, factsErr error) {
	t.Helper()
	orig := runPsql
	t.Cleanup(func() { runPsql = orig })
	runPsql = func(ctx context.Context, connStr, query string) (string, error) {
		if strings.Contains(query, "server_version_num") {
			return factsOut, factsErr
		}
		return "some output\n", nil
	}
}

func TestCreateIncidentBundle_RecordsTheSourceFactsWithTheBundlesDigest(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	stubPsql(t, "-[ RECORD 1 ]\njson | "+agentFactsJSON+"\n", nil)
	p := &recordedPatches{}
	t.Setenv("HELPDESK_AUDIT_URL", p.server(t).URL)

	res, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{IncidentID: "inc_f1", ConnectionString: "host=x dbname=y"})
	if err != nil {
		t.Fatal(err)
	}
	var facts *audit.SourceFacts
	for _, b := range p.bodies {
		if raw, ok := b["source_facts"]; ok {
			facts = &audit.SourceFacts{}
			if err := json.Unmarshal(raw, facts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if facts == nil {
		t.Fatalf("no source_facts was patched: %v", p.bodies)
	}
	data, err := os.ReadFile(res.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if facts.ServerVersion != "16.14" || facts.Settings["shared_buffers"] != "128MB" || facts.BundleSHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("facts = %+v, want the version, the settings and the digest of %s", facts, res.BundlePath)
	}
}

func TestCreateIncidentBundle_FactsThatCannotBeReadAreSaidAndTheBundleIsStillMade(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	stubPsql(t, "", fmt.Errorf("psql: connection refused"))
	p := &recordedPatches{}
	t.Setenv("HELPDESK_AUDIT_URL", p.server(t).URL)

	res, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{IncidentID: "inc_f2", ConnectionString: "host=x dbname=y"})
	if err != nil {
		t.Fatalf("a facts failure must not fail the bundle: %v", err)
	}
	if res.BundlePath == "" || !strings.Contains(strings.Join(res.Errors, " "), "source facts") {
		t.Errorf("bundle %q errors %v: the failure is not said", res.BundlePath, res.Errors)
	}
	for _, b := range p.bodies {
		if _, ok := b["source_facts"]; ok {
			t.Errorf("facts were patched although they could not be read: %v", b)
		}
	}
}

func TestCreateIncidentBundle_NoConnectionMeansNoFactsAndNoQuery(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	asked := false
	orig := runPsql
	t.Cleanup(func() { runPsql = orig })
	runPsql = func(ctx context.Context, connStr, query string) (string, error) {
		if strings.Contains(query, "server_version_num") {
			asked = true
		}
		return "", nil
	}
	p := &recordedPatches{}
	t.Setenv("HELPDESK_AUDIT_URL", p.server(t).URL)
	if _, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{IncidentID: "inc_f3"}); err != nil {
		t.Fatal(err)
	}
	if asked {
		t.Error("the facts query was run with no connection string")
	}
}

func TestCreateIncidentBundle_FactsAreNotPatchedWithoutAnIncident(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	stubPsql(t, agentFactsJSON, nil)
	p := &recordedPatches{}
	t.Setenv("HELPDESK_AUDIT_URL", p.server(t).URL)
	if _, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{ConnectionString: "host=x dbname=y"}); err != nil {
		t.Fatal(err)
	}
	if len(p.bodies) != 0 {
		t.Errorf("a bundle with no incident id patched something: %v", p.bodies)
	}
}
