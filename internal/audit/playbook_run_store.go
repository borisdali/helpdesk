package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Playbook run outcome constants.
//
// A run that finishes with FINDINGS and no hand-off is one of three, by what
// it did rather than what it said (v0.32): resolved (a remediation playbook
// whose own trace shows a write/destructive tool call that succeeded, or a
// triage that found nothing to fix), diagnosed (a triage playbook that
// concluded and handed nothing on: a human decides what's next), no_action
// (a remediation playbook that changed nothing, e.g. its precondition
// failed). Until v0.32 all three were "resolved", so a remediation that
// stopped at its own precondition with the database still down read the
// same as one that fixed it.
const (
	OutcomeResolved          = "resolved"
	OutcomeDiagnosed         = "diagnosed"
	OutcomeNoAction          = "no_action"
	OutcomeEscalated         = "escalated"
	OutcomeTransitioned      = "transitioned" // triage handed off to a remediation playbook in the same series
	OutcomeAbandoned         = "abandoned"
	OutcomeUnknown           = "unknown"
	OutcomeGatePending       = "gate_pending" // triage complete, waiting for operator gate acknowledgment
	OutcomeEscalatedResolved = "escalated+resolved"
)

// PlaybookRun records a single execution of a playbook.
type PlaybookRun struct {
	RunID            string            `json:"run_id"`
	PlaybookID       string            `json:"playbook_id"`
	SeriesID         string            `json:"series_id"`
	ExecutionMode    string            `json:"execution_mode"`              // "fleet" | "agent"
	Outcome          string            `json:"outcome"`                     // "resolved" | "escalated" | "abandoned" | "unknown"
	EscalatedTo      string            `json:"escalated_to,omitempty"`      // series_id for true out-of-scope escalations (ESCALATE_TO)
	TransitionedTo   string            `json:"transitioned_to,omitempty"`   // series_id for same-domain triage→remediation transitions (TRANSITION_TO)
	FindingsSummary  string            `json:"findings_summary,omitempty"`  // agent summary at handoff
	DiagnosticReport *DiagnosticReport `json:"diagnostic_report,omitempty"` // structured hypotheses when agent emits HYPOTHESIS_N: lines
	ContextID        string            `json:"context_id,omitempty"`        // A2A session ID
	ConnectionString string            `json:"connection_string,omitempty"` // target DB/service; forwarded to chained runs
	Namespace        string            `json:"namespace,omitempty"`         // target K8s namespace; forwarded to chained runs, analogous to ConnectionString for non-DB agents
	Purpose          string            `json:"purpose,omitempty"`           // declared purpose (diagnostic, remediation, ...); forwarded to chained runs, analogous to ConnectionString
	TraceID          string            `json:"trace_id,omitempty"`          // X-Trace-ID of the originating request; links to audit events
	AgentTranscript  string            `json:"agent_transcript,omitempty"`  // full RAW agent response text (before signal-line stripping) — the chain-of-thought narrative
	SawSignalLine    bool              `json:"saw_signal_line,omitempty"`   // true iff the agent's raw response had a TRANSITION_TO:/ESCALATE_TO: line at all, regardless of its resolved value — see agentEscalation.SawSignalLine in cmd/gateway
	GateReason       string            `json:"gate_reason,omitempty"`       // "+"-joined force-gate reasons (low_confidence/objective_evidence:<signal>/trust_not_earned) when this run's outcome is gate_pending via the in-loop force-gate; empty for the fallback gate (no comparable reason) or a non-gated outcome
	PriorRunID       string            `json:"prior_run_id,omitempty"`      // triage run_id that preceded this remediation run
	EntryRunID       string            `json:"entry_run_id,omitempty"`      // the genuine entry-point run_id for this run's whole chain — itself, if PriorRunID is empty; inherited from the prior run otherwise. Lets any hop resolve its incidents-table row (keyed by entry_run_id) without walking the prior_run_id chain at read time. See closeIncidentRecord in cmd/gateway/playbooks.go.
	TriggerContext   string            `json:"trigger_context,omitempty"`   // original alert text or context that initiated the run
	RecoveryTarget   string            `json:"recovery_target,omitempty"`   // point-in-time recovery target a human supplied, "time=<RFC3339>" or "lsn=<X/Y>" (FormatRecoveryTarget); inherited by chained runs and immutable once set
	Operator         string            `json:"operator"`
	StartedAt        time.Time         `json:"started_at"`
	CompletedAt      time.Time         `json:"completed_at,omitempty"`
}

// PlaybookRunStats summarises run history for a playbook series.
type PlaybookRunStats struct {
	SeriesID       string  `json:"series_id"`
	TotalRuns      int     `json:"total_runs"`
	Resolved       int     `json:"resolved"`
	Escalated      int     `json:"escalated"`
	Abandoned      int     `json:"abandoned"`
	EscalationRate float64 `json:"escalation_rate"` // escalated / total_runs
	ResolutionRate float64 `json:"resolution_rate"` // resolved / total_runs
	LastRunAt      string  `json:"last_run_at,omitempty"`
	// Accuracy fields — populated when feedback is available (FeedbackCount > 0).
	// FeedbackCount is the total across at_gate and post_incident.
	FeedbackCount int     `json:"feedback_count"`
	CorrectCount  int     `json:"correct_count"`
	AccuracyRate  float64 `json:"accuracy_rate"` // correct_count / feedback_count; 0 when no feedback

	AtGateCount              int     `json:"at_gate_count"`
	AtGateCorrect            int     `json:"at_gate_correct"`
	AtGateAccuracyRate       float64 `json:"at_gate_accuracy_rate,omitempty"`
	PostIncidentCount        int     `json:"post_incident_count"`
	PostIncidentCorrect      int     `json:"post_incident_correct"`
	PostIncidentAccuracyRate float64 `json:"post_incident_accuracy_rate,omitempty"`

	// Remediation feedback fields — populated when remediation feedback exists.
	RemediationFeedbackCount       int     `json:"remediation_feedback_count"`
	RemediationCorrectCount        int     `json:"remediation_correct_count"`
	RemediationAccuracyRate        float64 `json:"remediation_accuracy_rate,omitempty"`
	RemediationAtGateCount         int     `json:"remediation_at_gate_count"`
	RemediationAtGateCorrect       int     `json:"remediation_at_gate_correct"`
	RemediationPostIncidentCount   int     `json:"remediation_post_incident_count"`
	RemediationPostIncidentCorrect int     `json:"remediation_post_incident_correct"`

	// Efficiency metrics — populated by joining playbook_run_steps and completed_at.
	AvgStepCount    float64 `json:"avg_step_count,omitempty"`    // mean steps per run; 0 when no step data
	AvgRecoverySecs float64 `json:"avg_recovery_secs,omitempty"` // mean wall-clock seconds for completed runs
}

// PlaybookVersionStats summarises run history broken down by playbook version.
// Each row represents one version of a series, ordered by version string.
type PlaybookVersionStats struct {
	SeriesID            string  `json:"series_id"`
	PlaybookID          string  `json:"playbook_id"`  // ID of the playbook version (for vault diff)
	OriginTrace         string  `json:"origin_trace"` // trace/run that generated this version; empty for manual/system
	Version             string  `json:"version"`
	IsActive            bool    `json:"is_active"` // currently active version for this series
	TotalRuns           int     `json:"total_runs"`
	Resolved            int     `json:"resolved"`
	ResolutionRate      float64 `json:"resolution_rate"` // resolved / total_runs; 0 when no runs
	Transitioned        int     `json:"transitioned"`
	TransitionRate      float64 `json:"transition_rate"` // transitioned / total_runs; meaningful for triage series
	Escalated           int     `json:"escalated"`
	EscalationRate      float64 `json:"escalation_rate"`       // escalated / total_runs; meaningful for triage series that cross domain
	AvgStepCount        float64 `json:"avg_step_count"`        // average steps per run; 0 when no step data
	AvgRecoverySecs     float64 `json:"avg_recovery_secs"`     // average wall-clock seconds for completed runs; 0 when no data
	AvgDiagnosisScore   float64 `json:"avg_diagnosis_score"`   // average diagnosis_score; 0 when no eval data
	DiagEvalCount       int     `json:"diag_eval_count"`       // number of runs with diagnosis scores
	AvgRemediationScore float64 `json:"avg_remediation_score"` // average remediation_score; 0 when no remediation data
	RemedEvalCount      int     `json:"remed_eval_count"`      // number of runs with non-zero remediation scores

	// Human remediation feedback — approach appropriateness verdict from operators.
	RemFeedbackCount int     `json:"rem_feedback_count"` // runs with remediation feedback
	RemFeedbackRate  float64 `json:"rem_feedback_rate"`  // fraction rated appropriate; 0 when no feedback

	// Judge accountability — verdict recorded by vault diff on this draft.
	JudgeVerdict string `json:"judge_verdict,omitempty"`
	JudgeModel   string `json:"judge_model,omitempty"`
	JudgeAt      string `json:"judge_at,omitempty"`
}

// PlaybookRunStore persists playbook execution records.
type PlaybookRunStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewPlaybookRunStore creates the playbook_runs table (if absent) and returns a
// ready-to-use PlaybookRunStore.
func NewPlaybookRunStore(db *rebindDB, isPostgres bool) (*PlaybookRunStore, error) {
	s := &PlaybookRunStore{db: db, isPostgres: isPostgres}
	if err := s.createSchema(); err != nil {
		return nil, fmt.Errorf("create playbook_run schema: %w", err)
	}
	return s, nil
}

func (s *PlaybookRunStore) createSchema() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS playbook_runs (
    run_id             TEXT     NOT NULL PRIMARY KEY,
    playbook_id        TEXT     NOT NULL,
    series_id          TEXT     NOT NULL,
    execution_mode     TEXT     NOT NULL DEFAULT 'fleet',
    outcome            TEXT     NOT NULL DEFAULT 'unknown',
    escalated_to       TEXT     NOT NULL DEFAULT '',
    findings_summary   TEXT     NOT NULL DEFAULT '',
    diagnostic_report  TEXT     NOT NULL DEFAULT '',
    context_id         TEXT     NOT NULL DEFAULT '',
    operator           TEXT     NOT NULL DEFAULT '',
    started_at         TEXT     NOT NULL,
    completed_at       TEXT     NOT NULL DEFAULT ''
)`)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_playbook_runs_series_time
    ON playbook_runs(series_id, started_at)`)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_playbook_runs_playbook
    ON playbook_runs(playbook_id)`)
	if err != nil {
		return err
	}
	return s.migrate()
}

// migrate applies additive schema changes to existing databases.
// Each ALTER TABLE is swallowed if the column already exists (idempotent).
func (s *PlaybookRunStore) migrate() error {
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"diagnostic_report", `ALTER TABLE playbook_runs ADD COLUMN diagnostic_report TEXT NOT NULL DEFAULT ''`},
		{"transitioned_to", `ALTER TABLE playbook_runs ADD COLUMN transitioned_to TEXT NOT NULL DEFAULT ''`},
		{"connection_string", `ALTER TABLE playbook_runs ADD COLUMN connection_string TEXT NOT NULL DEFAULT ''`},
		{"trace_id", `ALTER TABLE playbook_runs ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''`},
		{"agent_transcript", `ALTER TABLE playbook_runs ADD COLUMN agent_transcript TEXT NOT NULL DEFAULT ''`},
		{"prior_run_id", `ALTER TABLE playbook_runs ADD COLUMN prior_run_id TEXT NOT NULL DEFAULT ''`},
		{"entry_run_id", `ALTER TABLE playbook_runs ADD COLUMN entry_run_id TEXT NOT NULL DEFAULT ''`},
		{"trigger_context", `ALTER TABLE playbook_runs ADD COLUMN trigger_context TEXT NOT NULL DEFAULT ''`},
		{"namespace", `ALTER TABLE playbook_runs ADD COLUMN namespace TEXT NOT NULL DEFAULT ''`},
		{"purpose", `ALTER TABLE playbook_runs ADD COLUMN purpose TEXT NOT NULL DEFAULT ''`},
		{"recovery_target", `ALTER TABLE playbook_runs ADD COLUMN recovery_target TEXT NOT NULL DEFAULT ''`},
		{"saw_signal_line", `ALTER TABLE playbook_runs ADD COLUMN saw_signal_line INTEGER NOT NULL DEFAULT 0`},
		{"gate_reason", `ALTER TABLE playbook_runs ADD COLUMN gate_reason TEXT NOT NULL DEFAULT ''`},
	} {
		if _, err := s.db.Exec(col.ddl); err != nil {
			// SQLite says "duplicate column name: X"; Postgres says
			// "column X of relation ... already exists". Accept both.
			if !containsAny(err.Error(), "duplicate column", "already exists") {
				return fmt.Errorf("migrate playbook_runs.%s: %w", col.name, err)
			}
		}
	}
	_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_playbook_runs_trace
    ON playbook_runs(trace_id)`)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("migrate idx_playbook_runs_trace: %w", err)
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_playbook_runs_prior
    ON playbook_runs(prior_run_id)`)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("migrate idx_playbook_runs_prior: %w", err)
	}
	return nil
}

// Record inserts a new PlaybookRun. RunID is generated if empty.
func (s *PlaybookRunStore) Record(ctx context.Context, r *PlaybookRun) error {
	if r.RunID == "" {
		r.RunID = "plr_" + uuid.New().String()[:8]
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now().UTC()
	}
	outcome := r.Outcome
	if outcome == "" {
		outcome = "unknown"
	}
	// Default EntryRunID when the caller left it unset: a genuine entry point
	// (no PriorRunID) is its own entry run; a chained hop whose caller didn't
	// explicitly inherit the prior run's EntryRunID falls back to PriorRunID
	// itself — correct for a 2-hop chain, and better than leaving it empty
	// for a longer chain, but callers creating a continuation run should
	// inherit the prior run's own EntryRunID (see recordPlaybookRunStart in
	// cmd/gateway/playbooks.go) rather than rely on this fallback.
	if r.EntryRunID == "" {
		if r.PriorRunID == "" {
			r.EntryRunID = r.RunID
		} else {
			r.EntryRunID = r.PriorRunID
		}
	}
	diagJSON := marshalDiagnosticReport(r.DiagnosticReport)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO playbook_runs
		    (run_id, playbook_id, series_id, execution_mode, outcome,
		     escalated_to, transitioned_to, findings_summary, diagnostic_report,
		     context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, trigger_context, recovery_target,
		     operator, started_at, completed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RunID, r.PlaybookID, r.SeriesID, r.ExecutionMode, outcome,
		r.EscalatedTo, r.TransitionedTo, r.FindingsSummary, diagJSON,
		r.ContextID, r.ConnectionString, r.Namespace, r.Purpose, r.TraceID, r.PriorRunID, r.EntryRunID, r.TriggerContext, r.RecoveryTarget,
		r.Operator,
		r.StartedAt.UTC().Format("2006-01-02 15:04:05"),
		formatNullableTime(r.CompletedAt),
	)
	return err
}

// Update sets outcome, escalated_to, transitioned_to, findings_summary, diagnostic_report,
// agent_transcript, and completed_at for an existing run. Used when the agent session concludes.
// traceID, when non-empty, updates the run's trace_id (the agent's own X-Trace-ID from the
// response — distinct from the request trace ID stored at run start).
func (s *PlaybookRunStore) Update(ctx context.Context, runID, outcome, escalatedTo, transitionedTo, findingsSummary, agentTranscript, traceID string, report *DiagnosticReport, sawSignalLine bool, gateReason string) error {
	diagJSON := marshalDiagnosticReport(report)
	sawSignalLineInt := 0
	if sawSignalLine {
		sawSignalLineInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE playbook_runs
		 SET outcome = ?, escalated_to = ?, transitioned_to = ?, findings_summary = ?,
		     diagnostic_report = ?, agent_transcript = ?, saw_signal_line = ?, gate_reason = ?, completed_at = ?,
		     trace_id = CASE WHEN ? != '' THEN ? ELSE trace_id END
		 WHERE run_id = ?`,
		outcome, escalatedTo, transitionedTo, findingsSummary, diagJSON, agentTranscript, sawSignalLineInt, gateReason,
		time.Now().UTC().Format("2006-01-02 15:04:05"),
		traceID, traceID,
		runID,
	)
	return err
}

// Stats returns aggregated run statistics for a playbook series.
func (s *PlaybookRunStore) Stats(ctx context.Context, seriesID string) (*PlaybookRunStats, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT
		    COUNT(*)                                                        AS total,
		    COALESCE(SUM(CASE WHEN outcome = 'resolved'  THEN 1 ELSE 0 END), 0) AS resolved,
		    COALESCE(SUM(CASE WHEN outcome = 'escalated' THEN 1 ELSE 0 END), 0) AS escalated,
		    COALESCE(SUM(CASE WHEN outcome = 'abandoned' THEN 1 ELSE 0 END), 0) AS abandoned,
		    MAX(started_at)                                                 AS last_run_at
		FROM playbook_runs
		WHERE series_id = ?`, seriesID)

	var total, resolved, escalated, abandoned int
	var lastRunAt sql.NullString
	if err := row.Scan(&total, &resolved, &escalated, &abandoned, &lastRunAt); err != nil {
		return nil, err
	}

	st := &PlaybookRunStats{
		SeriesID:  seriesID,
		TotalRuns: total,
		Resolved:  resolved,
		Escalated: escalated,
		Abandoned: abandoned,
	}
	if total > 0 {
		st.ResolutionRate = float64(resolved) / float64(total)
		st.EscalationRate = float64(escalated) / float64(total)
	}
	if lastRunAt.Valid && lastRunAt.String != "" {
		if t, err := time.Parse("2006-01-02 15:04:05", lastRunAt.String); err == nil {
			st.LastRunAt = t.UTC().Format(time.RFC3339)
		} else {
			st.LastRunAt = lastRunAt.String
		}
	}
	_ = s.augmentEfficiencyStats(ctx, map[string]*PlaybookRunStats{seriesID: st})
	return st, nil
}

// StatsBatch returns stats for multiple series IDs in one query.
func (s *PlaybookRunStore) StatsBatch(ctx context.Context, seriesIDs []string) (map[string]*PlaybookRunStats, error) {
	if len(seriesIDs) == 0 {
		return map[string]*PlaybookRunStats{}, nil
	}

	placeholders := strings.Repeat("?,", len(seriesIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(seriesIDs))
	for i, id := range seriesIDs {
		args[i] = id
	}

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT
		    series_id,
		    COUNT(*)                                              AS total,
		    SUM(CASE WHEN outcome = 'resolved'  THEN 1 ELSE 0 END) AS resolved,
		    SUM(CASE WHEN outcome = 'escalated' THEN 1 ELSE 0 END) AS escalated,
		    SUM(CASE WHEN outcome = 'abandoned' THEN 1 ELSE 0 END) AS abandoned,
		    MAX(started_at)                                       AS last_run_at
		FROM playbook_runs
		WHERE series_id IN (%s)
		GROUP BY series_id`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]*PlaybookRunStats, len(seriesIDs))
	for rows.Next() {
		var st PlaybookRunStats
		var lastRunAt sql.NullString
		if err := rows.Scan(&st.SeriesID, &st.TotalRuns, &st.Resolved, &st.Escalated, &st.Abandoned, &lastRunAt); err != nil {
			return nil, err
		}
		if st.TotalRuns > 0 {
			st.ResolutionRate = float64(st.Resolved) / float64(st.TotalRuns)
			st.EscalationRate = float64(st.Escalated) / float64(st.TotalRuns)
		}
		if lastRunAt.Valid && lastRunAt.String != "" {
			if t, err := time.Parse("2006-01-02 15:04:05", lastRunAt.String); err == nil {
				st.LastRunAt = t.UTC().Format(time.RFC3339)
			} else {
				st.LastRunAt = lastRunAt.String
			}
		}
		result[st.SeriesID] = &st
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = s.augmentEfficiencyStats(ctx, result)
	return result, nil
}

// GetByRunID returns a single PlaybookRun by its run_id.
// Returns sql.ErrNoRows if not found.
func (s *PlaybookRunStore) GetByRunID(ctx context.Context, runID string) (*PlaybookRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT run_id, playbook_id, series_id, execution_mode, outcome,
		       escalated_to, transitioned_to, findings_summary, diagnostic_report,
		       context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, agent_transcript,
		       saw_signal_line, gate_reason, trigger_context, recovery_target, operator, started_at, completed_at
		FROM playbook_runs
		WHERE run_id = ?`, runID)
	return scanPlaybookRun(row)
}

// ListByPlaybook returns runs for a specific playbook_id, most recent first.
func (s *PlaybookRunStore) ListByPlaybook(ctx context.Context, playbookID string, limit int) ([]*PlaybookRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT run_id, playbook_id, series_id, execution_mode, outcome,
		       escalated_to, transitioned_to, findings_summary, diagnostic_report,
		       context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, agent_transcript,
		       saw_signal_line, gate_reason, trigger_context, recovery_target, operator, started_at, completed_at
		FROM playbook_runs
		WHERE playbook_id = ?
		ORDER BY started_at DESC
		LIMIT %d`, limit), playbookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPlaybookRuns(rows)
}

// SeriesByEntryRun returns, for each given incident entry run, the series of
// every run of that incident, the entry run itself first (a run with no prior
// run is its own entry run) and then each hop chained from it, without
// duplicates and in the order they started. A run with no series is left out,
// and so is an id that matches nothing. It is one query per batch, not one per
// incident.
func (s *PlaybookRunStore) SeriesByEntryRun(ctx context.Context, entryRunIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	const batch = 200
	for start := 0; start < len(entryRunIDs); start += batch {
		end := start + batch
		if end > len(entryRunIDs) {
			end = len(entryRunIDs)
		}
		ids := entryRunIDs[start:end]
		marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT entry_run_id, series_id
			FROM playbook_runs
			WHERE entry_run_id IN (`+marks+`) AND series_id != ''
			ORDER BY started_at ASC, run_id ASC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entry, series string
			if err := rows.Scan(&entry, &series); err != nil {
				rows.Close()
				return nil, err
			}
			if !slices.Contains(out[entry], series) {
				out[entry] = append(out[entry], series)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// RunSpan is one playbook run of an incident and how long it took: what a
// recovery-time estimate is made from.
type RunSpan struct {
	RunID    string `json:"run_id"`
	SeriesID string `json:"series_id"`
	// PlaybookID is the version of the series the run started with (pb_...), as the run itself
	// recorded it. It is what lets a later reading say which runs used a version, and so whether
	// a version stored in a window had anything to do with a class of incidents.
	PlaybookID string `json:"playbook_id,omitempty"`
	Outcome    string `json:"outcome"`
	// StartedAt and CompletedAt bound the run; CompletedAt is zero while it runs.
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
}

// SpansByEntryRun returns, for each given incident entry run, every run of that
// incident with its series, outcome and times, the entry run first and then each
// hop, in the order they started. A run with no series is left out, and so is an
// id that matches nothing. It is one query per batch, not one per incident.
func (s *PlaybookRunStore) SpansByEntryRun(ctx context.Context, entryRunIDs []string) (map[string][]RunSpan, error) {
	out := map[string][]RunSpan{}
	const batch = 200
	for start := 0; start < len(entryRunIDs); start += batch {
		end := start + batch
		if end > len(entryRunIDs) {
			end = len(entryRunIDs)
		}
		ids := entryRunIDs[start:end]
		marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT entry_run_id, run_id, series_id, playbook_id, outcome, started_at, completed_at
			FROM playbook_runs
			WHERE entry_run_id IN (`+marks+`) AND series_id != ''
			ORDER BY started_at ASC, run_id ASC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entry, startedStr, completedStr string
			var sp RunSpan
			if err := rows.Scan(&entry, &sp.RunID, &sp.SeriesID, &sp.PlaybookID, &sp.Outcome, &startedStr, &completedStr); err != nil {
				rows.Close()
				return nil, err
			}
			sp.StartedAt, sp.CompletedAt = parseFlexTime(startedStr), parseFlexTime(completedStr)
			out[entry] = append(out[entry], sp)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// ListByPriorRunID returns runs whose prior_run_id matches the given triage run_id,
// most recent first. Used to find the remediation run for a given triage run.
func (s *PlaybookRunStore) ListByPriorRunID(ctx context.Context, priorRunID string, limit int) ([]*PlaybookRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT run_id, playbook_id, series_id, execution_mode, outcome,
		       escalated_to, transitioned_to, findings_summary, diagnostic_report,
		       context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, agent_transcript,
		       saw_signal_line, gate_reason, trigger_context, recovery_target, operator, started_at, completed_at
		FROM playbook_runs
		WHERE prior_run_id = ?
		ORDER BY started_at DESC
		LIMIT %d`, limit), priorRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPlaybookRuns(rows)
}

// ListByOutcome returns runs with the given outcome, most recent first.
func (s *PlaybookRunStore) ListBySeriesID(ctx context.Context, seriesID string, limit int) ([]*PlaybookRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT run_id, playbook_id, series_id, execution_mode, outcome,
		       escalated_to, transitioned_to, findings_summary, diagnostic_report,
		       context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, agent_transcript,
		       saw_signal_line, gate_reason, trigger_context, recovery_target, operator, started_at, completed_at
		FROM playbook_runs
		WHERE series_id = ?
		ORDER BY started_at DESC
		LIMIT %d`, limit), seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPlaybookRuns(rows)
}

func (s *PlaybookRunStore) ListByOutcome(ctx context.Context, outcome string, limit int) ([]*PlaybookRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT run_id, playbook_id, series_id, execution_mode, outcome,
		       escalated_to, transitioned_to, findings_summary, diagnostic_report,
		       context_id, connection_string, namespace, purpose, trace_id, prior_run_id, entry_run_id, agent_transcript,
		       saw_signal_line, gate_reason, trigger_context, recovery_target, operator, started_at, completed_at
		FROM playbook_runs
		WHERE outcome = ?
		ORDER BY started_at DESC
		LIMIT %d`, limit), outcome)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPlaybookRuns(rows)
}

func scanPlaybookRuns(rows *sql.Rows) ([]*PlaybookRun, error) {
	var runs []*PlaybookRun
	for rows.Next() {
		r, err := scanPlaybookRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

type playbookRunScanner interface {
	Scan(dest ...any) error
}

func scanPlaybookRun(s playbookRunScanner) (*PlaybookRun, error) {
	var r PlaybookRun
	var startedStr, completedStr, diagJSON string
	var sawSignalLineInt int
	if err := s.Scan(
		&r.RunID, &r.PlaybookID, &r.SeriesID, &r.ExecutionMode, &r.Outcome,
		&r.EscalatedTo, &r.TransitionedTo, &r.FindingsSummary, &diagJSON,
		&r.ContextID, &r.ConnectionString, &r.Namespace, &r.Purpose, &r.TraceID, &r.PriorRunID, &r.EntryRunID, &r.AgentTranscript,
		&sawSignalLineInt, &r.GateReason, &r.TriggerContext, &r.RecoveryTarget, &r.Operator, &startedStr, &completedStr,
	); err != nil {
		return nil, err
	}
	r.SawSignalLine = sawSignalLineInt != 0
	r.StartedAt = parseFlexTime(startedStr)
	r.CompletedAt = parseFlexTime(completedStr)
	r.DiagnosticReport = unmarshalDiagnosticReport(diagJSON)
	return &r, nil
}

// marshalDiagnosticReport serialises a DiagnosticReport to JSON for DB storage.
// Returns "" when report is nil (matches the column default).
func marshalDiagnosticReport(r *DiagnosticReport) string {
	if r == nil {
		return ""
	}
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(b)
}

// unmarshalDiagnosticReport deserialises a JSON string from the DB column.
// Returns nil on empty input or parse error.
func unmarshalDiagnosticReport(s string) *DiagnosticReport {
	if s == "" {
		return nil
	}
	var r DiagnosticReport
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil
	}
	return &r
}

// formatNullableTime returns an empty string for the zero value, otherwise the
// formatted time — matches how SQLite stores empty optional datetimes.
func formatNullableTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// RunCost is the average work of a number of runs of one playbook version.
type RunCost struct {
	Runs        int     // runs measured
	AvgSteps    float64 // mean steps per run
	AvgWorkSecs float64 // mean seconds from a run's start to its completion, over the runs that completed
}

// RecentCost measures the n most recent runs of one playbook version (by its pb_ ID): their
// steps and the time each took. It is what a certification batch of n runs cost, read from
// the runs the batch itself made, since the batch is the most recent thing the version did.
// Runs still in progress count for their steps and not for a time. Zero runs is a zero
// RunCost, not an error.
func (s *PlaybookRunStore) RecentCost(ctx context.Context, playbookID string, n int) (RunCost, error) {
	if playbookID == "" || n <= 0 {
		return RunCost{}, nil
	}
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, `
		SELECT r.started_at, r.completed_at, COALESCE(sc.cnt, 0) AS step_count
		FROM playbook_runs r
		LEFT JOIN (
		    SELECT run_id, COUNT(*) AS cnt FROM playbook_run_steps GROUP BY run_id
		) sc ON sc.run_id = r.run_id
		WHERE r.playbook_id = ?
		ORDER BY r.started_at DESC
		LIMIT ?`), playbookID, n)
	if err != nil {
		return RunCost{}, err
	}
	defer rows.Close()

	var c RunCost
	var stepSum, secSum float64
	var timed int
	for rows.Next() {
		var startedStr, completedStr string
		var steps int
		if err := rows.Scan(&startedStr, &completedStr, &steps); err != nil {
			return RunCost{}, err
		}
		c.Runs++
		stepSum += float64(steps)
		started, completed := parseFlexTime(startedStr), parseFlexTime(completedStr)
		if !started.IsZero() && !completed.IsZero() && completed.After(started) {
			secSum += completed.Sub(started).Seconds()
			timed++
		}
	}
	if err := rows.Err(); err != nil {
		return RunCost{}, err
	}
	if c.Runs > 0 {
		c.AvgSteps = stepSum / float64(c.Runs)
	}
	if timed > 0 {
		c.AvgWorkSecs = secSum / float64(timed)
	}
	return c, nil
}

// augmentEfficiencyStats fills AvgStepCount and AvgRecoverySecs on a map of stats
// by running a single row-scan query across all the given series IDs.
// Errors are silently ignored — callers get zero values rather than a partial failure.
func (s *PlaybookRunStore) augmentEfficiencyStats(ctx context.Context, stats map[string]*PlaybookRunStats) error {
	if len(stats) == 0 {
		return nil
	}
	seriesIDs := make([]string, 0, len(stats))
	for id := range stats {
		seriesIDs = append(seriesIDs, id)
	}
	placeholders := strings.Repeat("?,", len(seriesIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(seriesIDs))
	for i, id := range seriesIDs {
		args[i] = id
	}

	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, fmt.Sprintf(`
		SELECT r.series_id, r.started_at, r.completed_at, COALESCE(sc.cnt, 0) AS step_count
		FROM playbook_runs r
		LEFT JOIN (
		    SELECT run_id, COUNT(*) AS cnt FROM playbook_run_steps GROUP BY run_id
		) sc ON sc.run_id = r.run_id
		WHERE r.series_id IN (%s)
	`, placeholders)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	type accum struct {
		stepSum         float64
		totalRuns       int
		recoverySumSecs float64
		recoveryCount   int
	}
	acc := make(map[string]*accum, len(stats))

	for rows.Next() {
		var seriesID, startedStr, completedStr string
		var stepCount int
		if err := rows.Scan(&seriesID, &startedStr, &completedStr, &stepCount); err != nil {
			return err
		}
		a := acc[seriesID]
		if a == nil {
			a = &accum{}
			acc[seriesID] = a
		}
		a.totalRuns++
		a.stepSum += float64(stepCount)
		if startedStr != "" && completedStr != "" {
			started := parseFlexTime(startedStr)
			completed := parseFlexTime(completedStr)
			if !started.IsZero() && !completed.IsZero() && completed.After(started) {
				a.recoverySumSecs += completed.Sub(started).Seconds()
				a.recoveryCount++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for id, st := range stats {
		a := acc[id]
		if a == nil || a.totalRuns == 0 {
			continue
		}
		st.AvgStepCount = a.stepSum / float64(a.totalRuns)
		if a.recoveryCount > 0 {
			st.AvgRecoverySecs = a.recoverySumSecs / float64(a.recoveryCount)
		}
	}
	return nil
}

// StatsByVersion returns per-version run stats for a playbook series, in release
// order (see CompareVersions).
// Step counts come from playbook_run_steps; evaluation scores come from run_evaluation.
// Recovery time is computed in Go from started_at/completed_at strings.
func (s *PlaybookRunStore) StatsByVersion(ctx context.Context, seriesID string) ([]*PlaybookVersionStats, error) {
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, `
		SELECT
		    p.version,
		    p.is_active,
		    r.playbook_id,
		    p.origin_trace,
		    r.outcome,
		    r.escalated_to,
		    r.started_at,
		    r.completed_at,
		    COALESCE(sc.cnt, 0) AS step_count,
		    ev.diagnosis_score,
		    ev.remediation_score
		FROM playbook_runs r
		JOIN playbooks p ON r.playbook_id = p.playbook_id
		LEFT JOIN (
		    SELECT run_id, COUNT(*) AS cnt FROM playbook_run_steps GROUP BY run_id
		) sc ON sc.run_id = r.run_id
		LEFT JOIN run_evaluation ev ON ev.run_id = r.run_id
		WHERE r.series_id = ?
		ORDER BY p.version, r.started_at
	`), seriesID)
	if err != nil {
		return nil, fmt.Errorf("query version stats: %w", err)
	}
	defer rows.Close()

	type versionAccum struct {
		isActive        bool
		playbookID      string
		originTrace     string
		totalRuns       int
		resolved        int
		transitioned    int
		escalated       int
		stepSum         float64
		recoverySumSecs float64
		recoveryCount   int
		diagScoreSum    float64
		diagEvalCount   int
		remedScoreSum   float64
		remedEvalCount  int
	}

	acc := map[string]*versionAccum{}
	var orderedVersions []string

	for rows.Next() {
		var version, playbookID, originTrace string
		var isActiveInt int
		var outcome, escalatedTo, startedStr, completedStr string
		var stepCount int
		var diagScoreNull, remedScoreNull sql.NullFloat64

		if err := rows.Scan(&version, &isActiveInt, &playbookID, &originTrace, &outcome, &escalatedTo, &startedStr, &completedStr, &stepCount, &diagScoreNull, &remedScoreNull); err != nil {
			return nil, err
		}

		a, ok := acc[version]
		if !ok {
			a = &versionAccum{isActive: isActiveInt != 0, playbookID: playbookID, originTrace: originTrace}
			acc[version] = a
			orderedVersions = append(orderedVersions, version)
		}
		a.totalRuns++
		if outcome == OutcomeResolved {
			a.resolved++
		}
		if outcome == OutcomeTransitioned {
			a.transitioned++
		}
		if outcome == OutcomeEscalated || (outcome == OutcomeGatePending && escalatedTo != "") {
			a.escalated++
		}
		a.stepSum += float64(stepCount)

		if completedStr != "" && startedStr != "" {
			started := parseFlexTime(startedStr)
			completed := parseFlexTime(completedStr)
			if !started.IsZero() && !completed.IsZero() && completed.After(started) {
				a.recoverySumSecs += completed.Sub(started).Seconds()
				a.recoveryCount++
			}
		}

		if diagScoreNull.Valid {
			a.diagScoreSum += diagScoreNull.Float64
			a.diagEvalCount++
		}
		if remedScoreNull.Valid && remedScoreNull.Float64 > 0 {
			a.remedScoreSum += remedScoreNull.Float64
			a.remedEvalCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The query orders versions as text, which puts "1.10" before "1.2": put them in
	// release order.
	slices.SortStableFunc(orderedVersions, CompareVersions)

	out := make([]*PlaybookVersionStats, 0, len(orderedVersions))
	versionIndex := map[string]int{} // version → index in out
	for _, v := range orderedVersions {
		a := acc[v]
		st := &PlaybookVersionStats{
			SeriesID:       seriesID,
			PlaybookID:     a.playbookID,
			OriginTrace:    a.originTrace,
			Version:        v,
			IsActive:       a.isActive,
			TotalRuns:      a.totalRuns,
			Resolved:       a.resolved,
			Transitioned:   a.transitioned,
			Escalated:      a.escalated,
			DiagEvalCount:  a.diagEvalCount,
			RemedEvalCount: a.remedEvalCount,
		}
		if a.totalRuns > 0 {
			st.ResolutionRate = float64(a.resolved) / float64(a.totalRuns)
			st.TransitionRate = float64(a.transitioned) / float64(a.totalRuns)
			st.EscalationRate = float64(a.escalated) / float64(a.totalRuns)
			st.AvgStepCount = a.stepSum / float64(a.totalRuns)
		}
		if a.recoveryCount > 0 {
			st.AvgRecoverySecs = a.recoverySumSecs / float64(a.recoveryCount)
		}
		if a.diagEvalCount > 0 {
			st.AvgDiagnosisScore = a.diagScoreSum / float64(a.diagEvalCount)
		}
		if a.remedEvalCount > 0 {
			st.AvgRemediationScore = a.remedScoreSum / float64(a.remedEvalCount)
		}
		versionIndex[v] = len(out)
		out = append(out, st)
	}

	// Secondary pass: per-version human remediation feedback (stored against the
	// remediation run directly when the operator submitted post-incident feedback).
	fbRows, fbErr := s.db.QueryContext(ctx, rebind(s.isPostgres, `
		SELECT p.version, f.verdict_correct
		FROM run_feedback f
		JOIN playbook_runs r ON r.run_id = f.run_id
		JOIN playbooks p ON r.playbook_id = p.playbook_id
		WHERE r.series_id = ? AND f.feedback_type = 'remediation'
	`), seriesID)
	if fbErr == nil {
		defer fbRows.Close()
		type fbAccum struct{ count, correct int }
		fbAcc := map[string]*fbAccum{}
		for fbRows.Next() {
			var version string
			var verdictNull sql.NullBool
			if scanErr := fbRows.Scan(&version, &verdictNull); scanErr != nil {
				break
			}
			a, ok := fbAcc[version]
			if !ok {
				a = &fbAccum{}
				fbAcc[version] = a
			}
			a.count++
			if verdictNull.Valid && verdictNull.Bool {
				a.correct++
			}
		}
		for ver, a := range fbAcc {
			if idx, ok := versionIndex[ver]; ok && a.count > 0 {
				out[idx].RemFeedbackCount = a.count
				out[idx].RemFeedbackRate = float64(a.correct) / float64(a.count)
			}
		}
	}

	// Third pass: fetch judge verdicts from playbooks table.
	if len(out) > 0 {
		pbIDIdx := make(map[string]int, len(out))
		for i, st := range out {
			if st.PlaybookID != "" {
				pbIDIdx[st.PlaybookID] = i
			}
		}
		jRows, jErr := s.db.QueryContext(ctx, rebind(s.isPostgres, `
			SELECT playbook_id, judge_verdict, judge_model, judge_at
			FROM playbooks
			WHERE series_id = ? AND judge_verdict != ''
		`), seriesID)
		if jErr == nil {
			defer jRows.Close()
			for jRows.Next() {
				var pbID, verdict, model, judgedAt string
				if sErr := jRows.Scan(&pbID, &verdict, &model, &judgedAt); sErr == nil {
					if idx, ok := pbIDIdx[pbID]; ok {
						out[idx].JudgeVerdict = verdict
						out[idx].JudgeModel = model
						out[idx].JudgeAt = judgedAt
					}
				}
			}
		}
	}

	return out, nil
}
