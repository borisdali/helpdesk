package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
)

// siteNoteConfirmRole is the role that may confirm or retire a site note, and
// whose author's own pre-registered note is born confirmed. It is the role that
// may already override an approval to force: a note changes what the system will
// do, so it takes the same standing.
const siteNoteConfirmRole = "dba_lead"

// siteNoteServer serves the /v1/fleet/site-notes routes.
type siteNoteServer struct {
	store      *audit.SiteNoteStore
	authorizer *authz.Authorizer
}

type createSiteNoteRequest struct {
	SeriesID   string `json:"series_id"`
	Text       string `json:"text"`
	AppliesTo  string `json:"applies_to,omitempty"`
	Source     string `json:"source,omitempty"` // default "pre-registered"
	RunID      string `json:"run_id,omitempty"` // required for a gate-flag
	ValidUntil string `json:"valid_until,omitempty"`
	ReviewBy   string `json:"review_by,omitempty"`
}

type siteNoteDetail struct {
	*audit.SiteNote
	Uses []*audit.SiteNoteUse `json:"uses"`
}

// callerID names who is acting: the verified identity when there is one, else the
// X-User header. Empty means nobody can be named, which the store refuses.
func callerID(r *http.Request) string {
	if id := authz.PrincipalFromContext(r.Context()).EffectiveID(); id != "" {
		return id
	}
	return r.Header.Get("X-User")
}

// mayConfirm reports whether the caller holds the confirming role (or is an
// admin). With authorization not enforcing, everyone may, as for every other
// role-gated action.
func (s *siteNoteServer) mayConfirm(r *http.Request) bool {
	if s.authorizer == nil {
		return true
	}
	return s.authorizer.Require(authz.PrincipalFromContext(r.Context()), siteNoteConfirmRole) == nil
}

// parseNoteDate reads RFC 3339 or a bare date. A bare date for a deadline
// (valid_until) means the end of that day, so "valid until 2027-01-31" includes
// the 31st; for a review date it means the start of the day.
func parseNoteDate(s string, endOfDay bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is neither an RFC 3339 time nor a YYYY-MM-DD date", s)
	}
	if endOfDay {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t.UTC(), nil
}

// answerNoteError maps a store error to a status: 400 for the caller's to fix, 404
// for no such note, 409 for a transition that does not apply, 500 for the rest.
func answerNoteError(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, audit.ErrNoteInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "site note not found", http.StatusNotFound)
	case errors.Is(err, audit.ErrNoteState):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		slog.Error("site note: "+what, "err", err)
		http.Error(w, "failed to "+what, http.StatusInternalServerError)
	}
}

func writeNoteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

// handleCreate: POST /v1/fleet/site-notes.
//
// A pre-registered note is born confirmed when its author holds the confirming
// role, and proposed otherwise. A gate flag is always born proposed, whoever raises
// it: confirming it is a later, deliberate act.
func (s *siteNoteServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createSiteNoteRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	validUntil, err := parseNoteDate(req.ValidUntil, true)
	if err != nil {
		http.Error(w, "valid_until: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !validUntil.IsZero() && !validUntil.After(now) {
		http.Error(w, "valid_until is already past: a note that has expired would never reach a playbook", http.StatusBadRequest)
		return
	}
	reviewBy, err := parseNoteDate(req.ReviewBy, false)
	if err != nil {
		http.Error(w, "review_by: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Source == "" {
		req.Source = audit.NotePreRegistered
	}
	status := audit.NoteProposed
	if req.Source == audit.NotePreRegistered && s.mayConfirm(r) {
		status = audit.NoteConfirmed
	}
	n := &audit.SiteNote{
		SeriesID: req.SeriesID, Text: req.Text, AppliesTo: req.AppliesTo,
		Status: status, Source: req.Source, RunID: req.RunID,
		CreatedBy: callerID(r), ValidUntil: validUntil, ReviewBy: reviewBy,
	}
	if err := s.store.Create(r.Context(), n); err != nil {
		answerNoteError(w, "create site note", err)
		return
	}
	writeNoteJSON(w, http.StatusCreated, n)
}

// handleList: GET /v1/fleet/site-notes?series_id=&status=&eligible=true.
// eligible=true is what a new version may be synthesized with (confirmed and not
// expired) and needs series_id; it replaces status.
func (s *siteNoteServer) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var notes []*audit.SiteNote
	var err error
	if q.Get("eligible") == "true" {
		if q.Get("series_id") == "" {
			http.Error(w, "eligible=true needs series_id", http.StatusBadRequest)
			return
		}
		notes, err = s.store.Eligible(r.Context(), q.Get("series_id"), time.Now().UTC())
	} else {
		notes, err = s.store.List(r.Context(), audit.SiteNoteQuery{SeriesID: q.Get("series_id"), Status: q.Get("status")})
	}
	if err != nil {
		answerNoteError(w, "list site notes", err)
		return
	}
	if notes == nil {
		notes = []*audit.SiteNote{}
	}
	writeNoteJSON(w, http.StatusOK, notes)
}

// handleGet: GET /v1/fleet/site-notes/{noteID}: the note and the drafts built with it.
func (s *siteNoteServer) handleGet(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.Get(r.Context(), r.PathValue("noteID"))
	if err != nil {
		answerNoteError(w, "read site note", err)
		return
	}
	uses, err := s.store.Uses(r.Context(), n.NoteID)
	if err != nil {
		answerNoteError(w, "read site note uses", err)
		return
	}
	if uses == nil {
		uses = []*audit.SiteNoteUse{}
	}
	writeNoteJSON(w, http.StatusOK, siteNoteDetail{SiteNote: n, Uses: uses})
}

// handleConfirm: POST /v1/fleet/site-notes/{noteID}/confirm. Needs the confirming role.
func (s *siteNoteServer) handleConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.mayConfirm(r) {
		http.Error(w, "confirming a site note takes the "+siteNoteConfirmRole+" role", http.StatusForbidden)
		return
	}
	n, err := s.store.Confirm(r.Context(), r.PathValue("noteID"), callerID(r))
	if err != nil {
		answerNoteError(w, "confirm site note", err)
		return
	}
	writeNoteJSON(w, http.StatusOK, n)
}

// handleRetire: POST /v1/fleet/site-notes/{noteID}/retire {"reason": "..."}. Needs the
// confirming role, and a reason.
func (s *siteNoteServer) handleRetire(w http.ResponseWriter, r *http.Request) {
	if !s.mayConfirm(r) {
		http.Error(w, "retiring a site note takes the "+siteNoteConfirmRole+" role", http.StatusForbidden)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, `a reason is required to retire a note: {"reason": "..."}`, http.StatusBadRequest)
		return
	}
	n, err := s.store.Retire(r.Context(), r.PathValue("noteID"), callerID(r), body.Reason)
	if err != nil {
		answerNoteError(w, "retire site note", err)
		return
	}
	writeNoteJSON(w, http.StatusOK, n)
}

// handleRecordUse: POST /v1/fleet/site-notes/{noteID}/uses {"playbook_id": "..."}.
// The gateway calls it once a draft has been synthesized with the note.
func (s *siteNoteServer) handleRecordUse(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PlaybookID string `json:"playbook_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	id := r.PathValue("noteID")
	if _, err := s.store.Get(r.Context(), id); err != nil {
		answerNoteError(w, "read site note", err)
		return
	}
	if err := s.store.RecordUse(r.Context(), id, body.PlaybookID); err != nil {
		answerNoteError(w, "record site note use", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
