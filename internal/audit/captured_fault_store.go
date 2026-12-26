package audit

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// Capture kinds (design: v038_failure_replay_design.md section 4).
const (
	CaptureKindPersistent    = "persistent"    // the state is in the data: a clone restored to just before the incident has it
	CaptureKindRuntime       = "runtime"       // the state is in running sessions: a small inject step would be needed (tier B)
	CaptureKindEnvironmental = "environmental" // a host, network, provider or kernel: not reproducible
)

// Match bases: how a proposal was matched to a catalog fault.
const (
	CaptureMatchSeries      = "series"       // the fault's diagnosis playbook is the series that handled the incident
	CaptureMatchSeriesClass = "series+class" // and the incident's attribution class is the one the fault is certified to produce
)

// Limits: a capture is a pointer and some quoted facts, not the incident's record.
const (
	MaxCaptureEvidence    = 12
	MaxCaptureEvidenceLen = 400
	MaxCaptureHops        = 20
	MaxCaptureParams      = 16
	MaxCaptureTextLen     = 2000
)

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
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`      // why it is no_match or not_reproducible
	BasedOn    string `json:"based_on,omitempty"`    // the catalog fault whose shape the incident had
	MatchBasis string `json:"match_basis,omitempty"` // CaptureMatch*
	// Parameters are what the record shows about the target and the timing (a recovery target, a table name): short, never a
	// connection string or a credential.
	Parameters map[string]string `json:"parameters,omitempty"`
	// Evidence is quoted facts the capture rests on, clipped. It is provenance for the reviewer, not the incident's data.
	Evidence []string `json:"evidence,omitempty"`
	// Fidelity says what a replay of this capture will not reproduce (data volume, schema, workload, timing).
	Fidelity string `json:"fidelity,omitempty"`

	ProposedBy string    `json:"proposed_by,omitempty"`
	ProposedAt time.Time `json:"proposed_at"`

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

// ErrCaptureNotReviewable is returned when a review is asked of a capture that is not proposed: only a proposal is decided.
var ErrCaptureNotReviewable = errors.New("only a proposed capture can be reviewed")

// NewCaptureID returns a fresh capture ID ("cf_" + 8 hex).
func NewCaptureID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "cf_" + hex.EncodeToString(b)
}

func validCaptureKind(k string) bool {
	return k == CaptureKindPersistent || k == CaptureKindRuntime || k == CaptureKindEnvironmental
}

// Validate checks a capture before it is stored. A capture is born proposed, no_match or not_reproducible and each says what it
// must carry: a proposal points at a catalog fault; the other two say why they do not.
func (c CapturedFault) Validate() error {
	if strings.TrimSpace(c.EntryRunID) == "" {
		return fmt.Errorf("entry_run_id is required: a capture is of an incident's run")
	}
	if !validCaptureKind(c.Kind) {
		return fmt.Errorf("kind %q is not one of persistent, runtime, environmental", c.Kind)
	}
	switch c.Status {
	case CaptureProposed:
		if strings.TrimSpace(c.BasedOn) == "" {
			return fmt.Errorf("a proposed capture names the catalog fault it is based on (based_on); one nothing fits is no_match")
		}
		if c.MatchBasis != CaptureMatchSeries && c.MatchBasis != CaptureMatchSeriesClass {
			return fmt.Errorf("match_basis %q is not one of series, series+class", c.MatchBasis)
		}
		if c.Kind == CaptureKindEnvironmental {
			return fmt.Errorf("an environmental failure is not reproducible: it is kept as not_reproducible, not proposed")
		}
	case CaptureNoMatch:
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("a no_match capture says why no catalog fault fits (reason)")
		}
		if c.BasedOn != "" {
			return fmt.Errorf("a no_match capture is based on nothing")
		}
	case CaptureNotReproducible:
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("a not_reproducible capture says because what (reason)")
		}
		if c.BasedOn != "" {
			return fmt.Errorf("a not_reproducible capture is based on nothing: there is nothing to replay")
		}
	default:
		return fmt.Errorf("status %q: a capture is born proposed, no_match or not_reproducible", c.Status)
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
		// A capture never carries a way into the customer's database.
		if looksLikeConnectionString(v) {
			return fmt.Errorf("parameter %q looks like a connection string: a capture holds no credentials or connection strings", k)
		}
	}
	for name, v := range map[string]string{"reason": c.Reason, "fidelity": c.Fidelity, "review_note": c.ReviewNote} {
		if len([]rune(v)) > MaxCaptureTextLen {
			return fmt.Errorf("%s is %d characters, the limit is %d", name, len([]rune(v)), MaxCaptureTextLen)
		}
	}
	return nil
}

// looksLikeConnectionString reports whether a value is, or carries, a database connection string or a credential-bearing URL.
func looksLikeConnectionString(v string) bool {
	l := strings.ToLower(v)
	for _, p := range []string{"postgres://", "postgresql://", "mysql://", "host=", "password=", "passwd=", "sslmode="} {
		if strings.Contains(l, p) {
			return true
		}
	}
	return false
}

// CaptureStore persists CapturedFaults. It shares the audit Store's connection.
type CaptureStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewCaptureStore creates the captured_faults table (if absent).
func NewCaptureStore(db *rebindDB, isPostgres bool) (*CaptureStore, error) {
	s := &CaptureStore{db: db, isPostgres: isPostgres}
	if err := s.createSchema(); err != nil {
		return nil, fmt.Errorf("create captured_faults schema: %w", err)
	}
	return s, nil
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
    kind            TEXT NOT NULL,
    status          TEXT NOT NULL,
    reason          TEXT,
    based_on        TEXT,
    match_basis     TEXT,
    params_json     TEXT,
    evidence_json   TEXT,
    fidelity        TEXT,
    proposed_by     TEXT,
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
	q := rebind(s.isPostgres, `INSERT INTO captured_faults
		(capture_id, incident_id, entry_run_id, series_id, target_key, attribution, origin, hops_json, kind, status, reason,
		 based_on, match_basis, params_json, evidence_json, fidelity, proposed_by, proposed_at, audit_event_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := s.db.Exec(q,
		c.CaptureID, c.IncidentID, c.EntryRunID, c.SeriesID, c.TargetKey, c.Attribution, c.Origin, string(hops), c.Kind, c.Status, c.Reason,
		c.BasedOn, c.MatchBasis, string(params), string(ev), c.Fidelity, c.ProposedBy, c.ProposedAt.UTC().Format(time.RFC3339), c.AuditEventID,
	)
	if err != nil {
		if isUniqueViolation(err) {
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

const captureCols = `capture_id, incident_id, entry_run_id, series_id, target_key, attribution, origin, hops_json, kind, status, reason,
	based_on, match_basis, params_json, evidence_json, fidelity, proposed_by, proposed_at, reviewed_by, reviewed_at, review_note,
	audit_event_id`

func scanCapture(sc drillScanner) (CapturedFault, error) {
	var c CapturedFault
	var incident, series, target, attr, origin, hops, reason, basedOn, basis, params, ev, fid, by, revBy, revAt, revNote, evID sql.NullString
	var proposed string
	if err := sc.Scan(&c.CaptureID, &incident, &c.EntryRunID, &series, &target, &attr, &origin, &hops, &c.Kind, &c.Status, &reason,
		&basedOn, &basis, &params, &ev, &fid, &by, &proposed, &revBy, &revAt, &revNote, &evID); err != nil {
		return CapturedFault{}, err
	}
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
	if decision != CaptureApproved && decision != CaptureRejected {
		return CapturedFault{}, fmt.Errorf("decision %q is not approved or rejected", decision)
	}
	if strings.TrimSpace(by) == "" {
		return CapturedFault{}, fmt.Errorf("a review is by a named person")
	}
	if n := len([]rune(note)); n > MaxCaptureTextLen {
		return CapturedFault{}, fmt.Errorf("review note is %d characters, the limit is %d", n, MaxCaptureTextLen)
	}
	res, err := s.db.Exec(rebind(s.isPostgres, `UPDATE captured_faults SET status = ?, reviewed_by = ?, reviewed_at = ?, review_note = ?
		WHERE capture_id = ? AND status = ?`), decision, by, time.Now().UTC().Format(time.RFC3339), note, captureID, CaptureProposed)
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

// SetAuditEventID records the ID of the event written for a capture (or its latest review). The event is written first for a new
// capture, so Save carries the ID; a review writes its event after the update, which is why this exists.
func (s *CaptureStore) SetAuditEventID(captureID, eventID string) error {
	_, err := s.db.Exec(rebind(s.isPostgres, `UPDATE captured_faults SET audit_event_id = ? WHERE capture_id = ?`), eventID, captureID)
	return err
}
