package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// capturedFaultServer serves /v1/captures: real incidents proposed as faults (internal/audit/captured_fault_store.go). A capture
// is a pointer at a catalog fault and some quoted facts; it runs nothing. Anyone who can read incidents may propose one. Approving
// or rejecting it is a decision about what may later be replayed against infrastructure, so it takes the dba_lead role (the route
// table) and a person whose identity a provider has verified (this handler): under the default "none" provider the name on the
// decision would be the caller's own word.
type capturedFaultServer struct {
	store      *audit.CaptureStore
	auditStore *audit.Store
	// recordEvent writes the capture event; nil means auditStore.Record. A test replaces it to make that step fail.
	recordEvent func(context.Context, *audit.Event) error
}

// maxCaptureBody bounds what a capture may weigh: a handful of short fields, quoted facts and at most audit.MaxCaptureHops hops.
const maxCaptureBody = 1 << 20

func (s *capturedFaultServer) event(ctx context.Context, c audit.CapturedFault) (string, error) {
	ev := &audit.Event{
		EventType:     audit.EventTypeCapturedFault,
		TraceID:       c.CaptureID,
		Origin:        "gateway",
		ActionClass:   audit.ActionRead,
		CapturedFault: &c,
	}
	record := s.recordEvent
	if record == nil {
		record = s.auditStore.Record
	}
	if err := record(ctx, ev); err != nil {
		return "", err
	}
	return ev.EventID, nil
}

// handleProposeCapture records a capture of an incident.
// POST /v1/captures
func (s *capturedFaultServer) handleProposeCapture(w http.ResponseWriter, r *http.Request) {
	var c audit.CapturedFault
	r.Body = http.MaxBytesReader(w, r.Body, maxCaptureBody)
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	who, err := requirePerson(r, "a capture")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if strings.TrimSpace(who) == "" {
		http.Error(w, "a capture names who proposed it, and the caller is nobody the service knows", http.StatusForbidden)
		return
	}
	// What the server knows, it says: the writer chooses none of these.
	c.CaptureID = audit.NewCaptureID()
	c.ProposedBy = who
	c.ProposedUnverified = !verifiedCaller(r) // with no provider checking, the name is the caller's word, and the record says so
	c.ProposedAt = time.Now().UTC()
	c.AuditEventID = ""
	c.ReviewedBy, c.ReviewNote, c.ReviewedAt = "", "", time.Time{}
	if err := c.Validate(); err != nil {
		http.Error(w, "invalid capture: "+err.Error(), http.StatusBadRequest)
		return
	}
	saved, err := s.store.Save(c)
	switch {
	case errors.Is(err, audit.ErrCaptureExists):
		http.Error(w, "this incident already has a capture that was not rejected: "+err.Error(), http.StatusConflict)
		return
	case err != nil:
		slog.Error("failed to save captured fault", "capture", c.CaptureID, "err", err)
		http.Error(w, "failed to save the capture: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The event is the authority, and the row is the query path. A row with no event must not stay: it is rolled back.
	evID, err := s.event(r.Context(), saved)
	if err != nil {
		slog.Error("failed to record captured fault event", "capture", saved.CaptureID, "err", err)
		if derr := s.store.Discard(saved.CaptureID); derr != nil {
			slog.Error("could not roll back a capture whose event failed", "capture", saved.CaptureID, "err", derr)
		}
		http.Error(w, "failed to record the capture event: nothing was recorded", http.StatusInternalServerError)
		return
	}
	if err := s.store.SetAuditEventID(saved.CaptureID, evID); err != nil {
		slog.Error("capture event recorded but its id could not be stored", "capture", saved.CaptureID, "event", evID, "err", err)
	}
	saved.AuditEventID = evID
	slog.Info("captured fault proposed", "capture", saved.CaptureID, "incident", saved.EntryRunID, "status", saved.Status,
		"based_on", saved.BasedOn, "by", saved.ProposedBy, "event", evID)
	writeCaptureJSON(w, http.StatusCreated, saved)
}

type reviewCaptureRequest struct {
	Note string `json:"note"`
	// Criteria are added by an approval to what the capture is judged by. Only kind and text are taken: the source is the person's,
	// set by the store, never by the caller.
	Criteria []struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
	} `json:"criteria,omitempty"`
}

func (s *capturedFaultServer) review(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A decision that has to be attributable is refused, not recorded as unverified, when no provider checks who is asking.
		if !verifiedCaller(r) {
			http.Error(w, "approving or rejecting a captured fault needs an identity provider: with none enforcing, the name on the "+
				"decision would be the caller's own word and the record would prove nothing (set HELPDESK_IDENTITY_PROVIDER=static or jwt)",
				http.StatusForbidden)
			return
		}
		who, err := requirePerson(r, "a decision on a captured fault")
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		var body reviewCaptureRequest
		r.Body = http.MaxBytesReader(w, r.Body, maxCaptureBody)
		// An empty body is an approval with no note; anything else that does not parse is the caller's to fix.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		note := strings.TrimSpace(body.Note)
		if decision == audit.CaptureRejected && note == "" {
			http.Error(w, `a rejection says why, so the next person to capture this incident does not repeat it: {"note": "..."}`, http.StatusBadRequest)
			return
		}
		id := r.PathValue("captureID")
		var extra []audit.CaptureCriterion
		for _, cr := range body.Criteria {
			extra = append(extra, audit.CaptureCriterion{Kind: cr.Kind, Text: cr.Text})
		}
		rec, err := s.store.ReviewWith(id, decision, who, note, extra)
		switch {
		case errors.Is(err, audit.ErrCaptureNotFound):
			http.Error(w, "captured fault not found", http.StatusNotFound)
			return
		case errors.Is(err, audit.ErrCaptureNotReviewable):
			http.Error(w, "only a proposed capture can be decided: this one is already decided or was never a proposal", http.StatusConflict)
			return
		case errors.Is(err, audit.ErrCaptureInvalid):
			// The store's own refusals (a note that carries a connection string, a name too long) are the caller's to fix.
			http.Error(w, "invalid review: "+err.Error(), http.StatusBadRequest)
			return
		case err != nil:
			slog.Error("failed to review captured fault", "capture", id, "err", err)
			http.Error(w, "failed to record the decision: "+err.Error(), http.StatusInternalServerError)
			return
		}
		evID, err := s.event(r.Context(), rec)
		if err != nil {
			slog.Error("captured fault reviewed but its event could not be recorded", "capture", id, "decision", decision, "err", err)
			http.Error(w, "the decision was stored but its audit event could not be recorded: tell an administrator before relying on it", http.StatusInternalServerError)
			return
		}
		if err := s.store.SetAuditEventID(id, evID); err != nil {
			slog.Error("review event recorded but its id could not be stored", "capture", id, "event", evID, "err", err)
		}
		rec.AuditEventID = evID
		slog.Info("captured fault reviewed", "capture", id, "decision", decision, "by", who, "event", evID)
		writeCaptureJSON(w, http.StatusOK, rec)
	}
}

// handleListCaptures lists captures, newest first.
// GET /v1/captures?status=&based_on=&series_id=&incident_id=&limit=
func (s *capturedFaultServer) handleListCaptures(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := audit.CaptureQuery{Status: q.Get("status"), BasedOn: q.Get("based_on"), SeriesID: q.Get("series_id"), IncidentID: q.Get("incident_id")}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	out, err := s.store.List(opts)
	if err != nil {
		http.Error(w, "failed to list captures: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if out == nil {
		out = []audit.CapturedFault{}
	}
	writeCaptureJSON(w, http.StatusOK, out)
}

// handleGetCapture returns one capture.
// GET /v1/captures/{captureID}
func (s *capturedFaultServer) handleGetCapture(w http.ResponseWriter, r *http.Request) {
	c, err := s.store.Get(r.PathValue("captureID"))
	if errors.Is(err, audit.ErrCaptureNotFound) {
		http.Error(w, "captured fault not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "failed to read the capture: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeCaptureJSON(w, http.StatusOK, c)
}

func writeCaptureJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}
