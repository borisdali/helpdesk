package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"helpdesk/internal/audit"
)

// maxRunUsageBody bounds a usage report: it is a handful of short fields.
const maxRunUsageBody = 64 << 10

// handleAddRunUsage handles POST /v1/fleet/playbook-runs/{runID}/usage.
// The gateway reports what an agent said its hop used (the model, the build of the agent, the tokens), and the report is ADDED to
// the run's usage: one run can involve several calls to an agent. Only a run that is on record can have usage, so a report cannot
// invent one.
func (s *playbookRunServer) handleAddRunUsage(w http.ResponseWriter, r *http.Request) {
	if s.usageStore == nil {
		http.Error(w, "run usage store not configured", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("runID")
	if runID == "" {
		http.Error(w, "runID is required", http.StatusBadRequest)
		return
	}
	var u audit.RunUsage
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRunUsageBody)).Decode(&u); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	u.RunID = runID
	if err := u.Validate(); err != nil {
		http.Error(w, "invalid usage: "+err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.store.GetByRunID(r.Context(), runID); errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "run "+runID+" is not on record", http.StatusNotFound)
		return
	} else if err != nil {
		slog.Error("failed to look up the run for its usage", "run_id", runID, "err", err)
		http.Error(w, "failed to look up the run", http.StatusInternalServerError)
		return
	}
	saved, err := s.usageStore.Add(r.Context(), u)
	if err != nil {
		slog.Error("failed to record run usage", "run_id", runID, "err", err)
		http.Error(w, "failed to record the usage", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(saved) //nolint:errcheck
}

// handleGetRunUsage handles GET /v1/fleet/playbook-runs/{runID}/usage. 404 when nothing was reported for the run: a run with no
// usage on record (an older run, an agent that did not report) is not a run that used nothing.
func (s *playbookRunServer) handleGetRunUsage(w http.ResponseWriter, r *http.Request) {
	if s.usageStore == nil {
		http.Error(w, "run usage store not configured", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("runID")
	if runID == "" {
		http.Error(w, "runID is required", http.StatusBadRequest)
		return
	}
	u, err := s.usageStore.Get(r.Context(), runID)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "no usage reported for run", http.StatusNotFound)
		return
	} else if err != nil {
		slog.Error("failed to get run usage", "run_id", runID, "err", err)
		http.Error(w, "failed to get the usage", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(u) //nolint:errcheck
}
