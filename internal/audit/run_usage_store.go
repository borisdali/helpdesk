package audit

import (
	"context"
	"fmt"
	"time"
)

// RunUsage is what a playbook run cost and what ran it: the model, the build of the agent, and the tokens its LLM calls used.
//
// Until v0.37 none of it was recorded: the tokens were read from every model response and dropped, and the model and the build
// were configuration nobody wrote down with the run. A comparison of two playbook versions that cannot name the model both ran
// under is not a comparison, so every run now carries them.
//
// It is a record apart from the run, like its feedback and its evaluation, and additive: one run can involve several calls to an
// agent (a re-plan, a retry), and each adds to the same record. The model, the vendor and the build are those of the first report;
// a later report that names another sets MixedModels, which a fair comparison must refuse.
type RunUsage struct {
	RunID string `json:"run_id"`
	// ModelVendor and ModelName are what the agent that ran the hop was configured with (HELPDESK_MODEL_VENDOR, _NAME).
	ModelVendor string `json:"model_vendor,omitempty"`
	ModelName   string `json:"model_name,omitempty"`
	// AgentBuild is the build of the agent binary (internal/buildinfo.Version: the version and the git SHA).
	AgentBuild string `json:"agent_build,omitempty"`
	// LLMCalls is how many model responses the run used; InputTokens and OutputTokens what those calls were billed for.
	LLMCalls     int64 `json:"llm_calls"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	// UsageReported says that at least one of the model's responses carried token counts. When it is false the counts are not
	// zero, they are unknown: a model or a provider that reports no usage must not read as a free run.
	UsageReported bool `json:"usage_reported"`
	// MixedModels says that the reports for this run named more than one model, vendor or build.
	MixedModels bool      `json:"mixed_models,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TotalTokens is what the run used in all.
func (u RunUsage) TotalTokens() int64 { return u.InputTokens + u.OutputTokens }

// Validate checks what a report may carry. It needs no database.
func (u RunUsage) Validate() error {
	if u.LLMCalls < 0 || u.InputTokens < 0 || u.OutputTokens < 0 {
		return fmt.Errorf("llm_calls, input_tokens and output_tokens cannot be negative")
	}
	return nil
}

// RunUsageStore persists RunUsage. It shares the audit Store's connection.
type RunUsageStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewRunUsageStore creates the run_usage table if needed.
func NewRunUsageStore(db *rebindDB, isPostgres bool) (*RunUsageStore, error) {
	s := &RunUsageStore{db: db, isPostgres: isPostgres}
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS run_usage (
    run_id          TEXT    NOT NULL PRIMARY KEY,
    model_vendor    TEXT    NOT NULL DEFAULT '',
    model_name      TEXT    NOT NULL DEFAULT '',
    agent_build     TEXT    NOT NULL DEFAULT '',
    llm_calls       BIGINT  NOT NULL DEFAULT 0,
    input_tokens    BIGINT  NOT NULL DEFAULT 0,
    output_tokens   BIGINT  NOT NULL DEFAULT 0,
    usage_reported  INTEGER NOT NULL DEFAULT 0,
    mixed_models    INTEGER NOT NULL DEFAULT 0,
    updated_at      TEXT    NOT NULL DEFAULT ''
)`); err != nil {
		return nil, fmt.Errorf("create run_usage schema: %w", err)
	}
	return s, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Add adds a report to the run's usage, in one statement, so that two reports for one run arriving together both count. Counts
// add up. The model, vendor and build are the first non-empty ones; a later one that differs sets MixedModels. UsageReported is
// true once any report says so. It returns the run's record as it stands.
func (s *RunUsageStore) Add(ctx context.Context, u RunUsage) (*RunUsage, error) {
	if err := u.Validate(); err != nil {
		return nil, err
	}
	if u.RunID == "" {
		return nil, fmt.Errorf("run_id is required")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
INSERT INTO run_usage
    (run_id, model_vendor, model_name, agent_build, llm_calls, input_tokens, output_tokens, usage_reported, mixed_models, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
ON CONFLICT(run_id) DO UPDATE SET
    mixed_models = CASE WHEN run_usage.mixed_models = 1
        OR (run_usage.model_vendor <> '' AND excluded.model_vendor <> '' AND run_usage.model_vendor <> excluded.model_vendor)
        OR (run_usage.model_name   <> '' AND excluded.model_name   <> '' AND run_usage.model_name   <> excluded.model_name)
        OR (run_usage.agent_build  <> '' AND excluded.agent_build  <> '' AND run_usage.agent_build  <> excluded.agent_build)
        THEN 1 ELSE 0 END,
    model_vendor   = CASE WHEN run_usage.model_vendor <> '' THEN run_usage.model_vendor ELSE excluded.model_vendor END,
    model_name     = CASE WHEN run_usage.model_name   <> '' THEN run_usage.model_name   ELSE excluded.model_name   END,
    agent_build    = CASE WHEN run_usage.agent_build  <> '' THEN run_usage.agent_build  ELSE excluded.agent_build  END,
    llm_calls      = run_usage.llm_calls      + excluded.llm_calls,
    input_tokens   = run_usage.input_tokens   + excluded.input_tokens,
    output_tokens  = run_usage.output_tokens  + excluded.output_tokens,
    usage_reported = CASE WHEN run_usage.usage_reported = 1 OR excluded.usage_reported = 1 THEN 1 ELSE 0 END,
    updated_at     = excluded.updated_at`),
		u.RunID, u.ModelVendor, u.ModelName, u.AgentBuild, u.LLMCalls, u.InputTokens, u.OutputTokens, b2i(u.UsageReported), now)
	if err != nil {
		return nil, fmt.Errorf("record run usage: %w", err)
	}
	return s.Get(ctx, u.RunID)
}

// Get returns the usage of a run. sql.ErrNoRows when none was reported.
func (s *RunUsageStore) Get(ctx context.Context, runID string) (*RunUsage, error) {
	var u RunUsage
	var reported, mixed int
	var updated string
	err := s.db.QueryRowContext(ctx, rebind(s.isPostgres, `
SELECT run_id, model_vendor, model_name, agent_build, llm_calls, input_tokens, output_tokens, usage_reported, mixed_models, updated_at
FROM run_usage WHERE run_id = ?`), runID).Scan(
		&u.RunID, &u.ModelVendor, &u.ModelName, &u.AgentBuild, &u.LLMCalls, &u.InputTokens, &u.OutputTokens, &reported, &mixed, &updated)
	if err != nil {
		return nil, err
	}
	u.UsageReported, u.MixedModels = reported == 1, mixed == 1
	u.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	return &u, nil
}
