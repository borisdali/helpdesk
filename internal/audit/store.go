package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// sqliteTimeFormat is a fixed-width UTC timestamp format used for all SQLite
// timestamp columns. Using zero-padded nanoseconds ensures that lexicographic
// string ordering equals chronological ordering (unlike RFC3339Nano which omits
// trailing zeros and produces variable-length strings where "27Z" > "27.001Z").
const sqliteTimeFormat = "2006-01-02T15:04:05.000000000Z"

// Store persists audit events to SQLite or PostgreSQL and notifies listeners.
type Store struct {
	db         *rebindDB
	isPostgres bool // true when connected to PostgreSQL
	socketPath string
	listeners  []net.Conn
	mu         sync.RWMutex
	lastHash   string     // hash of the last recorded event (for chain)
	hashMu     sync.Mutex // protects lastHash
}

// StoreConfig configures the audit store.
type StoreConfig struct {
	// DBPath is the path to the SQLite database file.
	// Kept for backward compatibility; takes effect when DSN is empty.
	DBPath string

	// DSN is the data-source name. When it starts with "postgres://" or
	// "postgresql://", the PostgreSQL backend (pgx) is used; otherwise the
	// value is treated as a SQLite file path.  If both DSN and DBPath are
	// provided, DSN takes precedence.
	DSN string

	// SocketPath is the path to the Unix socket for real-time notifications.
	// If empty, notifications are disabled.
	SocketPath string
}

// IsPostgres reports whether the store is backed by PostgreSQL.
func (s *Store) IsPostgres() bool { return s.isPostgres }

// rebind rewrites a query that uses ? placeholders into one using $N
// placeholders when the store is backed by PostgreSQL.
func rebind(isPostgres bool, query string) string {
	if !isPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// NewStore creates a new audit store with the given configuration.
func NewStore(cfg StoreConfig) (*Store, error) {
	// Resolve the effective DSN: prefer cfg.DSN, fall back to cfg.DBPath.
	dsn := cfg.DSN
	if dsn == "" {
		dsn = cfg.DBPath
	}
	if dsn == "" {
		dsn = "audit.db"
	}

	// Detect backend from DSN prefix.
	isPostgres := strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")

	var db *sql.DB
	var err error

	if isPostgres {
		db, err = sql.Open("pgx", dsn)
		if err != nil {
			return nil, fmt.Errorf("open postgres database: %w", err)
		}
	} else {
		// SQLite: ensure directory exists.
		dir := filepath.Dir(dsn)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, fmt.Errorf("create audit directory: %w", err)
			}
		}
		// Set journal_mode=DELETE and synchronous=FULL via DSN pragmas so
		// the driver applies them at connection-open time.  Post-open PRAGMA
		// statements via modernc.org/sqlite do not reliably persist writes to
		// disk (WAL pages stay in process memory), so the DSN approach is
		// required.  DELETE mode ensures every committed transaction is flushed
		// to the main .db file immediately; FULL sync prevents data loss on
		// power failure.
		// busy_timeout=5000ms: SQLite waits up to 5 s for a write lock rather
		// than returning SQLITE_BUSY immediately.  Required because recordPlaybookRunComplete
		// goroutines can hold the write lock while a new recordPlaybookRunStart
		// INSERT arrives on a concurrent HTTP request.
		// _txlock=immediate: a transaction takes the write lock when it begins, so two
		// processes appending to one file queue on it (for up to busy_timeout) instead of both
		// reading the same tip and then failing to upgrade a read lock. It is what makes the
		// chain safe for more than one auditd on one SQLite file (one host: not a network share).
		sqliteDSN := "file:" + dsn + "?_pragma=journal_mode(delete)&_pragma=synchronous(full)&_pragma=busy_timeout(5000)&_txlock=immediate"
		db, err = sql.Open("sqlite", sqliteDSN)
		if err != nil {
			return nil, fmt.Errorf("open audit database: %w", err)
		}
		// Limit to one open connection so writes are serialised.
		db.SetMaxOpenConns(1)

		// Verify the journal mode and confirm writes reach disk.
		var journalMode string
		if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err == nil {
			slog.Info("sqlite journal mode", "mode", journalMode, "path", dsn)
			if journalMode != "delete" {
				slog.Warn("sqlite NOT in delete mode — writes may not persist to disk", "mode", journalMode)
			}
		}
	}

	// Create tables.
	if err := createTables(db, isPostgres); err != nil {
		db.Close()
		return nil, fmt.Errorf("create tables: %w", err)
	}

	s := &Store{
		db:         newRebindDB(db, isPostgres),
		isPostgres: isPostgres,
		socketPath: cfg.SocketPath,
		lastHash:   GenesisHash,
	}

	// Initialize lastHash from the most recent event
	if err := s.initLastHash(); err != nil {
		db.Close()
		return nil, fmt.Errorf("init last hash: %w", err)
	}

	// Start Unix socket listener if configured.
	if cfg.SocketPath != "" {
		if err := s.startSocketListener(); err != nil {
			db.Close()
			return nil, fmt.Errorf("start socket listener: %w", err)
		}
	}

	return s, nil
}

// initLastHash loads the hash of the most recent event from the database.
func (s *Store) initLastHash() error {
	var hash sql.NullString
	err := s.db.QueryRow(`
		SELECT event_hash FROM audit_events
		ORDER BY id DESC LIMIT 1
	`).Scan(&hash)

	if err == sql.ErrNoRows {
		s.lastHash = GenesisHash
		return nil
	}
	if err != nil {
		return err
	}

	if hash.Valid && hash.String != "" {
		s.lastHash = hash.String
	} else {
		s.lastHash = GenesisHash
	}
	return nil
}

// chainLockKey is the PostgreSQL advisory lock that serialises appends to the audit chain,
// whichever process makes them. An arbitrary constant: it only has to be the same everywhere.
const chainLockKey int64 = 0x68656c70_61756469 // "helpaudi"

// lockAndReadTip takes the database-level append lock and returns the hash the next event must
// name as its previous one.
//
// PostgreSQL: a transaction-scoped advisory lock, released at commit or rollback. It is taken
// in its own statement and the tip is read in the next one on purpose: in READ COMMITTED each
// statement sees what was committed when *it* started, so a tip read in the same statement as
// the lock would be the one from before the lock was won.
//
// SQLite: the transaction was opened IMMEDIATE (see NewStore), so it already holds the
// database's write lock, which another process waits for up to busy_timeout.
func (s *Store) lockAndReadTip(ctx context.Context, tx *rebindTx) (string, error) {
	if s.isPostgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, chainLockKey); err != nil {
			return "", fmt.Errorf("lock the audit chain: %w", err)
		}
	}
	var hash sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT event_hash FROM audit_events ORDER BY id DESC LIMIT 1`).Scan(&hash)
	switch {
	case err == sql.ErrNoRows:
		return GenesisHash, nil
	case err != nil:
		return "", fmt.Errorf("read the audit chain tip: %w", err)
	case !hash.Valid || hash.String == "":
		// A legacy event written before hashes existed: the chain starts again from genesis.
		return GenesisHash, nil
	}
	return hash.String, nil
}

func createTables(db *sql.DB, isPostgres bool) error {
	// Primary-key definition differs between SQLite and PostgreSQL.
	pkDef := "INTEGER PRIMARY KEY AUTOINCREMENT"
	createdAt := "TEXT DEFAULT CURRENT_TIMESTAMP"
	if isPostgres {
		pkDef = "BIGSERIAL PRIMARY KEY"
		createdAt = "TIMESTAMPTZ DEFAULT NOW()"
	}

	schema := fmt.Sprintf(`
	CREATE TABLE IF NOT EXISTS audit_events (
		id %s,
		event_id TEXT UNIQUE NOT NULL,
		timestamp TEXT NOT NULL,
		event_type TEXT NOT NULL,
		trace_id TEXT,
		parent_id TEXT,
		action_class TEXT,
		prev_hash TEXT,
		event_hash TEXT,
		session_id TEXT NOT NULL,
		session_agent TEXT,
		user_id TEXT,
		user_query TEXT,
		purpose TEXT,
		purpose_note TEXT,
		origin TEXT,
		ticket TEXT,
		tool_name TEXT,
		tool_json TEXT,
		approval_status TEXT,
		approval_json TEXT,
		decision_agent TEXT,
		decision_category TEXT,
		decision_confidence REAL,
		decision_json TEXT,
		outcome_status TEXT,
		outcome_error TEXT,
		outcome_duration_ms INTEGER,
		raw_json TEXT NOT NULL,
		created_at %s
	);
	`, pkDef, createdAt)

	if _, err := db.Exec(schema); err != nil {
		return err
	}

	// Migrate existing tables: add columns that may not exist.
	// PostgreSQL supports IF NOT EXISTS for ALTER TABLE ADD COLUMN; SQLite does not,
	// so we simply ignore errors (duplicate-column) on both backends.
	ifNotExists := ""
	if isPostgres {
		ifNotExists = "IF NOT EXISTS "
	}
	migrations := []string{
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "trace_id TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "parent_id TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "action_class TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "prev_hash TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "event_hash TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "tool_name TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "tool_json TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "approval_status TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "approval_json TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "session_agent TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "purpose TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "purpose_note TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "origin TEXT",
		"ALTER TABLE audit_events ADD COLUMN " + ifNotExists + "ticket TEXT",
	}
	for _, m := range migrations {
		db.Exec(m) //nolint:errcheck
	}
	backfillTickets(db, isPostgres)

	// Create indexes (safe to run multiple times with IF NOT EXISTS).
	indexes := `
	CREATE INDEX IF NOT EXISTS idx_events_timestamp ON audit_events(timestamp);
	CREATE INDEX IF NOT EXISTS idx_events_session ON audit_events(session_id);
	CREATE INDEX IF NOT EXISTS idx_events_type ON audit_events(event_type);
	CREATE INDEX IF NOT EXISTS idx_events_agent ON audit_events(decision_agent);
	CREATE INDEX IF NOT EXISTS idx_events_trace ON audit_events(trace_id);
	CREATE INDEX IF NOT EXISTS idx_events_parent ON audit_events(parent_id);
	CREATE INDEX IF NOT EXISTS idx_events_action_class ON audit_events(action_class);
	CREATE INDEX IF NOT EXISTS idx_events_tool ON audit_events(tool_name);
	CREATE INDEX IF NOT EXISTS idx_events_approval ON audit_events(approval_status);
	CREATE INDEX IF NOT EXISTS idx_events_ticket ON audit_events(ticket);
	`
	_, err := db.Exec(indexes)
	return err
}

// eventTicket is the ticket an event was recorded under: the reference a
// point-in-time approval was given under, on the recovery decision that carries
// the approval. Kept in its own column so events can be found by it; the
// authoritative copy stays in the event's JSON, which the hash chain covers.
func eventTicket(e *Event) string {
	if e != nil && e.RecoveryDecision != nil && e.RecoveryDecision.Approval != nil {
		return e.RecoveryDecision.Approval.Ticket
	}
	return ""
}

// backfillTickets sets the ticket column of recovery decisions recorded before
// the column existed. A row it has looked at gets "" if it has no ticket, so it
// is not looked at again; a failure leaves the rest for the next start.
func backfillTickets(db *sql.DB, isPostgres bool) {
	rows, err := db.Query(`SELECT event_id, raw_json FROM audit_events WHERE event_type = 'recovery_decision' AND ticket IS NULL`)
	if err != nil {
		return
	}
	type pending struct{ id, ticket string }
	var todo []pending
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			continue
		}
		var e Event
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			continue
		}
		todo = append(todo, pending{id, eventTicket(&e)})
	}
	rows.Close()
	for _, p := range todo {
		db.Exec(rebind(isPostgres, `UPDATE audit_events SET ticket = ? WHERE event_id = ?`), p.ticket, p.id) //nolint:errcheck
	}
}

// Record persists an audit event and notifies listeners.
func (s *Store) Record(ctx context.Context, event *Event) error {
	// Generate event ID if not set.
	if event.EventID == "" {
		event.EventID = "evt_" + uuid.New().String()[:8]
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}

	// The chain is extended inside one transaction that holds a database-level lock, and the
	// tip is read from the database inside it. Never from this process's memory: several
	// auditd instances (containers, VMs, pods, the old and the new pod of a rolling update)
	// can share one database, and a tip cached by one of them goes stale the moment another
	// writes. hashMu only queues the writers of this process so they do not all pile onto the
	// database lock.
	s.hashMu.Lock()
	defer s.hashMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit append: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed

	prevHash, err := s.lockAndReadTip(ctx, tx)
	if err != nil {
		return err
	}
	event.PrevHash = prevHash
	event.EventHash = ComputeEventHash(event)

	rawJSON, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	var decisionJSON []byte
	var decisionAgent, decisionCategory string
	var decisionConfidence sql.NullFloat64
	if event.Decision != nil {
		decisionJSON, _ = json.Marshal(event.Decision)
		decisionAgent = event.Decision.Agent
		decisionCategory = string(event.Decision.RequestCategory)
		decisionConfidence = sql.NullFloat64{Float64: event.Decision.Confidence, Valid: true}
	}

	var outcomeStatus, outcomeError string
	var outcomeDurationMs int64
	if event.Outcome != nil {
		outcomeStatus = event.Outcome.Status
		outcomeError = event.Outcome.ErrorMessage
		outcomeDurationMs = int64(event.Outcome.Duration)
	} else if event.PolicyDecision != nil {
		// For policy decision events, surface the effect in outcome_status so it is
		// queryable without json_extract. Normalize "deny" → "denied" so the stored
		// value matches the canonical journey outcome vocabulary.
		switch event.PolicyDecision.Effect {
		case "deny":
			outcomeStatus = "denied"
		default:
			outcomeStatus = event.PolicyDecision.Effect
		}
	} else if event.DelegationVerification != nil {
		// Surface target-scope drift, protocol violations, fabrication mismatch, and
		// unverified evidence as distinct outcome strings so QueryJourneys can elevate
		// the journey outcome — checked in this order since a single event's
		// TargetDrift, ProtocolViolation, Mismatch, and UnverifiedEvidence are
		// independent signals (see checkTargetScope/protocolViolation/
		// checkEvidenceProvenance in cmd/gateway/playbooks.go), but the stored
		// outcome_status column holds only one value per event. A trace where
		// multiple signals fire (on the same or different hops) is still fully
		// discoverable either way, via the independent HasMismatch/HasTargetDrift/
		// HasProtocolViolation/HasUnverifiedEvidence booleans on the journey summary
		// rather than this single string. Clean verifications are recorded as
		// "verified".
		switch {
		case len(event.DelegationVerification.TargetDrift) > 0:
			outcomeStatus = "target_drift_detected"
		case event.DelegationVerification.ProtocolViolation:
			outcomeStatus = "protocol_violation"
		case event.DelegationVerification.Mismatch:
			outcomeStatus = "unverified_claim"
		case len(event.DelegationVerification.UnverifiedEvidence) > 0:
			outcomeStatus = "unverified_evidence"
		default:
			outcomeStatus = "verified"
		}
	}

	// Extract purpose at the top level for indexed querying.
	// Top-level Event.Purpose is set on gateway_request anchor events.
	// PolicyDecision.Purpose is set on policy_decision events.
	// Both sources are consolidated into a single queryable column.
	purposeVal := event.Purpose
	purposeNoteVal := event.PurposeNote
	if purposeVal == "" && event.PolicyDecision != nil {
		purposeVal = event.PolicyDecision.Purpose
		purposeNoteVal = event.PolicyDecision.PurposeNote
	}

	var toolName, toolAgent string
	var toolJSON []byte
	if event.Tool != nil {
		toolName = event.Tool.Name
		toolAgent = event.Tool.Agent
		toolJSON, _ = json.Marshal(event.Tool)
	} else if event.PolicyDecision != nil && event.PolicyDecision.ToolName != "" {
		// tool_invoked/policy_decision events carry no Tool, only PolicyDecision —
		// mirror the branch above so these two event types become queryable by
		// tool_name too (idx_events_tool already indexes this column; it was
		// simply never populated for these two types until now).
		toolName = event.PolicyDecision.ToolName
	}

	// For tool executions, use Tool.Agent as fallback for decision_agent
	if decisionAgent == "" && toolAgent != "" {
		decisionAgent = toolAgent
	}

	var approvalStatus string
	var approvalJSON []byte
	if event.Approval != nil {
		approvalStatus = string(event.Approval.Status)
		approvalJSON, _ = json.Marshal(event.Approval)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO audit_events (
			event_id, timestamp, event_type, trace_id, parent_id, action_class,
			prev_hash, event_hash,
			session_id, session_agent, user_id, user_query,
			purpose, purpose_note, origin, ticket,
			tool_name, tool_json,
			approval_status, approval_json,
			decision_agent, decision_category, decision_confidence, decision_json,
			outcome_status, outcome_error, outcome_duration_ms, raw_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		event.EventID,
		event.Timestamp.UTC().Format(sqliteTimeFormat),
		string(event.EventType),
		event.TraceID,
		event.ParentID,
		string(event.ActionClass),
		event.PrevHash,
		event.EventHash,
		event.Session.ID,
		event.Session.AgentName,
		event.Session.UserID,
		event.Input.UserQuery,
		purposeVal,
		purposeNoteVal,
		event.Origin,
		eventTicket(event),
		toolName,
		string(toolJSON),
		approvalStatus,
		string(approvalJSON),
		decisionAgent,
		decisionCategory,
		decisionConfidence,
		string(decisionJSON),
		outcomeStatus,
		outcomeError,
		outcomeDurationMs,
		string(rawJSON),
	)
	if err != nil {
		return fmt.Errorf("insert event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit append: %w", err)
	}

	// Kept only so GetLastHash can answer without a query; it is never the source of a link.
	s.lastHash = event.EventHash

	// Notify listeners.
	s.notifyListeners(rawJSON)

	return nil
}

// RecordOutcome updates an existing delegation event with its outcome.
func (s *Store) RecordOutcome(ctx context.Context, eventID string, outcome *Outcome) error {
	_, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
		UPDATE audit_events
		SET outcome_status = ?, outcome_error = ?, outcome_duration_ms = ?
		WHERE event_id = ?
	`),
		outcome.Status,
		outcome.ErrorMessage,
		int64(outcome.Duration),
		eventID,
	)
	return err
}

// Query returns recent events matching the given filters.
func (s *Store) Query(ctx context.Context, opts QueryOptions) ([]Event, error) {
	query := `SELECT raw_json FROM audit_events WHERE 1=1`
	var args []any

	if opts.EventID != "" {
		query += " AND event_id = ?"
		args = append(args, opts.EventID)
	}
	if opts.SessionID != "" {
		query += " AND session_id = ?"
		args = append(args, opts.SessionID)
	}
	if opts.EventType != "" {
		query += " AND event_type = ?"
		args = append(args, string(opts.EventType))
	} else if len(opts.EventTypes) > 0 {
		placeholders := make([]string, len(opts.EventTypes))
		for i, et := range opts.EventTypes {
			placeholders[i] = "?"
			args = append(args, string(et))
		}
		query += " AND event_type IN (" + strings.Join(placeholders, ",") + ")"
	}
	if opts.Agent != "" {
		query += " AND decision_agent = ?"
		args = append(args, opts.Agent)
	}
	if !opts.Since.IsZero() {
		query += " AND timestamp >= ?"
		args = append(args, opts.Since.UTC().Format(sqliteTimeFormat))
	}
	if opts.MinConfidence > 0 {
		query += " AND decision_confidence >= ?"
		args = append(args, opts.MinConfidence)
	}
	if opts.MaxConfidence > 0 {
		query += " AND decision_confidence <= ?"
		args = append(args, opts.MaxConfidence)
	}
	if opts.TraceID != "" {
		query += " AND trace_id = ?"
		args = append(args, opts.TraceID)
	}
	if opts.TraceIDPrefix != "" {
		query += " AND trace_id LIKE ?"
		args = append(args, opts.TraceIDPrefix+"%")
	}
	if opts.ActionClass != "" {
		query += " AND action_class = ?"
		args = append(args, string(opts.ActionClass))
	}
	if opts.ToolName != "" {
		query += " AND tool_name = ?"
		args = append(args, opts.ToolName)
	}
	if opts.ApprovalStatus != "" {
		query += " AND approval_status = ?"
		args = append(args, string(opts.ApprovalStatus))
	}
	if opts.OutcomeStatus != "" {
		query += " AND outcome_status = ?"
		args = append(args, opts.OutcomeStatus)
	}
	if opts.Origin != "" {
		query += " AND origin = ?"
		args = append(args, opts.Origin)
	}
	if opts.Ticket != "" {
		query += " AND ticket = ?"
		args = append(args, opts.Ticket)
	}

	// Chronological order for trace/prefix queries, reverse chronological otherwise
	if opts.TraceID != "" || opts.TraceIDPrefix != "" {
		query += " ORDER BY timestamp ASC"
	} else {
		query += " ORDER BY timestamp DESC"
	}

	if opts.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, opts.Limit)
	}

	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, query), args...)
	if err != nil {
		return nil, fmt.Errorf("query events: %w", err)
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var rawJSON string
		if err := rows.Scan(&rawJSON); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}

		var event Event
		if err := json.Unmarshal([]byte(rawJSON), &event); err != nil {
			return nil, fmt.Errorf("unmarshal event: %w", err)
		}
		events = append(events, event)
	}

	return events, rows.Err()
}

// QueryOptions specifies filters for querying events.
type QueryOptions struct {
	EventID        string // filter by exact event ID (returns at most one event)
	SessionID      string
	EventType      EventType
	EventTypes     []EventType // filter by multiple event types (OR); ignored when EventType is set
	Agent          string
	Since          time.Time
	MinConfidence  float64
	MaxConfidence  float64
	Limit          int
	TraceID        string         // filter by exact trace ID for end-to-end correlation
	TraceIDPrefix  string         // filter by trace ID prefix (e.g. "chk_", "sess_")
	ActionClass    ActionClass    // filter by action class (read, write, destructive)
	ToolName       string         // filter by tool name
	ApprovalStatus ApprovalStatus // filter by approval status
	OutcomeStatus  string         // filter by outcome_status (e.g. "error", "denied", "allow")
	Origin         string         // filter by origin (e.g. "direct_tool", "agent", "gateway")
	Ticket         string         // filter by the ticket a point-in-time approval was given under (exact match)
}

// JourneyOptions specifies filters for QueryJourneys.
type JourneyOptions struct {
	UserID        string        // optional; empty = all users
	Purpose       string        // optional; filter by declared purpose (e.g. "diagnostic")
	From          time.Time     // inclusive lower bound on timestamp
	Until         time.Time     // exclusive upper bound on timestamp
	Limit         int           // max journeys returned; default 50
	Since         time.Duration // if non-zero, overrides From = time.Now().Add(-Since)
	Category      string        // filter by decision_category (e.g. "database", "kubernetes")
	Outcome       string        // filter by computed journey outcome (post-aggregation)
	HasRetries    bool          // only journeys with retry_count > 0 (post-aggregation)
	TraceID       string        // filter by exact trace ID; returns at most one journey
	TraceIDPrefix string        // filter by trace ID prefix (e.g. "plan_" for planner journeys)
	Origin        string        // filter by dispatch origin (e.g. "agent", "gateway"); post-aggregation
	IncidentOnly  bool          // only journeys linked to a playbook_run (incident_run_id != "")
}

// DelegationSummary captures one orchestrator-to-sub-agent delegation turn:
// the intent that drove it and the tools the sub-agent actually called.
type DelegationSummary struct {
	Intent string   `json:"intent"`
	Tools  []string `json:"tools"`
}

// IncidentJourneyRef links a PlaybookRun (plr_*) to an audit Journey by phase.
type IncidentJourneyRef struct {
	Phase   string `json:"phase"`    // "triage" | "remediation" | "triage+remediation"
	TraceID string `json:"trace_id"` // argument to: vault journeys <trace_id>
}

// JourneySummary summarises a single end-to-end user request (one trace_id).
type JourneySummary struct {
	TraceID     string              `json:"trace_id"`
	StartedAt   string              `json:"started_at"`
	EndedAt     string              `json:"ended_at"`
	DurationMs  int64               `json:"duration_ms"`
	UserID      string              `json:"user_id,omitempty"`
	UserQuery   string              `json:"user_query,omitempty"`
	Purpose     string              `json:"purpose,omitempty"`
	PurposeNote string              `json:"purpose_note,omitempty"`
	Agent       string              `json:"agent,omitempty"`
	Category    string              `json:"category,omitempty"` // decision_category from delegation_decision event
	Delegations []DelegationSummary `json:"delegations,omitempty"`
	ToolsUsed   []string            `json:"tools_used"`
	Outcome     string              `json:"outcome,omitempty"`
	EventCount  int                 `json:"event_count"`
	// RetryCount is the number of post-mutation verification re-check attempts
	// recorded for this journey (tool_retry events). Non-zero means a mutation
	// tool had to wait for state to propagate but eventually confirmed success.
	RetryCount int `json:"retry_count,omitempty"`
	// Origin is the dispatch path for this journey: "direct_tool" for fleet-runner
	// structured dispatch, "agent" for LLM-mediated A2A calls, "gateway" for
	// gateway-originated NL queries. Taken from the first tool_execution event.
	Origin string `json:"origin,omitempty"`
	// HasMismatch is true when any delegation_verification event for this journey
	// has Mismatch=true — meaning an agent returned success but no matching tool
	// executions appeared in the audit trail (possible LLM fabrication).
	HasMismatch bool `json:"has_mismatch,omitempty"`
	// HasTargetDrift is true when any delegation_verification event for this journey
	// has a non-empty TargetDrift — meaning a tool call in this journey used a
	// different connection_string than the run was invoked with. Computed
	// independently of which outcome string (outcomePriority) wins for the trace,
	// mirroring HasMismatch, so a trace with both a mismatch and target drift on
	// different hops is still discoverable via either boolean regardless of the tie
	// at priority 9 between "unverified_claim" and "target_drift_detected".
	HasTargetDrift bool `json:"has_target_drift,omitempty"`
	// HasProtocolViolation is true when any delegation_verification event for this
	// journey has ProtocolViolation=true — meaning a triage-typed playbook's hop
	// ended without emitting a required TRANSITION_TO/ESCALATE_TO signal at all.
	// Computed independently of which outcome string (outcomePriority) wins for
	// the trace, mirroring HasMismatch/HasTargetDrift, so a trace with multiple
	// signals on different hops is still discoverable via any boolean regardless
	// of the 3-way tie at priority 9.
	HasProtocolViolation bool `json:"has_protocol_violation,omitempty"`
	// HasUnverifiedEvidence is true when any delegation_verification event for this
	// journey has a non-empty UnverifiedEvidence — meaning a hop's EVIDENCE quote
	// couldn't be matched to any real tool_execution output recorded for that hop
	// (content-provenance, fabrication-detection Layer 3, v0.28.0). Computed
	// independently of which outcome string (outcomePriority) wins for the trace,
	// mirroring HasMismatch/HasTargetDrift/HasProtocolViolation, so a trace with
	// multiple signals on different hops is still discoverable via any boolean
	// regardless of the 4-way tie at priority 9.
	HasUnverifiedEvidence bool `json:"has_unverified_evidence,omitempty"`
	// IncidentRunID is the plr_* playbook run ID for journeys associated with an
	// incident run. Empty for ad-hoc or non-incident journeys.
	IncidentRunID string `json:"incident_run_id,omitempty"`
	// RecoveryDecision is what the latest recovery_decision event recorded in
	// this journey decided (planned, proceeded, refused), and RecoveryVerdict how
	// the option it chose, or else offered, stood against the recovery point
	// objective (within, exceeds, may_exceed, ...). Empty for a journey that
	// made no recovery decision. The detail is in the incident narrative.
	RecoveryDecision string `json:"recovery_decision,omitempty"`
	RecoveryVerdict  string `json:"recovery_verdict,omitempty"`
}

// recoveryVerdictOf is the verdict of the option a decision chose, else of the
// first it offered.
func recoveryVerdictOf(d *RecoveryDecision) string {
	for _, o := range d.Options {
		if o.Chosen {
			return o.Verdict
		}
	}
	if len(d.Options) > 0 {
		return d.Options[0].Verdict
	}
	return ""
}

// QueryJourneys returns journey summaries for traces anchored by a
// delegation_decision event (orchestrator mode) or a gateway_request event
// without a tool_name (gateway NL-query mode).
//
// Two queries are issued: one to find matching trace IDs from anchor events,
// and one to fetch all events for those traces so that tool names, outcome,
// and wall-clock duration can be computed in Go.
func (s *Store) QueryJourneys(ctx context.Context, opts JourneyOptions) ([]JourneySummary, error) {
	if opts.Limit <= 0 {
		opts.Limit = 50
	}

	// Since overrides From when set. Use UTC so the resulting timestamp is
	// lexicographically comparable with UTC timestamps stored in the database.
	if opts.Since > 0 {
		opts.From = time.Now().UTC().Add(-opts.Since)
	}

	// Step 1: find trace IDs from anchor events.
	// Anchors are:
	//   - delegation_decision        — orchestrator NL-query path
	//   - gateway_request (no tool)  — gateway NL-query path
	//   - rollback_initiated         — operator-initiated rollback (trace_id = "tr_rbk_*")
	// Direct tool calls (gateway_request with tool_name set) are excluded —
	// they use dt_ prefixed trace IDs and are not surfaced as journeys.
	q1 := `SELECT trace_id, MIN(timestamp) AS first_event
		FROM audit_events
		WHERE (event_type = 'delegation_decision'
		    OR (event_type = 'gateway_request' AND (tool_name IS NULL OR tool_name = ''))
		    OR event_type = 'rollback_initiated')
		  AND trace_id != ''`
	var args1 []any
	if opts.TraceID != "" {
		q1 += " AND trace_id = ?"
		args1 = append(args1, opts.TraceID)
	}
	if opts.TraceIDPrefix != "" {
		q1 += " AND trace_id LIKE ?"
		args1 = append(args1, opts.TraceIDPrefix+"%")
	}
	if opts.UserID != "" {
		q1 += " AND user_id = ?"
		args1 = append(args1, opts.UserID)
	}
	if opts.Purpose != "" {
		q1 += " AND purpose = ?"
		args1 = append(args1, opts.Purpose)
	}
	if !opts.From.IsZero() {
		q1 += " AND timestamp >= ?"
		args1 = append(args1, opts.From.UTC().Format(sqliteTimeFormat))
	}
	if !opts.Until.IsZero() {
		q1 += " AND timestamp < ?"
		args1 = append(args1, opts.Until.UTC().Format(sqliteTimeFormat))
	}
	if opts.IncidentOnly {
		q1 += " AND EXISTS (SELECT 1 FROM playbook_runs pr WHERE pr.trace_id = audit_events.trace_id)"
	}
	q1 += " GROUP BY trace_id ORDER BY first_event DESC LIMIT ?"
	args1 = append(args1, opts.Limit)

	rows1, err := s.db.QueryContext(ctx, rebind(s.isPostgres, q1), args1...)
	if err != nil {
		return nil, fmt.Errorf("query journey trace ids: %w", err)
	}
	defer rows1.Close()

	var traceIDs []string
	for rows1.Next() {
		var traceID, firstEvent string
		if err := rows1.Scan(&traceID, &firstEvent); err != nil {
			return nil, fmt.Errorf("scan trace id: %w", err)
		}
		traceIDs = append(traceIDs, traceID)
	}
	if err := rows1.Err(); err != nil {
		return nil, err
	}
	if len(traceIDs) == 0 {
		return []JourneySummary{}, nil
	}

	// Step 2: fetch all events for those trace IDs in one query.
	placeholders := strings.Repeat("?,", len(traceIDs))
	placeholders = placeholders[:len(placeholders)-1]
	q2 := fmt.Sprintf(
		`SELECT trace_id, event_type, user_id, user_query, session_agent, decision_agent,
		        decision_category, tool_name, outcome_status, approval_status, timestamp,
		        purpose, purpose_note, origin
		 FROM audit_events
		 WHERE trace_id IN (%s)
		 ORDER BY trace_id, timestamp ASC`, placeholders)
	args2 := make([]any, len(traceIDs))
	for i, id := range traceIDs {
		args2[i] = id
	}

	rows2, err := s.db.QueryContext(ctx, rebind(s.isPostgres, q2), args2...)
	if err != nil {
		return nil, fmt.Errorf("query journey events: %w", err)
	}
	defer rows2.Close()

	type traceData struct {
		startedAt             string
		endedAt               string
		userID                string
		userQuery             string
		purpose               string
		purposeNote           string
		agent                 string // name of the owning agent (orchestrator name when session_agent is set, else sub-agent)
		category              string
		tools                 []string
		delegations           []DelegationSummary
		currentDelegIdx       int // index into delegations for the in-progress delegation; -1 = none
		outcome               string
		origin                string // dispatch path; taken from first tool_execution event
		count                 int
		retryCount            int  // number of tool_retry events in this trace
		sawRequireApproval    bool // true if a require_approval policy decision was seen
		hasMismatch           bool // true when any delegation_verification event has mismatch=true
		hasTargetDrift        bool // true when any delegation_verification event has target_drift_detected outcome
		hasProtocolViolation  bool // true when any delegation_verification event has protocol_violation outcome
		hasUnverifiedEvidence bool // true when any delegation_verification event has unverified_evidence outcome
	}

	// Preserve the order returned by step 1.
	byTrace := make(map[string]*traceData, len(traceIDs))
	for _, id := range traceIDs {
		byTrace[id] = &traceData{currentDelegIdx: -1}
	}

	for rows2.Next() {
		var (
			traceID, eventType                                       string
			userID, userQuery, sessionAgent, agent, decisionCategory sql.NullString
			toolName, outcomeStatus, approvalStatus                  sql.NullString
			ts                                                       string
			purposeCol, purposeNoteCol, originCol                    sql.NullString
		)
		if err := rows2.Scan(&traceID, &eventType, &userID, &userQuery, &sessionAgent, &agent,
			&decisionCategory, &toolName, &outcomeStatus, &approvalStatus, &ts,
			&purposeCol, &purposeNoteCol, &originCol); err != nil {
			return nil, fmt.Errorf("scan journey event: %w", err)
		}
		d := byTrace[traceID]
		if d == nil {
			continue
		}
		if d.startedAt == "" || ts < d.startedAt {
			d.startedAt = ts
		}
		if ts > d.endedAt {
			d.endedAt = ts
		}

		// verification_outcome and delegation_verification events are internal plumbing:
		// they contribute to the outcome priority but are NOT counted in event_count
		// and NOT added to tools_used.
		if eventType == string(EventTypeVerificationOutcome) || eventType == string(EventTypeDelegationVerification) {
			if outcomeStatus.Valid && outcomeStatus.String != "" {
				if outcomePriority(outcomeStatus.String) > outcomePriority(d.outcome) {
					d.outcome = outcomeStatus.String
				}
			}
			// Track fabrication mismatches: "unverified_claim" is the outcome stored
			// for delegation_verification events where Mismatch=true.
			if eventType == string(EventTypeDelegationVerification) &&
				outcomeStatus.Valid && outcomeStatus.String == "unverified_claim" {
				d.hasMismatch = true
			}
			// Track target-scope drift: "target_drift_detected" is the outcome
			// stored for delegation_verification events where TargetDrift is
			// non-empty — independent of hasMismatch above (see the tie at
			// outcomePriority 9), so checked separately rather than as an else-if.
			if eventType == string(EventTypeDelegationVerification) &&
				outcomeStatus.Valid && outcomeStatus.String == "target_drift_detected" {
				d.hasTargetDrift = true
			}
			// Track protocol violations: "protocol_violation" is the outcome stored
			// for delegation_verification events where ProtocolViolation=true —
			// independent of hasMismatch/hasTargetDrift above (see the 3-way tie at
			// outcomePriority 9), so checked separately rather than as an else-if.
			if eventType == string(EventTypeDelegationVerification) &&
				outcomeStatus.Valid && outcomeStatus.String == "protocol_violation" {
				d.hasProtocolViolation = true
			}
			// Track unverified evidence: "unverified_evidence" is the outcome stored
			// for delegation_verification events where UnverifiedEvidence is
			// non-empty — independent of hasMismatch/hasTargetDrift/
			// hasProtocolViolation above (see the 4-way tie at outcomePriority 9),
			// so checked separately rather than as an else-if.
			if eventType == string(EventTypeDelegationVerification) &&
				outcomeStatus.Valid && outcomeStatus.String == "unverified_evidence" {
				d.hasUnverifiedEvidence = true
			}
			continue
		}

		d.count++

		if eventType == string(EventTypeDelegation) {
			// delegation_decision may arrive in two contexts:
			//
			//  1. Orchestrator delegation: the orchestrator is the first event seen;
			//     its session_agent (orchestrator name) should always win for d.agent.
			//
			//  2. Playbook escalation: the gateway emits a delegation_decision when
			//     triage escalates to remediation. The gateway_request anchor for the
			//     triage trace already set d.userQuery/d.agent; don't overwrite them
			//     with the internal escalation description.
			//
			// Rule: only set scalar journey fields if not already populated.
			// session_agent (case 1) is always authoritative.
			if userID.Valid && userID.String != "" && d.userID == "" {
				d.userID = userID.String
			}
			if userQuery.Valid && userQuery.String != "" && d.userQuery == "" {
				d.userQuery = userQuery.String
			}
			if purposeCol.Valid && purposeCol.String != "" && d.purpose == "" {
				d.purpose = purposeCol.String
			}
			if purposeNoteCol.Valid && purposeNoteCol.String != "" && d.purposeNote == "" {
				d.purposeNote = purposeNoteCol.String
			}
			// Prefer the session's owning agent name (e.g. "helpdesk_orchestrator")
			// over the sub-agent being delegated to. This makes orchestrator-mediated
			// journeys show the orchestrator as the top-level agent.
			if sessionAgent.Valid && sessionAgent.String != "" {
				d.agent = sessionAgent.String // session_agent is always authoritative
			} else if agent.Valid && agent.String != "" && d.agent == "" {
				d.agent = agent.String // only fall back when no prior agent is known
			}
			if d.category == "" && decisionCategory.Valid && decisionCategory.String != "" {
				d.category = decisionCategory.String
			}
			// Start a new delegation entry. Tools recorded after this event and
			// before the next delegation_decision will be attached to this entry.
			intent := ""
			if userQuery.Valid {
				intent = userQuery.String
			}
			d.delegations = append(d.delegations, DelegationSummary{Intent: intent, Tools: []string{}})
			d.currentDelegIdx = len(d.delegations) - 1
		} else if eventType == string(EventTypeGatewayRequest) {
			// gateway_request is the anchor in gateway NL-query mode.
			// Only use it as a fallback — don't overwrite delegation_decision data.
			if userID.Valid && userID.String != "" && d.userID == "" {
				d.userID = userID.String
			}
			if userQuery.Valid && userQuery.String != "" && d.userQuery == "" {
				d.userQuery = userQuery.String
			}
			if purposeCol.Valid && purposeCol.String != "" && d.purpose == "" {
				d.purpose = purposeCol.String
			}
			if purposeNoteCol.Valid && purposeNoteCol.String != "" && d.purposeNote == "" {
				d.purposeNote = purposeNoteCol.String
			}
			if agent.Valid && agent.String != "" && d.agent == "" {
				d.agent = agent.String
			}
		}

		// Capture origin from the first tool_execution event seen for this trace.
		if eventType == string(EventTypeToolExecution) && d.origin == "" && originCol.Valid && originCol.String != "" {
			d.origin = originCol.String
		}

		// Append every tool call in timestamp order, including repeats.
		// Only tool_execution events are counted — gateway_request events on the
		// direct-tool path also carry a tool_name (gateway-level bookkeeping) and
		// tool_retry events carry a tool_name for re-check loops; neither should
		// inflate tools_used.
		if toolName.Valid && toolName.String != "" && eventType == string(EventTypeToolExecution) {
			d.tools = append(d.tools, toolName.String)
			if d.currentDelegIdx >= 0 {
				d.delegations[d.currentDelegIdx].Tools = append(d.delegations[d.currentDelegIdx].Tools, toolName.String)
			}
		}

		// tool_retry events: count retries but never let their outcome_status
		// ("retrying" / "resolved") overwrite the journey's real outcome.
		if eventType == string(EventTypeToolRetry) {
			d.retryCount++
		} else if outcomeStatus.Valid && outcomeStatus.String != "" {
			status := outcomeStatus.String
			if status == "require_approval" {
				// Record that a human approval was required; we'll upgrade the
				// journey outcome to "approved" at the end if the tool succeeded.
				d.sawRequireApproval = true
			} else if outcomePriority(status) > outcomePriority(d.outcome) {
				d.outcome = status
			}
		}

		// Approval events with status="approved" carry the grant signal.
		if approvalStatus.Valid && approvalStatus.String == "approved" {
			d.sawRequireApproval = true
		}
	}
	if err := rows2.Err(); err != nil {
		return nil, err
	}

	summaries := make([]JourneySummary, 0, len(traceIDs))
	for _, id := range traceIDs {
		d := byTrace[id]
		var durationMs int64
		if d.startedAt != "" && d.endedAt != "" {
			t1, e1 := time.Parse(time.RFC3339Nano, d.startedAt)
			t2, e2 := time.Parse(time.RFC3339Nano, d.endedAt)
			if e1 == nil && e2 == nil {
				durationMs = t2.Sub(t1).Milliseconds()
			}
		}
		tools := d.tools
		if tools == nil {
			tools = []string{}
		}
		// If an approval was required and the tool ran successfully (any positive
		// outcome), upgrade to "approved" so human involvement is visible.
		if d.sawRequireApproval && (d.outcome == "success" || d.outcome == "verified_ok") {
			d.outcome = "approved"
		}
		summaries = append(summaries, JourneySummary{
			TraceID:               id,
			StartedAt:             d.startedAt,
			EndedAt:               d.endedAt,
			DurationMs:            durationMs,
			UserID:                d.userID,
			UserQuery:             d.userQuery,
			Purpose:               d.purpose,
			PurposeNote:           d.purposeNote,
			Agent:                 d.agent,
			Category:              d.category,
			Delegations:           d.delegations,
			ToolsUsed:             tools,
			Outcome:               d.outcome,
			EventCount:            d.count,
			RetryCount:            d.retryCount,
			Origin:                d.origin,
			HasMismatch:           d.hasMismatch,
			HasTargetDrift:        d.hasTargetDrift,
			HasProtocolViolation:  d.hasProtocolViolation,
			HasUnverifiedEvidence: d.hasUnverifiedEvidence,
		})
	}

	// Enrich summaries with incident run IDs: one query, keyed by trace_id.
	if len(summaries) > 0 {
		placeholders := make([]string, len(summaries))
		args := make([]any, len(summaries))
		for i, js := range summaries {
			placeholders[i] = "?"
			args[i] = js.TraceID
		}
		q := "SELECT trace_id, run_id FROM playbook_runs WHERE trace_id IN (" +
			strings.Join(placeholders, ",") + ")"
		runRows, err := s.db.QueryContext(ctx, q, args...)
		if err == nil {
			traceToRunID := make(map[string]string)
			for runRows.Next() {
				var tid, rid string
				if runRows.Scan(&tid, &rid) == nil {
					traceToRunID[tid] = rid
				}
			}
			_ = runRows.Close()
			for i := range summaries {
				summaries[i].IncidentRunID = traceToRunID[summaries[i].TraceID]
			}
		}
	}

	// Enrich summaries with the recovery decision a trace recorded, if any. Its
	// payload lives in the event's raw JSON, not in a column, so it is read here
	// in one query keyed by trace_id; the latest event of a trace wins.
	if len(summaries) > 0 {
		placeholders := make([]string, len(summaries))
		args := make([]any, len(summaries))
		for i, js := range summaries {
			placeholders[i] = "?"
			args[i] = js.TraceID
		}
		q := "SELECT trace_id, raw_json FROM audit_events WHERE event_type = '" + string(EventTypeRecoveryDecision) +
			"' AND trace_id IN (" + strings.Join(placeholders, ",") + ") ORDER BY timestamp ASC"
		if rdRows, err := s.db.QueryContext(ctx, q, args...); err == nil {
			latest := make(map[string]*RecoveryDecision)
			for rdRows.Next() {
				var tid, raw string
				if rdRows.Scan(&tid, &raw) != nil {
					continue
				}
				var ev Event
				if json.Unmarshal([]byte(raw), &ev) == nil && ev.RecoveryDecision != nil {
					latest[tid] = ev.RecoveryDecision
				}
			}
			_ = rdRows.Close()
			for i := range summaries {
				if d := latest[summaries[i].TraceID]; d != nil {
					summaries[i].RecoveryDecision = d.Decision
					summaries[i].RecoveryVerdict = recoveryVerdictOf(d)
				}
			}
		}
	}

	// Post-aggregation filters (applied in Go after SQL aggregation).
	if opts.Category != "" {
		summaries = filterJourneys(summaries, func(j JourneySummary) bool {
			return j.Category == opts.Category
		})
	}
	if opts.Outcome != "" {
		summaries = filterJourneys(summaries, func(j JourneySummary) bool {
			return j.Outcome == opts.Outcome
		})
	}
	if opts.HasRetries {
		summaries = filterJourneys(summaries, func(j JourneySummary) bool {
			return j.RetryCount > 0
		})
	}
	if opts.Origin != "" {
		summaries = filterJourneys(summaries, func(j JourneySummary) bool {
			return j.Origin == opts.Origin
		})
	}

	return summaries, nil
}

// GetTraceIDByRunID returns the trace_id stored on a playbook run, or "" if the
// run does not exist or has no trace. Used to translate a plr_* run ID into a
// trace_id so that QueryJourneys can locate the journey for that run.
func (s *Store) GetTraceIDByRunID(ctx context.Context, runID string) (string, error) {
	var traceID string
	err := s.db.QueryRowContext(ctx,
		rebind(s.isPostgres, "SELECT COALESCE(trace_id, '') FROM playbook_runs WHERE run_id = ? LIMIT 1"),
		runID).Scan(&traceID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return traceID, err
}

// outcomePriority returns the severity rank for a journey outcome string.
// Higher priority outcomes win when aggregating events within a trace.
//
//	unverified_claim(9) = target_drift_detected(9) = protocol_violation(9) = unverified_evidence(9) > error(8) > denied(7) > escalation_required(6) > verified_failed(5)
//	> verified_warning(4) > approved(3) > verified_ok(2) > success(1) > verified(0.5) > unknown(0)
//
// unverified_claim, target_drift_detected, protocol_violation, and unverified_evidence
// are deliberately tied, not ranked — all four represent "this agent's output can't be
// trusted as-is" for different reasons (no evidence at all, evidence pointing at the
// wrong target, the agent skipping the required response protocol entirely, or a cited
// EVIDENCE quote that never appeared in any real tool output), not different
// severities. The tie is safe because HasMismatch/HasTargetDrift/HasProtocolViolation/
// HasUnverifiedEvidence on JourneySummary are computed independently of which outcome
// string wins this priority comparison, so a trace where multiple fire is still fully
// discoverable via any of the booleans even though only one outcome string is
// displayed.
func outcomePriority(o string) int {
	switch o {
	case "unverified_claim":
		return 9
	case "target_drift_detected":
		return 9
	case "protocol_violation":
		return 9
	case "unverified_evidence":
		return 9
	case "error":
		return 8
	case "denied":
		return 7
	case "escalation_required":
		return 6
	case "verified_failed":
		return 5
	case "verified_warning":
		return 4
	case "approved":
		return 3
	case "verified_ok":
		return 2
	case "success":
		return 1
	case "verified":
		return 0 // clean verification doesn't override a real outcome
	default:
		return 0
	}
}

// filterJourneys returns a new slice containing only journeys for which keep returns true.
func filterJourneys(journeys []JourneySummary, keep func(JourneySummary) bool) []JourneySummary {
	out := journeys[:0]
	for _, j := range journeys {
		if keep(j) {
			out = append(out, j)
		}
	}
	return out
}

// VerifyIntegrity verifies the hash chain integrity of the audit log.
func (s *Store) VerifyIntegrity(ctx context.Context) (ChainStatus, error) {
	events, err := s.allEventsInOrder(ctx)
	if err != nil {
		return ChainStatus{}, err
	}
	return VerifyChainStatus(events), nil
}

// allEventsInOrder reads the whole chain in the order it was written.
func (s *Store) allEventsInOrder(ctx context.Context) ([]Event, error) {
	// Query events in insertion order (id ASC).
	// The hash chain links events in the order they were inserted into the DB,
	// NOT by their Timestamp field. Events can arrive out of timestamp order
	// (e.g., a gateway event has Timestamp=request-start but is inserted AFTER
	// the agent event that was recorded mid-request), so sorting by timestamp
	// would produce a different order than the chain was built in.
	rows, err := s.db.QueryContext(ctx, `SELECT raw_json FROM audit_events ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query events for verify: %w", err)
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var rawJSON string
		if err := rows.Scan(&rawJSON); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		var event Event
		if err := json.Unmarshal([]byte(rawJSON), &event); err != nil {
			return nil, fmt.Errorf("unmarshal event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// GetLastHash returns the hash of the most recent event.
func (s *Store) GetLastHash() string {
	s.hashMu.Lock()
	defer s.hashMu.Unlock()
	return s.lastHash
}

// DB returns the underlying database connection for shared access.
func (s *Store) DB() *rebindDB {
	return s.db
}

// Close closes the store and releases resources.
func (s *Store) Close() error {
	s.mu.Lock()
	for _, conn := range s.listeners {
		conn.Close()
	}
	s.listeners = nil
	s.mu.Unlock()

	if s.socketPath != "" {
		os.Remove(s.socketPath)
	}

	return s.db.Close()
}

// startSocketListener starts a Unix socket for real-time event notifications.
func (s *Store) startSocketListener() error {
	// Remove existing socket file.
	os.Remove(s.socketPath)

	listener, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return err
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return // Listener closed
			}

			s.mu.Lock()
			s.listeners = append(s.listeners, conn)
			s.mu.Unlock()
		}
	}()

	return nil
}

// notifyListeners sends an event to all connected listeners.
// Writes are dispatched in a goroutine so Record() returns immediately and
// slow consumers don't block audit ingestion. Dead connections are pruned
// after each notification pass.
func (s *Store) notifyListeners(eventJSON []byte) {
	// Snapshot the listener list under a read lock — no I/O while holding the lock,
	// and no lock-upgrade race from the old RLock→Lock pattern.
	s.mu.RLock()
	if len(s.listeners) == 0 {
		s.mu.RUnlock()
		return
	}
	conns := make([]net.Conn, len(s.listeners))
	copy(conns, s.listeners)
	s.mu.RUnlock()

	// Copy the payload; eventJSON is owned by the caller and must not be mutated.
	data := make([]byte, len(eventJSON)+1)
	copy(data, eventJSON)
	data[len(eventJSON)] = '\n'

	go func() {
		var dead []net.Conn
		for _, conn := range conns {
			// Allow clients up to 5 s to drain their receive buffer before
			// we consider them dead (e.g. secbot may be mid-incident-creation).
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Write(data); err != nil {
				conn.Close()
				dead = append(dead, conn)
			}
		}
		if len(dead) == 0 {
			return
		}
		deadSet := make(map[net.Conn]bool, len(dead))
		for _, c := range dead {
			deadSet[c] = true
		}
		s.mu.Lock()
		live := make([]net.Conn, 0, len(s.listeners))
		for _, c := range s.listeners {
			if !deadSet[c] {
				live = append(live, c)
			}
		}
		s.listeners = live
		s.mu.Unlock()
	}()
}

// RedactDSN returns dsn safe to log: a postgres:// or postgresql:// DSN has
// its userinfo password and any password= query parameter replaced with
// "xxxxx"; anything else (a SQLite file path) is returned unchanged. A DSN
// that doesn't parse as a URL is reduced to its scheme rather than risk
// echoing a password back.
func RedactDSN(dsn string) string {
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return dsn
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn[:strings.Index(dsn, "://")+3] + "<unparseable DSN redacted>"
	}
	if q := u.Query(); q.Has("password") {
		q.Set("password", "xxxxx")
		u.RawQuery = q.Encode()
	}
	return u.Redacted()
}
