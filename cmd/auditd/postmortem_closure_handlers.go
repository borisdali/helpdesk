package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"helpdesk/internal/audit"
)

// closureServer records and reads the closures of postmortem follow-ups: a named person's decision
// about what came of an incident's breach when the answer is not a lesson in a note (a policy or
// objective changed instead, or nothing will be done and why). See audit.PostmortemClosure.
type closureServer struct {
	store     *audit.Store
	incidents *audit.IncidentStore
}

// handleRecord: POST /v1/postmortem/closures {"run_id","kind","reason","owner","ref"}.
//
// Any authenticated, named person may close, the same standing as writing a note: a closure
// changes nothing the system does, it records a decision. Whether "accepted" should take a role
// (it is a decision about someone else's objective) is the decision-rights question, and is not
// decided here. The closure carries the caller's name from the verified identity, never from the
// body, so it cannot be made in someone else's name.
func (s *closureServer) handleRecord(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID  string `json:"run_id"`
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
		Owner  string `json:"owner"`
		Ref    string `json:"ref"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, `a closure is {"run_id": "plr_...", "kind": "policy|accepted", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	by, err := requirePerson(r, "a closure")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c := audit.PostmortemClosure{RunID: strings.TrimSpace(body.RunID), Kind: body.Kind, Reason: body.Reason, ClosedBy: by, Owner: body.Owner, Ref: body.Ref}
	// Refuse what is wrong with the closure itself first, so a malformed request is told so
	// before it is told the incident is unknown.
	if err := c.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// It is a decision about an incident, so the run has to be one.
	if _, err := s.incidents.GetByEntryRunID(r.Context(), c.RunID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "run "+c.RunID+" is not the entry run of an incident: give the run `vault incidents` lists", http.StatusNotFound)
			return
		}
		slog.Error("failed to look up the incident for a closure", "run", c.RunID, "err", err)
		http.Error(w, "failed to look up the incident", http.StatusInternalServerError)
		return
	}
	ev, err := s.store.RecordPostmortemClosure(r.Context(), c)
	switch {
	case errors.Is(err, audit.ErrClosureInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		slog.Error("failed to record a postmortem closure", "run", c.RunID, "err", err)
		http.Error(w, "failed to record the closure", http.StatusInternalServerError)
		return
	}
	slog.Info("postmortem closed", "run", c.RunID, "kind", c.Kind, "by", by, "ref", c.Ref)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(audit.ClosureRecord{PostmortemClosure: *ev.PostmortemClosure, At: ev.Timestamp, EventID: ev.EventID}) //nolint:errcheck
}

// handleList: GET /v1/postmortem/closures[?run_id=plr_...]. Every closure on record, oldest
// first, so a later one can be told from the earlier one it supersedes.
func (s *closureServer) handleList(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.PostmortemClosures(r.Context(), r.URL.Query().Get("run_id"))
	if err != nil {
		slog.Error("failed to read postmortem closures", "err", err)
		http.Error(w, "failed to read the closures", http.StatusInternalServerError)
		return
	}
	if recs == nil {
		recs = []audit.ClosureRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(recs) //nolint:errcheck
}
