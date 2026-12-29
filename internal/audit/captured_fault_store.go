package audit

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// A captured fault is a real incident turned into a PROPOSED fault: what a customer can later replay on a verified clone against a
// new playbook version. It never runs anything and carries no script. v1 captures by REFERENCE: it names the catalog fault whose
// shape the incident had (BasedOn), and what the record shows about the target and the timing (Parameters). An incident no
// catalog fault fits is kept with the reason (no_match), and so is one that cannot be reproduced (not_reproducible): a record
// that cannot be replayed is still a record, and it is never counted as a pass.
//
// The store is in audit, which faultlib imports, so it cannot hold a faultlib.Failure: what reads the catalog (the matching) is
// the vault's. The store holds the proposal as data and keeps the review.

// EventTypeCapturedFault is emitted when a capture is recorded and again when it is reviewed. The event is hash-covered and
// carries the full CapturedFault as it stood then.
const EventTypeCapturedFault EventType = "captured_fault"

// Capture statuses. The first three are what a capture is BORN as; a reviewer moves a proposed one to approved or rejected.
const (
	CaptureProposed        = "proposed"
	CaptureNoMatch         = "no_match"
	CaptureNotReproducible = "not_reproducible"
	CaptureApproved        = "approved"
	CaptureRejected        = "rejected"
)

// Fault impacts: what the matched catalog fault's injection does to its target (testing/faultlib/impact.go, which audit cannot
// import). It is copied from the fault the capture is based on, never guessed: it is a fact about that fault, and it says whether a
// replay must run on a verified clone.
var captureFaultImpacts = []string{"runtime", "config", "data", "host"}

func validCaptureFaultImpact(s string) bool {
	for _, v := range captureFaultImpacts {
		if s == v {
			return true
		}
	}
	return false
}

// Match bases: how a proposal was matched to a catalog fault.
const (
	CaptureMatchSeries      = "series"       // the fault's diagnosis playbook is the series that handled the incident
	CaptureMatchSeriesClass = "series+class" // and the incident's attribution class is the one the fault is certified to produce
	// CaptureMatchChain: the fault's diagnosis playbook is a LATER hop of the incident's chain, not the entry. The incident's class is
	// from the entry playbook's own list, so it cannot be compared with the fault's, and this is the weakest basis of the three.
	CaptureMatchChain = "chain"
)

// Limits: a capture is a pointer and some quoted facts, not the incident's record.
const (
	MaxCaptureEvidence    = 12
	MaxCaptureEvidenceLen = 400
	MaxCaptureHops        = 20
	MaxCaptureParams      = 16
	MaxCaptureTextLen     = 2000
	MaxCaptureCriteria    = 8
	MaxCriterionLen       = 300
)

// What a replay of a capture is judged by. A criterion is FIXED when the capture is proposed, before any replay runs (the
// pre-registration rule): it is taken from what went wrong in the original incident, so that "better" is not chosen after the
// result is seen. The approver may ADD criteria at approval and nothing removes or edits one.
const (
	CriterionDiagnosis = "diagnosis" // the diagnosis names a category (the matched fault's expected diagnosis)
	CriterionState     = "state"     // a state check passes after recovery (the matched fault's own recovery check)
	CriterionObjective = "objective" // an objective the original incident missed is met (its rto, its plan, an objective set aside)
)

// Where a criterion came from.
const (
	CriterionFromFault    = "fault"    // copied from the matched catalog fault
	CriterionFromIncident = "incident" // derived from the original incident's own record
	CriterionFromPerson   = "person"   // written by the person who proposed or approved the capture
)

// CaptureCriterion is one thing a replay is judged by.
type CaptureCriterion struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Text   string `json:"text"`
}

func (c CaptureCriterion) validate() error {
	switch c.Kind {
	case CriterionDiagnosis, CriterionState, CriterionObjective:
	default:
		return fmt.Errorf("kind %q is not one of diagnosis, state, objective", c.Kind)
	}
	switch c.Source {
	case CriterionFromFault, CriterionFromIncident, CriterionFromPerson:
	default:
		return fmt.Errorf("source %q is not one of fault, incident, person", c.Source)
	}
	if strings.TrimSpace(c.Text) == "" {
		return fmt.Errorf("text is required: say what a replay is judged by")
	}
	if n := len([]rune(c.Text)); n > MaxCriterionLen {
		return fmt.Errorf("text is %d characters, the limit is %d: a criterion is one measurable thing", n, MaxCriterionLen)
	}
	return noSecrets("text", c.Text)
}

// CaptureHop is one run of the incident the capture rests on, with what item 3 recorded about what ran it. A replay refuses a hop
// with no model on record, or a mixed one: it could not say what it compared.
type CaptureHop struct {
	RunID         string `json:"run_id"`
	SeriesID      string `json:"series_id,omitempty"`
	ModelName     string `json:"model_name,omitempty"`
	AgentBuild    string `json:"agent_build,omitempty"`
	MixedModels   bool   `json:"mixed_models,omitempty"`
	UsageReported bool   `json:"usage_reported,omitempty"`
}

// CapturedFault is one capture. Everything but the review is immutable.
type CapturedFault struct {
	CaptureID string `json:"capture_id"`

	// The incident it came from.
	IncidentID  string       `json:"incident_id,omitempty"`
	EntryRunID  string       `json:"entry_run_id"`
	SeriesID    string       `json:"series_id,omitempty"` // the entry playbook's series
	TargetKey   string       `json:"target_key,omitempty"`
	Attribution string       `json:"attribution,omitempty"` // the incident's root-cause class
	Origin      string       `json:"origin,omitempty"`      // "real" | "faulttest"
	Hops        []CaptureHop `json:"hops,omitempty"`

	// What the capture decided.
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`      // why it is no_match or not_reproducible
	BasedOn    string `json:"based_on,omitempty"`    // the catalog fault whose shape the incident had
	MatchBasis string `json:"match_basis,omitempty"` // CaptureMatch*
	// FaultImpact is that fault's impact class (runtime, config, data or host), copied from the catalog: whether replaying it
	// needs a verified clone. Required with BasedOn, absent without it.
	FaultImpact string `json:"fault_impact,omitempty"`
	// Parameters are what the record shows about the target and the timing (a recovery target, a table name): short, never a
	// connection string or a credential.
	Parameters map[string]string `json:"parameters,omitempty"`
	// Evidence is quoted facts the capture rests on, clipped. It is provenance for the reviewer, not the incident's data.
	Evidence []string `json:"evidence,omitempty"`
	// Criteria are what a replay of this capture is judged by: fixed at the proposal, and added to (never changed) at approval. A
	// proposal carries at least one: a replay with nothing to measure against cannot say better or worse.
	Criteria []CaptureCriterion `json:"criteria,omitempty"`
	// Fidelity says what a replay of this capture will not reproduce (data volume, schema, workload, timing).
	Fidelity string `json:"fidelity,omitempty"`
	// BundlePath is where the incident's diagnostic bundle is, when one was taken at the time (HELPDESK_AUTO_INCIDENT_BUNDLE). It is a
	// path on the INCIDENT AGENT'S host and only a pointer: the bundle's contents are never copied into a capture, since they can hold
	// query text and so customer data. Empty when no bundle was taken, which says the source's own facts (version, size, settings) are
	// not on record.
	BundlePath string `json:"bundle_path,omitempty"`
	// DraftPlaybookID is the playbook draft the incident's own trace produced (the Vault id), when there is one: the candidate version a
	// replay would set against the active one. A pointer, not a decision: it is the replay's grant that names a version to run.
	DraftPlaybookID string `json:"draft_playbook_id,omitempty"`

	ProposedBy string `json:"proposed_by,omitempty"`
	// ProposedUnverified is set by the server when no identity provider checked who proposed it: the name is the caller's own
	// word, and the record says so rather than looking as if it were verified.
	ProposedUnverified bool      `json:"proposed_unverified,omitempty"`
	ProposedAt         time.Time `json:"proposed_at"`

	ReviewedBy   string    `json:"reviewed_by,omitempty"`
	ReviewedAt   time.Time `json:"reviewed_at,omitempty"`
	ReviewNote   string    `json:"review_note,omitempty"`
	AuditEventID string    `json:"audit_event_id,omitempty"`
}

// CaptureQuery filters ListCaptures. Zero values do not filter.
type CaptureQuery struct {
	Status     string
	BasedOn    string
	SeriesID   string
	IncidentID string
	Limit      int // default 100
}

// ErrCaptureNotFound is returned for an unknown capture ID.
var ErrCaptureNotFound = errors.New("captured fault not found")

// ErrCaptureExists is returned when the incident already has a capture that was not rejected. A rejected one frees the incident
// to be captured again; a live one is what a second capture would duplicate.
var ErrCaptureExists = errors.New("this incident already has a capture that was not rejected")

// ErrCaptureIDTaken is returned when a capture is saved under an id that is already used, for any incident. It is not
// ErrCaptureExists: that says the INCIDENT is already captured, and a caller told so would look in the wrong place.
var ErrCaptureIDTaken = errors.New("a capture with this id already exists")

// ErrCaptureInvalid wraps a refusal of a review's own content (a decision that is neither, no name, a note that carries a
// connection string): the caller's to fix, as opposed to a failure of the database.
var ErrCaptureInvalid = errors.New("invalid")

// ErrCaptureNotReviewable is returned when a review is asked of a capture that is not proposed: only a proposal is decided.
var ErrCaptureNotReviewable = errors.New("only a proposed capture can be reviewed")

// NewCaptureID returns a fresh capture ID ("cf_" + 8 hex).
func NewCaptureID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "cf_" + hex.EncodeToString(b)
}

// Validate checks a capture before it is stored. A capture is born proposed, no_match or not_reproducible and each says what it
// must carry: a proposal points at a catalog fault; the other two say why they do not.
func (c CapturedFault) Validate() error {
	if strings.TrimSpace(c.EntryRunID) == "" {
		return fmt.Errorf("entry_run_id is required: a capture is of an incident's run")
	}
	switch c.Status {
	case CaptureProposed:
		if strings.TrimSpace(c.BasedOn) == "" {
			return fmt.Errorf("a proposed capture names the catalog fault it is based on (based_on); one nothing fits is no_match")
		}
		if c.MatchBasis != CaptureMatchSeries && c.MatchBasis != CaptureMatchSeriesClass && c.MatchBasis != CaptureMatchChain {
			return fmt.Errorf("match_basis %q is not one of series, series+class, chain", c.MatchBasis)
		}
		if !validCaptureFaultImpact(c.FaultImpact) {
			return fmt.Errorf("fault_impact %q is not one of %s: it is the matched fault's own impact class, copied from the catalog", c.FaultImpact, strings.Join(captureFaultImpacts, ", "))
		}
		if len(c.Criteria) == 0 {
			return fmt.Errorf("a proposed capture says what a replay is judged by (criteria): without one nothing can be better or worse")
		}
	case CaptureNoMatch:
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("a no_match capture says why no catalog fault fits (reason)")
		}
		if c.BasedOn != "" || c.FaultImpact != "" || c.MatchBasis != "" || len(c.Criteria) > 0 {
			return fmt.Errorf("a no_match capture is based on nothing: it has no based_on, match_basis, fault_impact or criteria")
		}
	case CaptureNotReproducible:
		// Declared by a person, with a reason: nothing is derived. A failure of a host, a network or a provider is the usual case.
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("a not_reproducible capture says because what (reason)")
		}
		if c.BasedOn != "" || c.FaultImpact != "" || c.MatchBasis != "" || len(c.Criteria) > 0 {
			return fmt.Errorf("a not_reproducible capture is based on nothing: there is nothing to replay, and so nothing to judge it by")
		}
	default:
		return fmt.Errorf("status %q: a capture is born proposed, no_match or not_reproducible", c.Status)
	}
	if len(c.Criteria) > MaxCaptureCriteria {
		return fmt.Errorf("%d criteria: at most %d", len(c.Criteria), MaxCaptureCriteria)
	}
	for i, cr := range c.Criteria {
		if err := cr.validate(); err != nil {
			return fmt.Errorf("criteria[%d]: %v", i, err)
		}
	}
	if len(c.Evidence) > MaxCaptureEvidence {
		return fmt.Errorf("%d evidence entries: at most %d", len(c.Evidence), MaxCaptureEvidence)
	}
	for i, e := range c.Evidence {
		if len([]rune(e)) > MaxCaptureEvidenceLen {
			return fmt.Errorf("evidence[%d] is %d characters, the limit is %d: quote the fact, not the log", i, len([]rune(e)), MaxCaptureEvidenceLen)
		}
	}
	if len(c.Hops) > MaxCaptureHops {
		return fmt.Errorf("%d hops: at most %d", len(c.Hops), MaxCaptureHops)
	}
	for i, h := range c.Hops {
		if strings.TrimSpace(h.RunID) == "" {
			return fmt.Errorf("hops[%d]: run_id is required", i)
		}
	}
	if len(c.Parameters) > MaxCaptureParams {
		return fmt.Errorf("%d parameters: at most %d", len(c.Parameters), MaxCaptureParams)
	}
	for k, v := range c.Parameters {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("a parameter has no name")
		}
		if len([]rune(v)) > 200 {
			return fmt.Errorf("parameter %q is longer than 200 characters: a parameter is a value, not a document", k)
		}
		if err := noSecrets(fmt.Sprintf("parameter %q", k), v); err != nil {
			return err
		}
	}
	for i, e := range c.Evidence {
		if err := noSecrets(fmt.Sprintf("evidence[%d]", i), e); err != nil {
			return err
		}
	}
	if !validCaptureOrigin(c.Origin) {
		return fmt.Errorf("origin %q is not real or faulttest", c.Origin)
	}
	for name, v := range map[string]string{"capture_id": c.CaptureID, "incident_id": c.IncidentID, "entry_run_id": c.EntryRunID,
		"series_id": c.SeriesID, "target_key": c.TargetKey, "attribution": c.Attribution, "based_on": c.BasedOn,
		"proposed_by": c.ProposedBy, "reviewed_by": c.ReviewedBy, "draft_playbook_id": c.DraftPlaybookID} {
		if len([]rune(v)) > maxCaptureIDLen {
			return fmt.Errorf("%s is %d characters, the limit is %d", name, len([]rune(v)), maxCaptureIDLen)
		}
	}
	if strings.ContainsAny(c.DraftPlaybookID, " \t\r\n;'\"") {
		return fmt.Errorf("draft_playbook_id %q is not a playbook id", c.DraftPlaybookID)
	}
	if n := len([]rune(c.BundlePath)); n > maxCapturePathLen {
		return fmt.Errorf("bundle_path is %d characters, the limit is %d", n, maxCapturePathLen)
	}
	if err := noSecrets("bundle_path", c.BundlePath); err != nil {
		return err
	}
	for name, v := range map[string]string{"reason": c.Reason, "fidelity": c.Fidelity, "review_note": c.ReviewNote} {
		if len([]rune(v)) > MaxCaptureTextLen {
			return fmt.Errorf("%s is %d characters, the limit is %d", name, len([]rune(v)), MaxCaptureTextLen)
		}
		if err := noSecrets(name, v); err != nil {
			return err
		}
	}
	return nil
}

var (
	// A URL of a database driver, or any URL that carries credentials (scheme://user:pass@host).
	dsnURLRe = regexp.MustCompile(`(?i)\b(postgres(ql)?|mysql|mariadb|mongodb(\+srv)?|redis|jdbc:[a-z]+)://|\b[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@`)
	// user:pass@host with no scheme.
	dsnUserPassRe = regexp.MustCompile(`(?:^|[\s'"=])[^\s:@/'"]+:[^\s@/'"]+@[A-Za-z0-9._-]+(?:[:/]|\b)`)
	// A password in a libpq-style keyword string, or in a key=value list.
	dsnPasswordRe = regexp.MustCompile(`(?i)(?:^|[\s;,&?'"])(password|passwd|pwd|sslpassword)\s*=\s*\S`)
	// Two or more libpq connection keys in one string: host=h on its own is a fact a log line may quote; host=h user=u is a DSN.
	dsnKeyRe = regexp.MustCompile(`(?i)(?:^|[\s;,&?'"])(host|hostaddr|port|dbname|user|sslmode|sslrootcert|service)\s*=\s*\S`)
)

// looksLikeConnectionString reports whether a value is, or carries, a database connection string or a credential. It is a
// guard against a leak, not a parser: it prefers refusing a doubtful string to storing a DSN.
func looksLikeConnectionString(v string) bool {
	if dsnURLRe.MatchString(v) || dsnUserPassRe.MatchString(v) || dsnPasswordRe.MatchString(v) {
		return true
	}
	return len(dsnKeyRe.FindAllStringIndex(v, -1)) >= 2
}

// LooksLikeConnectionString is looksLikeConnectionString for the code that BUILDS a capture (the vault), so that it can leave out a
// quoted fact the store would refuse, and say so, instead of failing the whole capture on it.
func LooksLikeConnectionString(v string) bool { return looksLikeConnectionString(v) }

// noSecrets refuses a free-text field that looks like it carries a connection string or a credential: a capture is a pointer and
// quoted facts, never a way into the customer's database.
func noSecrets(field, v string) error {
	if looksLikeConnectionString(v) {
		return fmt.Errorf("%s looks like it carries a connection string or a credential: a capture holds none (quote the fact without it)", field)
	}
	return nil
}

// maxCaptureIDLen bounds the identifier-like fields: they are keys and names, never prose.
const maxCaptureIDLen = 200

// maxCapturePathLen bounds a path that is a pointer to something elsewhere.
const maxCapturePathLen = 500

func validCaptureOrigin(o string) bool { return o == "" || o == "real" || o == "faulttest" }

// CaptureStore persists CapturedFaults. It shares the audit Store's connection.
type CaptureStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewCaptureStore creates the captured_faults table (if absent).
func NewCaptureStore(db *rebindDB, isPostgres bool) (*CaptureStore, error) {
	s := &CaptureStore{db: db, isPostgres: isPostgres}
	if err := s.reconcileSchema(); err != nil {
		return nil, fmt.Errorf("captured_faults schema: %w", err)
	}
	if err := s.createSchema(); err != nil {
		return nil, fmt.Errorf("create captured_faults schema: %w", err)
	}
	return s, nil
}

// tableColumns lists the columns the captured_faults table has now: none when there is no table.
func (s *CaptureStore) tableColumns() ([]string, error) {
	var rows *sql.Rows
	var err error
	if s.isPostgres {
		rows, err = s.db.Query(`SELECT column_name FROM information_schema.columns WHERE table_name = 'captured_faults' AND table_schema = current_schema()`)
	} else {
		rows, err = s.db.Query(`SELECT name FROM pragma_table_info('captured_faults')`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// additiveCaptureCols are columns added after the first shape shipped: nullable text, so a table without them is altered, not refused.
var additiveCaptureCols = map[string]bool{"bundle_path": true, "draft_playbook_id": true}

// reconcileSchema deals with a captured_faults table made by an EARLIER BUILD of this feature, whose columns are not today's (CREATE
// TABLE IF NOT EXISTS leaves such a table as it is, and the first capture would then fail with a raw SQL error). A table with no
// captures in it is recreated, since nothing is lost; one that holds captures is not touched, and the error says what to do.
func (s *CaptureStore) reconcileSchema() error {
	have, err := s.tableColumns()
	if err != nil {
		return err
	}
	if len(have) == 0 {
		return nil // no table yet
	}
	got := map[string]bool{}
	for _, c := range have {
		got[c] = true
	}
	want := map[string]bool{}
	var missing, extra []string
	for _, c := range strings.Fields(strings.ReplaceAll(captureCols, ",", " ")) {
		want[c] = true
		if !got[c] {
			missing = append(missing, c)
		}
	}
	for _, c := range have {
		if !want[c] {
			extra = append(extra, c)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	// A column added since is ADDED in place, whatever the table holds: existing captures keep every value and read the new
	// field as empty, which is what it says (not on record). Only a table that also differs otherwise falls through.
	if len(extra) == 0 {
		additive := true
		for _, m := range missing {
			if !additiveCaptureCols[m] {
				additive = false
			}
		}
		if additive {
			for _, m := range missing {
				if _, err := s.db.Exec(`ALTER TABLE captured_faults ADD COLUMN ` + m + ` TEXT`); err != nil {
					return fmt.Errorf("add column %s to captured_faults: %w", m, err)
				}
			}
			slog.Info("added columns to captured_faults", "columns", missing)
			return nil
		}
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM captured_faults`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("the table has the shape of an earlier build of this feature (it lacks %v, and has %v that are gone) and holds %d capture(s), so it is not changed: "+
			"export what you need, then run `DROP TABLE captured_faults` and restart", missing, extra, n)
	}
	if _, err := s.db.Exec(`DROP TABLE captured_faults`); err != nil {
		return err
	}
	slog.Warn("recreated the empty captured_faults table: it had the shape of an earlier build of this feature", "lacked", missing, "had_extra", extra)
	return nil
}

func (s *CaptureStore) createSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS captured_faults (
    capture_id      TEXT PRIMARY KEY,
    incident_id     TEXT,
    entry_run_id    TEXT NOT NULL,
    series_id       TEXT,
    target_key      TEXT,
    attribution     TEXT,
    origin          TEXT,
    hops_json       TEXT,
    status          TEXT NOT NULL,
    reason          TEXT,
    based_on        TEXT,
    match_basis     TEXT,
    fault_impact    TEXT,
    params_json     TEXT,
    evidence_json   TEXT,
    criteria_json   TEXT,
    fidelity        TEXT,
    bundle_path     TEXT,
    draft_playbook_id TEXT,
    proposed_by     TEXT,
    proposed_unverified INTEGER NOT NULL DEFAULT 0,
    proposed_at     TEXT NOT NULL,
    reviewed_by     TEXT,
    reviewed_at     TEXT,
    review_note     TEXT,
    audit_event_id  TEXT
)`,
		`CREATE INDEX IF NOT EXISTS idx_captured_faults_based_on ON captured_faults(based_on, status)`,
		`CREATE INDEX IF NOT EXISTS idx_captured_faults_series ON captured_faults(series_id, status)`,
		// The database, not a check before the insert, says who captured an incident first: one live capture per incident. A
		// rejected capture frees the incident to be captured again.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_captured_faults_live ON captured_faults(entry_run_id) WHERE status <> 'rejected'`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// Save validates and inserts a capture. An empty CaptureID is generated and an empty ProposedAt is set to now. A capture is
// stored as born: any review the caller sent is dropped, the review being a separate act with its own rights. Saving an incident
// that has a live capture is ErrCaptureExists.
func (s *CaptureStore) Save(c CapturedFault) (CapturedFault, error) {
	if c.CaptureID == "" {
		c.CaptureID = NewCaptureID()
	}
	if c.ProposedAt.IsZero() {
		c.ProposedAt = time.Now().UTC()
	}
	c.ReviewedBy, c.ReviewNote, c.ReviewedAt = "", "", time.Time{}
	if err := c.Validate(); err != nil {
		return CapturedFault{}, err
	}
	hops, _ := json.Marshal(c.Hops)
	params, _ := json.Marshal(c.Parameters)
	ev, _ := json.Marshal(c.Evidence)
	crit, _ := json.Marshal(c.Criteria)
	q := rebind(s.isPostgres, `INSERT INTO captured_faults
		(capture_id, incident_id, entry_run_id, series_id, target_key, attribution, origin, hops_json, status, reason,
		 based_on, match_basis, fault_impact, params_json, evidence_json, criteria_json, fidelity, proposed_by, proposed_unverified, proposed_at, audit_event_id, bundle_path, draft_playbook_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := s.db.Exec(q,
		c.CaptureID, c.IncidentID, c.EntryRunID, c.SeriesID, c.TargetKey, c.Attribution, c.Origin, string(hops), c.Status, c.Reason,
		c.BasedOn, c.MatchBasis, c.FaultImpact, string(params), string(ev), string(crit), c.Fidelity, c.ProposedBy, b2i(c.ProposedUnverified),
		c.ProposedAt.UTC().Format(time.RFC3339), c.AuditEventID, c.BundlePath, c.DraftPlaybookID,
	)
	if err != nil {
		if isUniqueViolation(err) {
			// The primary key and the one-live-capture-per-incident index both raise it: ask which.
			if _, gerr := s.Get(c.CaptureID); gerr == nil {
				return CapturedFault{}, ErrCaptureIDTaken
			}
			return CapturedFault{}, ErrCaptureExists
		}
		return CapturedFault{}, fmt.Errorf("save captured fault: %w", err)
	}
	return c, nil
}

// isUniqueViolation reports whether err is a unique-constraint failure on either backend.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique constraint") || strings.Contains(m, "duplicate key")
}

const captureCols = `capture_id, incident_id, entry_run_id, series_id, target_key, attribution, origin, hops_json, status, reason,
	based_on, match_basis, fault_impact, params_json, evidence_json, criteria_json, fidelity, proposed_by, proposed_unverified, proposed_at,
	reviewed_by, reviewed_at, review_note, audit_event_id, bundle_path, draft_playbook_id`

func scanCapture(sc drillScanner) (CapturedFault, error) {
	var c CapturedFault
	var incident, series, target, attr, origin, hops, reason, basedOn, basis, impact, params, ev, crit, fid, by, revBy, revAt, revNote, evID, bundle, draft sql.NullString
	var proposed string
	var unverified int
	if err := sc.Scan(&c.CaptureID, &incident, &c.EntryRunID, &series, &target, &attr, &origin, &hops, &c.Status, &reason,
		&basedOn, &basis, &impact, &params, &ev, &crit, &fid, &by, &unverified, &proposed, &revBy, &revAt, &revNote, &evID, &bundle, &draft); err != nil {
		return CapturedFault{}, err
	}
	c.BundlePath, c.DraftPlaybookID = bundle.String, draft.String
	c.ProposedUnverified = unverified != 0
	c.FaultImpact = impact.String
	c.IncidentID, c.SeriesID, c.TargetKey, c.Attribution, c.Origin = incident.String, series.String, target.String, attr.String, origin.String
	c.Reason, c.BasedOn, c.MatchBasis, c.Fidelity = reason.String, basedOn.String, basis.String, fid.String
	c.ProposedBy, c.ReviewedBy, c.ReviewNote, c.AuditEventID = by.String, revBy.String, revNote.String, evID.String
	c.ProposedAt, _ = time.Parse(time.RFC3339, proposed)
	c.ReviewedAt, _ = time.Parse(time.RFC3339, revAt.String)
	if hops.String != "" {
		_ = json.Unmarshal([]byte(hops.String), &c.Hops)
	}
	if params.String != "" {
		_ = json.Unmarshal([]byte(params.String), &c.Parameters)
	}
	if crit.String != "" {
		_ = json.Unmarshal([]byte(crit.String), &c.Criteria)
	}
	if ev.String != "" {
		_ = json.Unmarshal([]byte(ev.String), &c.Evidence)
	}
	return c, nil
}

// Get returns one capture by ID.
func (s *CaptureStore) Get(captureID string) (CapturedFault, error) {
	row := s.db.QueryRow(rebind(s.isPostgres, `SELECT `+captureCols+` FROM captured_faults WHERE capture_id = ?`), captureID)
	c, err := scanCapture(row)
	if err == sql.ErrNoRows {
		return CapturedFault{}, ErrCaptureNotFound
	}
	return c, err
}

// List returns captures, newest first.
func (s *CaptureStore) List(q CaptureQuery) ([]CapturedFault, error) {
	where, args := []string{"1=1"}, []any{}
	add := func(col, v string) {
		if v != "" {
			where = append(where, col+" = ?")
			args = append(args, v)
		}
	}
	add("status", q.Status)
	add("based_on", q.BasedOn)
	add("series_id", q.SeriesID)
	add("incident_id", q.IncidentID)
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.Query(rebind(s.isPostgres, `SELECT `+captureCols+` FROM captured_faults WHERE `+strings.Join(where, " AND ")+
		` ORDER BY proposed_at DESC, capture_id LIMIT `+fmt.Sprint(limit)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CapturedFault
	for rows.Next() {
		c, err := scanCapture(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Review approves or rejects a proposed capture. The step is one conditional update, so two reviewers deciding at once cannot
// both win: the second finds it no longer proposed.
func (s *CaptureStore) Review(captureID, decision, by, note string) (CapturedFault, error) {
	return s.ReviewWith(captureID, decision, by, note, nil)
}

// ReviewWith is Review, and an approval may ADD criteria in the same update as the decision, so that a capture is never approved
// with the criteria half-written. They are appended after the ones fixed at the proposal and are the person's (Source is set here,
// never taken from the caller); nothing edits or removes a criterion that was already there. A rejection takes none.
func (s *CaptureStore) ReviewWith(captureID, decision, by, note string, extra []CaptureCriterion) (CapturedFault, error) {
	if decision != CaptureApproved && decision != CaptureRejected {
		return CapturedFault{}, fmt.Errorf("%w: decision %q is not approved or rejected", ErrCaptureInvalid, decision)
	}
	if strings.TrimSpace(by) == "" {
		return CapturedFault{}, fmt.Errorf("%w: a review is by a named person", ErrCaptureInvalid)
	}
	if n := len([]rune(note)); n > MaxCaptureTextLen {
		return CapturedFault{}, fmt.Errorf("%w: review note is %d characters, the limit is %d", ErrCaptureInvalid, n, MaxCaptureTextLen)
	}
	if err := noSecrets("review note", note); err != nil {
		return CapturedFault{}, fmt.Errorf("%w: %v", ErrCaptureInvalid, err)
	}
	if n := len([]rune(by)); n > maxCaptureIDLen {
		return CapturedFault{}, fmt.Errorf("%w: reviewer name is %d characters, the limit is %d", ErrCaptureInvalid, n, maxCaptureIDLen)
	}
	var res sql.Result
	var err error
	if len(extra) == 0 {
		res, err = s.db.Exec(rebind(s.isPostgres, `UPDATE captured_faults SET status = ?, reviewed_by = ?, reviewed_at = ?, review_note = ?
			WHERE capture_id = ? AND status = ?`), decision, by, time.Now().UTC().Format(time.RFC3339), note, captureID, CaptureProposed)
	} else {
		if decision != CaptureApproved {
			return CapturedFault{}, fmt.Errorf("%w: criteria are added by an approval; a rejection has nothing to be judged by", ErrCaptureInvalid)
		}
		cur, gerr := s.Get(captureID)
		if gerr != nil {
			return CapturedFault{}, gerr // not found
		}
		if cur.Status != CaptureProposed {
			return CapturedFault{}, ErrCaptureNotReviewable
		}
		merged := append([]CaptureCriterion(nil), cur.Criteria...)
		for i, cr := range extra {
			cr.Source = CriterionFromPerson
			if verr := cr.validate(); verr != nil {
				return CapturedFault{}, fmt.Errorf("%w: criteria[%d]: %v", ErrCaptureInvalid, i, verr)
			}
			merged = append(merged, cr)
		}
		if len(merged) > MaxCaptureCriteria {
			return CapturedFault{}, fmt.Errorf("%w: %d criteria would be on the capture, at most %d", ErrCaptureInvalid, len(merged), MaxCaptureCriteria)
		}
		blob, _ := json.Marshal(merged)
		res, err = s.db.Exec(rebind(s.isPostgres, `UPDATE captured_faults SET status = ?, reviewed_by = ?, reviewed_at = ?, review_note = ?, criteria_json = ?
			WHERE capture_id = ? AND status = ?`), decision, by, time.Now().UTC().Format(time.RFC3339), note, string(blob), captureID, CaptureProposed)
	}
	if err != nil {
		return CapturedFault{}, fmt.Errorf("review captured fault: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, gerr := s.Get(captureID); gerr != nil {
			return CapturedFault{}, gerr // not found
		}
		return CapturedFault{}, ErrCaptureNotReviewable
	}
	return s.Get(captureID)
}

// Discard removes a capture whose own request failed before it finished (its event could not be written). It refuses one that has an
// event: a recorded capture is never removed, and the rollback of a request that failed must not be able to remove one.
func (s *CaptureStore) Discard(captureID string) error {
	res, err := s.db.Exec(rebind(s.isPostgres, `DELETE FROM captured_faults WHERE capture_id = ? AND (audit_event_id IS NULL OR audit_event_id = '')`), captureID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("capture %s has a recorded event or does not exist: it is not discarded", captureID)
	}
	return nil
}

// SetAuditEventID records the ID of the event written for a capture (or its latest review). The event is written first for a new
// capture, so Save carries the ID; a review writes its event after the update, which is why this exists.
func (s *CaptureStore) SetAuditEventID(captureID, eventID string) error {
	_, err := s.db.Exec(rebind(s.isPostgres, `UPDATE captured_faults SET audit_event_id = ? WHERE capture_id = ?`), eventID, captureID)
	return err
}
