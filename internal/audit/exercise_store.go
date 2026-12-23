package audit

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// An exercise is what a test run on a verified clone leaves behind: which fault ran, on which target, under which license, what
// came of it, and how long the timed hops took. It is NOT proof of anything about the target. The proof that a target is a clone
// is a restore drill (DrillRecord), written only by a restore verification, and the license reads nothing but drills. An exercise
// CONSUMES that proof and points at it, so nothing a harness writes can ever license a later run (docs/FAULTTEST.md 4.1).

// EventTypeExercise is emitted once per recorded exercise. The event is hash-covered and carries the full ExerciseRecord.
const EventTypeExercise EventType = "exercise"

// Exercise kinds. A closed list: a failover or promote drill (HA/DR) will be another kind with its own hops.
const (
	ExerciseKindFaulttest = "faulttest"
)

// Exercise outcomes. A license refusal is not one of them: nothing ran, so nothing is recorded.
const (
	ExerciseCompleted    = "completed"    // the fault was injected, the agent ran, the result was evaluated
	ExerciseFaultFailed  = "fault_failed" // the harness could not inject the fault or evaluate the run
	ExerciseAgentFailed  = "agent_failed" // the agent did not diagnose or remediate
	ExerciseInconclusive = "inconclusive"
)

// How an exercise was allowed to run.
const (
	ExerciseLicenseDrill  = "drill"  // a verified drill shows the target is a clone: LicenseDrillID names it
	ExerciseLicenseExempt = "exempt" // the target is aiHelpDesk's own disposable test database
)

// Why a target was exempt from the license. Mirrors the harness's two exemptions.
const (
	ExerciseExemptLabTag = "lab-tag"
	ExerciseExemptAutoDB = "auto-db"
)

// ExerciseHop is one timed step of the run: a remediation playbook run, by series.
type ExerciseHop struct {
	// SeriesID is the playbook series of the run (pbs_pgbackrest_pitr_remediate, ...). Whether a hop is a RESTORE, and so
	// comparable with a real one, is decided by the series when the record is read, not by anything the writer says.
	SeriesID string `json:"series_id"`
	// RunID is the playbook run (plr_*). The server reads the run itself and checks the series and the duration against it.
	RunID           string `json:"run_id"`
	Outcome         string `json:"outcome,omitempty"` // the run's outcome, as the server read it
	DurationSeconds int64  `json:"duration_seconds"`
	DurationSource  string `json:"duration_source"` // always "observed": the harness read the run's own start and finish
}

// ExerciseRecord is one exercise. It is immutable.
type ExerciseRecord struct {
	ExerciseID string `json:"exercise_id"`
	Kind       string `json:"kind"`
	// RunID is the faulttest run, the id its report and audit events carry.
	RunID       string `json:"run_id,omitempty"`
	FaultID     string `json:"fault_id"`
	FaultImpact string `json:"fault_impact,omitempty"`

	// What it ran on. The endpoint is host:port, never credentials.
	TargetKey      string `json:"target_key,omitempty"`
	TargetEndpoint string `json:"target_endpoint,omitempty"`
	TargetSystemID string `json:"target_system_id,omitempty"`

	// How it was allowed to run. With License "drill" the server checks that the drill is on record, counted, current, and names
	// this target as its clone.
	License          string `json:"license"`
	LicenseDrillID   string `json:"license_drill_id,omitempty"`
	LicenseExemptWhy string `json:"license_exempt_why,omitempty"`

	Outcome    string        `json:"outcome"`
	StartedAt  time.Time     `json:"started_at,omitempty"`
	FinishedAt time.Time     `json:"finished_at,omitempty"`
	Hops       []ExerciseHop `json:"hops,omitempty"`

	RecordedBy string    `json:"recorded_by,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
	// AuditEventID is the hash-covered exercise event written for this record; the table is the query path, the event the authority.
	AuditEventID string `json:"audit_event_id,omitempty"`
}

// ExerciseQuery filters ListExercises. Zero values do not filter.
type ExerciseQuery struct {
	FaultID        string
	TargetSystemID string
	Kind           string
	Outcome        string
	License        string
	LicenseDrillID string
	Since          time.Time // finished_at (recorded_at when unknown) at or after
	Limit          int       // default 100
}

// ExerciseStore persists ExerciseRecords. It shares the audit Store's connection.
type ExerciseStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewExerciseStore creates the exercises table (if absent).
func NewExerciseStore(db *rebindDB, isPostgres bool) (*ExerciseStore, error) {
	s := &ExerciseStore{db: db, isPostgres: isPostgres}
	if err := s.createSchema(); err != nil {
		return nil, fmt.Errorf("create exercises schema: %w", err)
	}
	return s, nil
}

func (s *ExerciseStore) createSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS exercises (
    exercise_id         TEXT PRIMARY KEY,
    kind                TEXT NOT NULL,
    run_id              TEXT,
    fault_id            TEXT NOT NULL,
    fault_impact        TEXT,
    target_key          TEXT,
    target_endpoint     TEXT,
    target_system_id    TEXT,
    license             TEXT NOT NULL,
    license_drill_id    TEXT,
    license_exempt_why  TEXT,
    outcome             TEXT NOT NULL,
    started_at          TEXT,
    finished_at         TEXT,
    hops_json           TEXT,
    recorded_by         TEXT,
    recorded_at         TEXT NOT NULL,
    audit_event_id      TEXT
)`,
		`CREATE INDEX IF NOT EXISTS idx_exercises_fault ON exercises(fault_id, finished_at)`,
		`CREATE INDEX IF NOT EXISTS idx_exercises_system ON exercises(target_system_id, finished_at)`,
		`CREATE INDEX IF NOT EXISTS idx_exercises_drill ON exercises(license_drill_id)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// NewExerciseID returns a fresh exercise ID ("exr_" + 8 hex).
func NewExerciseID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "exr_" + hex.EncodeToString(b)
}

func validExerciseKind(k string) bool { return k == ExerciseKindFaulttest }

func validExerciseOutcome(o string) bool {
	switch o {
	case ExerciseCompleted, ExerciseFaultFailed, ExerciseAgentFailed, ExerciseInconclusive:
		return true
	}
	return false
}

// Validate checks a record before it is stored. It does not need the database, and does not check the license or the hops
// against what is on record: that is the server's, which has the drills and the runs (cmd/auditd).
func (e ExerciseRecord) Validate() error {
	if strings.TrimSpace(e.FaultID) == "" {
		return fmt.Errorf("fault_id is required")
	}
	if !validExerciseKind(e.Kind) {
		return fmt.Errorf("kind %q is not one of %s", e.Kind, ExerciseKindFaulttest)
	}
	if !validExerciseOutcome(e.Outcome) {
		return fmt.Errorf("outcome %q is not one of completed, fault_failed, agent_failed, inconclusive", e.Outcome)
	}
	switch e.License {
	case ExerciseLicenseDrill:
		if strings.TrimSpace(e.LicenseDrillID) == "" {
			return fmt.Errorf("license %q needs license_drill_id: the drill that showed the target is a clone", ExerciseLicenseDrill)
		}
		if strings.TrimSpace(e.TargetEndpoint) == "" || strings.TrimSpace(e.TargetSystemID) == "" {
			return fmt.Errorf("license %q needs target_endpoint and target_system_id, to be checked against the drill", ExerciseLicenseDrill)
		}
		if e.LicenseExemptWhy != "" {
			return fmt.Errorf("license_exempt_why is for an exempt exercise, not one licensed by a drill")
		}
	case ExerciseLicenseExempt:
		if e.LicenseExemptWhy != ExerciseExemptLabTag && e.LicenseExemptWhy != ExerciseExemptAutoDB {
			return fmt.Errorf("license %q needs license_exempt_why: %s or %s", ExerciseLicenseExempt, ExerciseExemptLabTag, ExerciseExemptAutoDB)
		}
		if e.LicenseDrillID != "" {
			return fmt.Errorf("license_drill_id is for an exercise licensed by a drill, not an exempt one")
		}
	default:
		return fmt.Errorf("license %q is not one of %s, %s", e.License, ExerciseLicenseDrill, ExerciseLicenseExempt)
	}
	if !e.StartedAt.IsZero() && !e.FinishedAt.IsZero() && e.FinishedAt.Before(e.StartedAt) {
		return fmt.Errorf("finished_at is before started_at")
	}
	for i, h := range e.Hops {
		switch {
		case strings.TrimSpace(h.SeriesID) == "":
			return fmt.Errorf("hops[%d]: series_id is required", i)
		case strings.TrimSpace(h.RunID) == "":
			return fmt.Errorf("hops[%d]: run_id is required: the duration is read from that run, not taken from the writer", i)
		case h.DurationSeconds < 0:
			return fmt.Errorf("hops[%d]: duration_seconds cannot be negative", i)
		case h.DurationSource != DrillDurationObserved:
			return fmt.Errorf("hops[%d]: duration_source must be %q: a hop is timed from its run, never reported", i, DrillDurationObserved)
		}
	}
	return nil
}

// Save validates and inserts an exercise record. An empty ExerciseID is generated and an empty RecordedAt is set to now. Saving
// an existing ExerciseID is an error: records are immutable.
func (s *ExerciseStore) Save(e ExerciseRecord) (ExerciseRecord, error) {
	if e.ExerciseID == "" {
		e.ExerciseID = NewExerciseID()
	}
	if e.RecordedAt.IsZero() {
		e.RecordedAt = time.Now().UTC()
	}
	if err := e.Validate(); err != nil {
		return ExerciseRecord{}, err
	}
	hops, _ := json.Marshal(e.Hops)
	q := rebind(s.isPostgres, `INSERT INTO exercises
		(exercise_id, kind, run_id, fault_id, fault_impact, target_key, target_endpoint, target_system_id,
		 license, license_drill_id, license_exempt_why, outcome, started_at, finished_at, hops_json,
		 recorded_by, recorded_at, audit_event_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := s.db.Exec(q,
		e.ExerciseID, e.Kind, e.RunID, e.FaultID, e.FaultImpact, e.TargetKey, e.TargetEndpoint, e.TargetSystemID,
		e.License, e.LicenseDrillID, e.LicenseExemptWhy, e.Outcome, tsText(e.StartedAt), tsText(e.FinishedAt), string(hops),
		e.RecordedBy, e.RecordedAt.UTC().Format(time.RFC3339), e.AuditEventID,
	)
	if err != nil {
		return ExerciseRecord{}, fmt.Errorf("save exercise: %w", err)
	}
	return e, nil
}

const exerciseCols = `exercise_id, kind, run_id, fault_id, fault_impact, target_key, target_endpoint, target_system_id,
	license, license_drill_id, license_exempt_why, outcome, started_at, finished_at, hops_json,
	recorded_by, recorded_at, audit_event_id`

func scanExercise(sc drillScanner) (ExerciseRecord, error) {
	var e ExerciseRecord
	var runID, impact, tKey, tEP, tSys, drill, why, started, finished, hops, by, evID sql.NullString
	var recorded string
	if err := sc.Scan(&e.ExerciseID, &e.Kind, &runID, &e.FaultID, &impact, &tKey, &tEP, &tSys,
		&e.License, &drill, &why, &e.Outcome, &started, &finished, &hops,
		&by, &recorded, &evID); err != nil {
		return ExerciseRecord{}, err
	}
	e.RunID, e.FaultImpact = runID.String, impact.String
	e.TargetKey, e.TargetEndpoint, e.TargetSystemID = tKey.String, tEP.String, tSys.String
	e.LicenseDrillID, e.LicenseExemptWhy = drill.String, why.String
	e.StartedAt, _ = time.Parse(time.RFC3339, started.String)
	e.FinishedAt, _ = time.Parse(time.RFC3339, finished.String)
	e.RecordedBy, e.AuditEventID = by.String, evID.String
	e.RecordedAt, _ = time.Parse(time.RFC3339, recorded)
	if hops.String != "" {
		_ = json.Unmarshal([]byte(hops.String), &e.Hops)
	}
	return e, nil
}

// ErrExerciseNotFound is returned by Get for an unknown exercise ID.
var ErrExerciseNotFound = fmt.Errorf("exercise not found")

// Get returns one exercise by ID.
func (s *ExerciseStore) Get(exerciseID string) (ExerciseRecord, error) {
	row := s.db.QueryRow(rebind(s.isPostgres, `SELECT `+exerciseCols+` FROM exercises WHERE exercise_id = ?`), exerciseID)
	e, err := scanExercise(row)
	if err == sql.ErrNoRows {
		return ExerciseRecord{}, ErrExerciseNotFound
	}
	return e, err
}

// UsingRun returns the exercise that already has the playbook run as one of its hops, or nil. A run is one restore: counted in
// two exercises it would be two samples of the same restore, so the server refuses the second.
func (s *ExerciseStore) UsingRun(runID string) (*ExerciseRecord, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, nil
	}
	// The LIKE only narrows the candidates (an underscore in it matches any character); the check is exact.
	rows, err := s.db.Query(rebind(s.isPostgres, `SELECT `+exerciseCols+` FROM exercises WHERE hops_json LIKE ?`),
		`%"run_id":"`+runID+`"%`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanExercise(rows)
		if err != nil {
			return nil, err
		}
		for _, h := range e.Hops {
			if h.RunID == runID {
				return &e, nil
			}
		}
	}
	return nil, rows.Err()
}

// List returns exercises matching the query, newest first (by finished_at, then recorded_at).
func (s *ExerciseStore) List(q ExerciseQuery) ([]ExerciseRecord, error) {
	var where []string
	var args []any
	add := func(col, v string) {
		if v != "" {
			where = append(where, col+" = ?")
			args = append(args, v)
		}
	}
	add("fault_id", q.FaultID)
	add("target_system_id", q.TargetSystemID)
	add("kind", q.Kind)
	add("outcome", q.Outcome)
	add("license", q.License)
	add("license_drill_id", q.LicenseDrillID)
	if !q.Since.IsZero() {
		where = append(where, "COALESCE(finished_at, recorded_at) >= ?")
		args = append(args, q.Since.UTC().Format(time.RFC3339))
	}
	query := `SELECT ` + exerciseCols + ` FROM exercises`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	query += " ORDER BY COALESCE(finished_at, recorded_at) DESC, recorded_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(rebind(s.isPostgres, query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExerciseRecord
	for rows.Next() {
		e, err := scanExercise(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
