package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// bundleFiles reads a bundle into its files, keyed by their path under the bundle's own directory.
func bundleFiles(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		name := hdr.Name
		if i := strings.Index(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		out[name] = data
	}
}

func manifestOf(t *testing.T, files map[string][]byte) Manifest {
	t.Helper()
	var m Manifest
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return m
}

const plantedQueryText = "SELECT * FROM customers WHERE ssn = '123-45-6789'"

// psqlWithCustomerData answers the facts query with the facts and every other query with output that holds customer data, as a real
// active_connections.txt does.
func psqlWithCustomerData(t *testing.T) {
	t.Helper()
	orig := runPsql
	t.Cleanup(func() { runPsql = orig })
	runPsql = func(ctx context.Context, connStr, query string) (string, error) {
		if strings.Contains(query, "server_version_num") {
			return agentFactsJSON, nil
		}
		return "query | " + plantedQueryText + "\n", nil
	}
}

func TestBundle_CarriesTheStructuredFactsWithADigestAndNothingFromTheTextLayers(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	psqlWithCustomerData(t)
	res, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{ConnectionString: "host=x dbname=y"})
	if err != nil {
		t.Fatal(err)
	}
	files := bundleFiles(t, res.BundlePath)
	m := manifestOf(t, files)

	if m.BundleFormat != BundleFormatStructured || m.HostLayersScope != HostLayersIncidentAgentMachine {
		t.Errorf("manifest format %d scope %q", m.BundleFormat, m.HostLayersScope)
	}
	if len(m.Structured) != 1 || m.Structured[0].Path != "facts/source_facts.json" || m.Structured[0].Kind != "source_facts" || m.Structured[0].SchemaVersion != 1 {
		t.Fatalf("structured = %+v", m.Structured)
	}
	data, ok := files["facts/source_facts.json"]
	if !ok {
		t.Fatalf("the facts file is not in the bundle: %v", keys(files))
	}
	sum := sha256.Sum256(data)
	if m.Structured[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("the manifest's digest %s is not the file's %s", m.Structured[0].SHA256, hex.EncodeToString(sum[:]))
	}
	var facts audit.SourceFacts
	if err := json.Unmarshal(data, &facts); err != nil {
		t.Fatal(err)
	}
	if facts.ServerVersion != "16.14" || facts.Settings["shared_buffers"] != "128MB" || facts.SchemaVersion != audit.SourceFactsSchemaVersion {
		t.Errorf("facts = %+v", facts)
	}
	if facts.BundleSHA256 != "" {
		t.Errorf("the bundle's own digest cannot be inside it: %q", facts.BundleSHA256)
	}
	if err := facts.Validate(); err != nil {
		t.Errorf("what the bundle carries does not validate: %v", err)
	}

	// The text layers are there for a person, with the customer data they hold, and none of it is in the structured file.
	if !strings.Contains(string(files["database/active_connections.txt"]), plantedQueryText) {
		t.Errorf("the text layer was changed: %q", files["database/active_connections.txt"])
	}
	if strings.Contains(string(data), "ssn") || strings.Contains(string(data), "customers") {
		t.Errorf("customer data reached the structured facts:\n%s", data)
	}
}

func TestBundle_WithoutFactsCarriesNoStructuredFilesAndSaysSo(t *testing.T) {
	withMockedLayers(t)
	t.Setenv("HELPDESK_INCIDENT_DIR", t.TempDir())
	// No connection: nothing to read facts from.
	res, err := createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{})
	if err != nil {
		t.Fatal(err)
	}
	files := bundleFiles(t, res.BundlePath)
	m := manifestOf(t, files)
	if len(m.Structured) != 0 || m.BundleFormat != BundleFormatStructured {
		t.Errorf("manifest %+v: a bundle with no facts lists none but still says which format it is", m)
	}
	for name := range files {
		if strings.HasPrefix(name, "facts/") {
			t.Errorf("a facts file without facts: %s", name)
		}
	}

	// Facts that could not be read: no file, and the manifest's errors say why.
	stubPsql(t, "", context.DeadlineExceeded)
	res, err = createIncidentBundleImpl(context.Background(), CreateIncidentBundleArgs{ConnectionString: "host=x dbname=y"})
	if err != nil {
		t.Fatal(err)
	}
	files = bundleFiles(t, res.BundlePath)
	m = manifestOf(t, files)
	if len(m.Structured) != 0 || !strings.Contains(strings.Join(m.Errors, " "), "source facts") {
		t.Errorf("manifest %+v", m)
	}
	if _, ok := files["facts/source_facts.json"]; ok {
		t.Error("a facts file although the facts could not be read")
	}
}

func TestAssembleBundle_RefusesAStructuredPathThatLeavesTheBundle(t *testing.T) {
	for _, bad := range []string{"../escape.json", "/etc/x.json", "facts/../../x.json", "", `facts\x.json`} {
		if _, err := assembleBundle(Manifest{IncidentID: "x"}, nil, map[string][]byte{bad: []byte("{}")}, t.TempDir()); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	dir := t.TempDir()
	if _, err := assembleBundle(Manifest{IncidentID: "ok"}, nil, map[string][]byte{"facts/a.json": []byte("{}")}, dir); err != nil {
		t.Errorf("a plain path: %v", err)
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
