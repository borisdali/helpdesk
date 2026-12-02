package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CertCost is what a certification batch cost, recorded beside the cert it belongs to:
// the average number of steps and the average work time of the runs of the cert's
// playbook version. A cert says whether a version is consistent; this says how much
// work it takes, so a version can be compared with the one it replaced.
//
// It lives in its own table, not on the cert row: the cert row is overwritten by every
// recertification and read by the trust gate, and a cost is history by nature (the
// predecessor's is the comparison point). Appending here changes nothing the gate reads.
type CertCost struct {
	FaultID         string    `json:"fault_id"`
	DiagnosisModel  string    `json:"diagnosis_model"`
	SeriesID        string    `json:"playbook_series_id"`
	PlaybookID      string    `json:"playbook_id"`
	PlaybookVersion string    `json:"playbook_version"`
	NRuns           int       `json:"n_runs"` // the runs the cert covers
	Runs            int       `json:"runs"`   // the runs the cost was measured on (at most NRuns)
	AvgSteps        float64   `json:"avg_steps"`
	AvgWorkSecs     float64   `json:"avg_work_secs"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// CertCostStore persists CertCost rows. It shares the audit Store's database.
type CertCostStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewCertCostStore creates the fault_stability_cost table (if absent).
func NewCertCostStore(db *rebindDB, isPostgres bool) (*CertCostStore, error) {
	s := &CertCostStore{db: db, isPostgres: isPostgres}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS fault_stability_cost (
    id                 TEXT PRIMARY KEY,
    fault_id           TEXT    NOT NULL,
    diagnosis_model    TEXT    NOT NULL DEFAULT '',
    playbook_series_id TEXT    NOT NULL DEFAULT '',
    playbook_id        TEXT    NOT NULL DEFAULT '',
    playbook_version   TEXT    NOT NULL DEFAULT '',
    n_runs             INTEGER NOT NULL DEFAULT 0,
    runs               INTEGER NOT NULL DEFAULT 0,
    avg_steps          REAL    NOT NULL DEFAULT 0,
    avg_work_secs      REAL    NOT NULL DEFAULT 0,
    recorded_at        TEXT    NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_fault_stability_cost_fault ON fault_stability_cost (fault_id, diagnosis_model, recorded_at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("create fault_stability_cost schema: %w", err)
		}
	}
	return s, nil
}

// Record appends a cost. RecordedAt defaults to now.
func (s *CertCostStore) Record(ctx context.Context, c *CertCost) error {
	if c.FaultID == "" {
		return fmt.Errorf("cert cost: fault_id is required")
	}
	if c.RecordedAt.IsZero() {
		c.RecordedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
INSERT INTO fault_stability_cost
    (id, fault_id, diagnosis_model, playbook_series_id, playbook_id, playbook_version, n_runs, runs, avg_steps, avg_work_secs, recorded_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		"csc_"+uuid.New().String()[:8], c.FaultID, c.DiagnosisModel, c.SeriesID, c.PlaybookID, c.PlaybookVersion,
		c.NRuns, c.Runs, c.AvgSteps, c.AvgWorkSecs, c.RecordedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("record cert cost: %w", err)
	}
	return nil
}

// History returns up to limit costs of a fault and model, newest first.
func (s *CertCostStore) History(ctx context.Context, faultID, model string, limit int) ([]*CertCost, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, `
SELECT fault_id, diagnosis_model, playbook_series_id, playbook_id, playbook_version, n_runs, runs, avg_steps, avg_work_secs, recorded_at
FROM fault_stability_cost WHERE fault_id = ? AND diagnosis_model = ? ORDER BY recorded_at DESC LIMIT ?`), faultID, model, limit)
	if err != nil {
		return nil, fmt.Errorf("cert cost history: %w", err)
	}
	defer rows.Close()
	var out []*CertCost
	for rows.Next() {
		var c CertCost
		var recorded string
		if err := rows.Scan(&c.FaultID, &c.DiagnosisModel, &c.SeriesID, &c.PlaybookID, &c.PlaybookVersion,
			&c.NRuns, &c.Runs, &c.AvgSteps, &c.AvgWorkSecs, &recorded); err != nil {
			return nil, err
		}
		c.RecordedAt = parseFlexTime(recorded)
		out = append(out, &c)
	}
	return out, rows.Err()
}
