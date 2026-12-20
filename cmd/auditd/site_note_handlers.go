package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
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

// siteNoteServer serves the /v1/fleet/site-notes routes. auditStore, when set, receives a
// site_note event for every change.
type siteNoteServer struct {
	store      *audit.SiteNoteStore
	authorizer *authz.Authorizer
	auditStore *audit.Store
	// playbooks, when set, lets a new note be checked against the series that exist.
	playbooks *audit.PlaybookStore
}

// createdNote is the answer to a create: the note, and anything worth saying about it that
// did not stop it being recorded. The note's own fields stay at the top level.
type createdNote struct {
	*audit.SiteNote
	Warnings []string `json:"warnings,omitempty"`
}

// maxSeriesSuggestions bounds the "did you mean" list.
const maxSeriesSuggestions = 3

// seriesWarnings says so when a note names a series no playbook version belongs to. It warns
// and does not refuse: knowledge can be written ahead of a playbook that does not exist yet,
// but a typo would otherwise record fine and never reach anything. Close matches are named,
// since a typo is the likely case. It says nothing when the playbooks cannot be read.
func (s *siteNoteServer) seriesWarnings(r *http.Request, series string) []string {
	if s.playbooks == nil {
		return nil
	}
	all, err := s.playbooks.List(r.Context(), audit.PlaybookListQuery{IncludeSystem: true})
	if err != nil {
		slog.Warn("site note: could not read the playbooks to check the series", "series", series, "err", err)
		return nil
	}
	known := map[string]bool{}
	for _, pb := range all {
		known[pb.SeriesID] = true
	}
	if known[series] {
		return nil
	}
	names := make([]string, 0, len(known))
	for id := range known {
		names = append(names, id)
	}
	msg := fmt.Sprintf("no playbook series %q exists, so this note reaches nothing until one does", series)
	if close := closestSeries(series, names, maxSeriesSuggestions); len(close) > 0 {
		msg += ". Did you mean " + strings.Join(close, ", ") + "?"
	}
	return []string{msg}
}

// closestSeries returns up to n of names within a small edit distance of series, nearest first.
// A name that contains the series or is contained in it counts as close, which catches a
// forgotten suffix (pbs_connection for pbs_connection_remediate).
func closestSeries(series string, names []string, n int) []string {
	type cand struct {
		name string
		dist int
	}
	var cands []cand
	for _, name := range names {
		d := editDistance(series, name)
		if d <= 3 || (len(series) >= 6 && (strings.Contains(name, series) || strings.Contains(series, name))) {
			cands = append(cands, cand{name, d})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		return cands[i].name < cands[j].name
	})
	var out []string
	for i := 0; i < len(cands) && i < n; i++ {
		out = append(out, cands[i].name)
	}
	return out
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// recordChange writes the site_note audit event for a change that has already happened. Like
// an activation, it is best effort in the sense that the change stands: a failure is logged
// loudly, not turned into an error that would suggest nothing changed.
func (s *siteNoteServer) recordChange(r *http.Request, kind string, n *audit.SiteNote, digest, by, reason, playbookID string) {
	if s.auditStore == nil {
		return
	}
	if digest == "" {
		digest = n.Digest()
	}
	ev := audit.NewSiteNoteEvent(audit.SiteNoteChange{
		Kind: kind, NoteID: n.NoteID, SeriesID: n.SeriesID, Status: n.Status, Source: n.Source, RunID: n.RunID,
		ContentDigest: digest, ValidUntil: n.ValidUntil, ReviewBy: n.ReviewBy,
		PlaybookID: playbookID, By: by, Reason: reason,
	})
	if err := s.auditStore.Record(r.Context(), ev); err != nil {
		slog.Error("site note changed but its audit event could not be recorded",
			"note", n.NoteID, "series", n.SeriesID, "kind", kind, "err", err)
	}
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

// verifiedCaller says whether the caller's identity was established by a provider that checks it (a static
// user or API key, or a JWT), as opposed to the name any request can carry in X-User, which the "none"
// provider (the default) accepts as it comes: its principal has AuthMethod "header". An act whose record
// has to be believable (a waiver) is refused when this is false.
func verifiedCaller(r *http.Request) bool {
	p := authz.PrincipalFromContext(r.Context())
	switch p.AuthMethod {
	case "static", "api_key", "jwt":
		return p.EffectiveID() != ""
	}
	return false
}

// requirePerson is callerID for an act that has to be a person's: recording, confirming, retiring
// or redacting a note. When the caller is a service account acting for nobody the service knows
// (the gateway's own account with an X-User that matched no user, a typo for instance) the
// "author" would be the service, and a note would carry the name of a machine as the one who
// said it. That is refused, and says why. The "used" route is the gateway's own act and keeps
// callerID.
//
// what names the act in the message ("a note", "a closure"): the same refusal is used by the closure
// and the fork acknowledgement, and a closure that said "a note needs a named person" misled.
func requirePerson(r *http.Request, what string) (string, error) {
	p := authz.PrincipalFromContext(r.Context())
	if p.Service != "" && p.OperatorID == "" {
		return "", fmt.Errorf("%s needs a named person, and the caller is the service account %q acting for nobody the service knows (X-User %q matches no user): check the operator's spelling", what, p.Service, r.Header.Get("X-User"))
	}
	return callerID(r), nil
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
// role, and proposed otherwise. A gate flag, or a follow-up filed from a postmortem, is
// always born proposed, whoever raises it: confirming it is a later, deliberate act.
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
	author, err := requirePerson(r, "a note")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	status := audit.NoteProposed
	if req.Source == audit.NotePreRegistered && s.mayConfirm(r) {
		status = audit.NoteConfirmed
	}
	n := &audit.SiteNote{
		SeriesID: req.SeriesID, Text: req.Text, AppliesTo: req.AppliesTo,
		Status: status, Source: req.Source, RunID: req.RunID,
		CreatedBy: author, ValidUntil: validUntil, ReviewBy: reviewBy,
	}
	if err := s.store.Create(r.Context(), n); err != nil {
		answerNoteError(w, "create site note", err)
		return
	}
	s.recordChange(r, audit.NoteChangeRecorded, n, "", n.CreatedBy, "", "")
	writeNoteJSON(w, http.StatusCreated, createdNote{SiteNote: n, Warnings: s.seriesWarnings(r, n.SeriesID)})
}

// handleList: GET /v1/fleet/site-notes?series_id=&status=&eligible=true&used_by=<playbook_id>.
// eligible=true is what a new version may be synthesized with (confirmed and not
// expired) and needs series_id; it replaces status. used_by is the notes a given version
// was synthesized with, and replaces the other filters.
func (s *siteNoteServer) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var notes []*audit.SiteNote
	var err error
	if pb := q.Get("used_by"); pb != "" {
		// The notes a playbook version was synthesized with, whatever their status now.
		notes, err = s.store.UsedBy(r.Context(), pb)
	} else if q.Get("eligible") == "true" {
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
	by, err := requirePerson(r, "a note")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n, err := s.store.Confirm(r.Context(), r.PathValue("noteID"), by)
	if err != nil {
		answerNoteError(w, "confirm site note", err)
		return
	}
	s.recordChange(r, audit.NoteChangeConfirmed, n, "", by, "", "")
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
	by, err := requirePerson(r, "a note")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n, err := s.store.Retire(r.Context(), r.PathValue("noteID"), by, body.Reason)
	if err != nil {
		answerNoteError(w, "retire site note", err)
		return
	}
	s.recordChange(r, audit.NoteChangeRetired, n, "", by, n.RetiredReason, "")
	writeNoteJSON(w, http.StatusOK, n)
}

// handleRedact: POST /v1/fleet/site-notes/{noteID}/redact {"reason": "..."}. Admin only: it is
// the one way a note's words leave the system. The note stays, retired, with its links; its
// audit event carries the digest of what was removed.
func (s *siteNoteServer) handleRedact(w http.ResponseWriter, r *http.Request) {
	if s.authorizer != nil && s.authorizer.Require(authz.PrincipalFromContext(r.Context()), s.authorizer.AdminRole()) != nil {
		http.Error(w, "redacting a site note takes the "+s.authorizer.AdminRole()+" role", http.StatusForbidden)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, `a reason is required to redact a note: {"reason": "..."}`, http.StatusBadRequest)
		return
	}
	by, err := requirePerson(r, "a note")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n, digest, err := s.store.Redact(r.Context(), r.PathValue("noteID"), by, body.Reason)
	if err != nil {
		answerNoteError(w, "redact site note", err)
		return
	}
	s.recordChange(r, audit.NoteChangeRedacted, n, digest, by, body.Reason, "")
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
	n, err := s.store.Get(r.Context(), id)
	if err != nil {
		answerNoteError(w, "read site note", err)
		return
	}
	if err := s.store.RecordUse(r.Context(), id, body.PlaybookID); err != nil {
		answerNoteError(w, "record site note use", err)
		return
	}
	s.recordChange(r, audit.NoteChangeUsed, n, "", callerID(r), "", body.PlaybookID)
	w.WriteHeader(http.StatusNoContent)
}
