package audit

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SourceFacts are the few facts about a database that decide whether another database is like it: what an incident's source looked
// like when its bundle was taken, and what a clone looks like when it is read. The SAME query reads both, so that the two are
// comparable by construction.
//
// They are structured and allowlisted on purpose. A bundle's text files hold query text and so customer data; nothing from them
// is parsed after the fact. The facts are read once, by SQL that asks for exactly these, and nothing else is kept.
type SourceFacts struct {
	// SchemaVersion says which shape and allowlist these facts have, so that facts read by a different version are not compared as
	// if they were alike. Zero is a record made before the field existed, and reads as version 1.
	SchemaVersion int       `json:"schema_version,omitempty"`
	CollectedAt   time.Time `json:"collected_at"`
	// ServerVersion is "major.minor" (16.14). ServerMajor is the part a replay must match.
	ServerVersion string `json:"server_version"`
	ServerMajor   int    `json:"server_major"`
	// DatabaseBytes is the size of the database the connection was made to.
	DatabaseBytes int64 `json:"database_bytes,omitempty"`
	// Settings are the allowlisted settings (FactSettings), each as the server prints it (current_setting). A setting the server
	// does not have is absent, not empty.
	Settings   map[string]string `json:"settings,omitempty"`
	Extensions []string          `json:"extensions,omitempty"`
	// BundleSHA256 ties the facts to the bundle file they were taken with, so that a bundle replaced afterwards is noticed.
	BundleSHA256 string `json:"bundle_sha256,omitempty"`
}

// SourceFactsSchemaVersion is the shape and allowlist of the facts this build reads.
const SourceFactsSchemaVersion = 1

// Schema is the facts' schema version, a record made before the field existed being version 1.
func (f SourceFacts) Schema() int {
	if f.SchemaVersion == 0 {
		return 1
	}
	return f.SchemaVersion
}

// FactSettings are the settings read, by name. Memory, connections and WAL are what a failure's behaviour and a restore's time
// depend on. The list holds nothing that can carry a credential, a host name or a path. Customers cannot change it yet.
var FactSettings = []string{
	"shared_buffers", "effective_cache_size", "work_mem", "maintenance_work_mem", "max_connections",
	"max_wal_size", "min_wal_size", "checkpoint_timeout", "wal_level", "archive_mode", "max_wal_senders",
	"synchronous_commit", "fsync", "full_page_writes", "wal_compression", "autovacuum", "random_page_cost",
	"max_worker_processes", "max_parallel_workers", "block_size", "wal_segment_size", "data_checksums",
}

const (
	maxFactExtensions = 100
	maxFactValueLen   = 100
)

// SourceFactsSQL is the one query that reads the facts. It prints a single JSON object.
func SourceFactsSQL() string {
	names := make([]string, len(FactSettings))
	for i, n := range FactSettings {
		names[i] = "'" + n + "'"
	}
	return `SELECT json_build_object(
  'server_version_num', current_setting('server_version_num'),
  'database_bytes', pg_database_size(current_database()),
  'settings', (SELECT json_object_agg(n, current_setting(n, true)) FROM unnest(ARRAY[` + strings.Join(names, ",") + `]) AS n WHERE current_setting(n, true) IS NOT NULL),
  'extensions', (SELECT coalesce(json_agg(extname ORDER BY extname), '[]'::json) FROM pg_extension)
)::text`
}

// ParseSourceFacts reads the output of SourceFactsSQL, however psql framed it (aligned, expanded or tuples-only): it takes the JSON
// object out of the text.
func ParseSourceFacts(output string, now time.Time) (*SourceFacts, error) {
	i, j := strings.Index(output, "{"), strings.LastIndex(output, "}")
	if i < 0 || j < i {
		return nil, fmt.Errorf("no facts in the output: %q", truncateFor(output, 120))
	}
	var raw struct {
		ServerVersionNum string            `json:"server_version_num"`
		DatabaseBytes    int64             `json:"database_bytes"`
		Settings         map[string]string `json:"settings"`
		Extensions       []string          `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(output[i:j+1]), &raw); err != nil {
		return nil, fmt.Errorf("the facts are not valid JSON: %w", err)
	}
	num, err := strconv.Atoi(strings.TrimSpace(raw.ServerVersionNum))
	if err != nil || num <= 0 {
		return nil, fmt.Errorf("the server version %q is not a number", raw.ServerVersionNum)
	}
	f := &SourceFacts{SchemaVersion: SourceFactsSchemaVersion, CollectedAt: now.UTC(), ServerMajor: num / 10000, ServerVersion: fmt.Sprintf("%d.%d", num/10000, num%10000),
		DatabaseBytes: raw.DatabaseBytes, Settings: map[string]string{}, Extensions: raw.Extensions}
	allowed := map[string]bool{}
	for _, n := range FactSettings {
		allowed[n] = true
	}
	for k, v := range raw.Settings {
		if allowed[k] { // what the server sent beyond the list is dropped, not kept
			f.Settings[k] = v
		}
	}
	if len(f.Settings) == 0 {
		f.Settings = nil
	}
	sort.Strings(f.Extensions)
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return f, nil
}

func factNoSecrets(field, v string) error {
	if looksLikeConnectionString(v) {
		return fmt.Errorf("%s looks like it carries a connection string or a credential: facts hold none", field)
	}
	return nil
}

func truncateFor(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// Validate bounds the facts and refuses anything that looks like a credential: a record of facts never holds one.
func (f SourceFacts) Validate() error {
	if f.ServerMajor <= 0 || strings.TrimSpace(f.ServerVersion) == "" {
		return fmt.Errorf("the facts name no server version")
	}
	if f.DatabaseBytes < 0 {
		return fmt.Errorf("database_bytes is negative")
	}
	if f.Schema() > SourceFactsSchemaVersion {
		return fmt.Errorf("these facts are of schema version %d and this build reads up to %d: they were made by a newer version", f.Schema(), SourceFactsSchemaVersion)
	}
	allowed := map[string]bool{}
	for _, n := range FactSettings {
		allowed[n] = true
	}
	for k, v := range f.Settings {
		if !allowed[k] {
			return fmt.Errorf("setting %q is not one the facts hold", k)
		}
		if len([]rune(v)) > maxFactValueLen {
			return fmt.Errorf("setting %s is %d characters, the limit is %d", k, len([]rune(v)), maxFactValueLen)
		}
		if err := factNoSecrets("setting "+k, v); err != nil {
			return err
		}
	}
	if len(f.Extensions) > maxFactExtensions {
		return fmt.Errorf("%d extensions, the limit is %d", len(f.Extensions), maxFactExtensions)
	}
	for _, e := range f.Extensions {
		if len([]rune(e)) > maxFactValueLen {
			return fmt.Errorf("an extension name is %d characters, the limit is %d", len([]rune(e)), maxFactValueLen)
		}
		if err := factNoSecrets("extension", e); err != nil {
			return err
		}
	}
	if len(f.BundleSHA256) > 64 {
		return fmt.Errorf("bundle_sha256 is not a SHA-256 digest")
	}
	return nil
}
