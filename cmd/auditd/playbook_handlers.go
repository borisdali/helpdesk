package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// playbookServer handles HTTP endpoints for fleet playbook management.
type playbookServer struct {
	store         *audit.PlaybookStore
	runStore      *audit.PlaybookRunStore
	feedbackStore *audit.RunFeedbackStore
	// auditStore receives the playbook_activated events. Nil (the tests that do not
	// care) records none.
	auditStore *audit.Store
}

func (s *playbookServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var pb audit.Playbook
	if err := json.Unmarshal(body, &pb); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if pb.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if pb.Description == "" {
		http.Error(w, "description is required", http.StatusBadRequest)
		return
	}
	if err := s.store.Create(r.Context(), &pb); err != nil {
		slog.Error("failed to create playbook", "err", err)
		http.Error(w, "failed to create playbook", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(pb) //nolint:errcheck
}

func (s *playbookServer) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	pb, err := s.store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		slog.Error("failed to get playbook", "err", err)
		http.Error(w, "failed to get playbook", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(pb) //nolint:errcheck
}

func (s *playbookServer) handleList(w http.ResponseWriter, r *http.Request) {
	q := audit.DefaultPlaybookListQuery()
	switch r.URL.Query().Get("active_only") {
	case "false":
		q.ActiveOnly = false
	case "true":
		q.ActiveOnly = true
	}
	if r.URL.Query().Get("include_system") == "false" {
		q.IncludeSystem = false
	}
	if v := r.URL.Query().Get("series_id"); v != "" {
		q.SeriesID = v
	}
	if v := r.URL.Query().Get("source"); v != "" {
		q.Source = v
	}

	playbooks, err := s.store.List(r.Context(), q)
	if err != nil {
		slog.Error("failed to list playbooks", "err", err)
		http.Error(w, "failed to list playbooks", http.StatusInternalServerError)
		return
	}
	if playbooks == nil {
		playbooks = []*audit.Playbook{}
	}

	// Inject run stats inline so callers don't need a second request per playbook.
	if s.runStore != nil && len(playbooks) > 0 {
		seriesIDs := make([]string, 0, len(playbooks))
		for _, pb := range playbooks {
			if pb.SeriesID != "" {
				seriesIDs = append(seriesIDs, pb.SeriesID)
			}
		}
		if statsMap, err := s.runStore.StatsBatch(r.Context(), seriesIDs); err == nil {
			for _, pb := range playbooks {
				if st, ok := statsMap[pb.SeriesID]; ok {
					// Merge accuracy from feedback store when available.
					if s.feedbackStore != nil {
						if fbStats, err := s.feedbackStore.StatsBySeries(r.Context(), pb.SeriesID); err == nil {
							st.FeedbackCount = fbStats.FeedbackCount
							st.CorrectCount = fbStats.CorrectCount
							st.AccuracyRate = fbStats.AccuracyRate
							st.AtGateCount = fbStats.AtGateCount
							st.AtGateCorrect = fbStats.AtGateCorrect
							st.AtGateAccuracyRate = fbStats.AtGateAccuracyRate
							st.PostIncidentCount = fbStats.PostIncidentCount
							st.PostIncidentCorrect = fbStats.PostIncidentCorrect
							st.PostIncidentAccuracyRate = fbStats.PostIncidentAccuracyRate
							st.RemediationFeedbackCount = fbStats.RemediationFeedbackCount
							st.RemediationCorrectCount = fbStats.RemediationCorrectCount
							st.RemediationAccuracyRate = fbStats.RemediationAccuracyRate
							st.RemediationAtGateCount = fbStats.RemediationAtGateCount
							st.RemediationAtGateCorrect = fbStats.RemediationAtGateCorrect
							st.RemediationPostIncidentCount = fbStats.RemediationPostIncidentCount
							st.RemediationPostIncidentCorrect = fbStats.RemediationPostIncidentCorrect
						}
					}
					pb.Stats = st
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"playbooks": playbooks}) //nolint:errcheck
}

func (s *playbookServer) handleUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var pb audit.Playbook
	if err := json.Unmarshal(body, &pb); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if pb.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if pb.Description == "" {
		http.Error(w, "description is required", http.StatusBadRequest)
		return
	}
	pb.PlaybookID = id
	if err := s.store.Update(r.Context(), &pb); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, audit.ErrSystemPlaybook) {
			http.Error(w, "system playbooks are read-only", http.StatusBadRequest)
			return
		}
		slog.Error("failed to update playbook", "err", err)
		http.Error(w, "failed to update playbook", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(pb) //nolint:errcheck
}

func (s *playbookServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	if err := s.store.Delete(r.Context(), id); err != nil {
		if errors.Is(err, audit.ErrSystemPlaybook) {
			http.Error(w, "system playbooks are read-only", http.StatusBadRequest)
			return
		}
		slog.Error("failed to delete playbook", "err", err)
		http.Error(w, "failed to delete playbook", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSetJudgeVerdict records a judge verdict on a draft playbook.
func (s *playbookServer) handleSetJudgeVerdict(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	var body struct {
		Verdict    string `json:"verdict"`
		JudgeModel string `json:"judge_model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Verdict == "" {
		http.Error(w, "verdict is required", http.StatusBadRequest)
		return
	}
	if err := s.store.SetJudgeVerdict(r.Context(), id, body.Verdict, body.JudgeModel); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		slog.Error("failed to set judge verdict", "id", id, "err", err)
		http.Error(w, "failed to record judge verdict", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleActivate promotes a playbook version: deactivates all other versions in its
// series and marks the target active. Returns the updated playbook.
func (s *playbookServer) handleActivate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	body, ok := readActivationBody(w, r)
	if !ok {
		return
	}
	reason := body.Reason
	// An activation is a person's act: a service account acting for nobody the service knows is refused,
	// as it is for a note, so the event never carries the name of a machine as the one who decided.
	if _, perr := requirePerson(r, "an activation"); perr != nil {
		http.Error(w, perr.Error(), http.StatusBadRequest)
		return
	}
	// The judge's verdict is checked HERE, not only by the client: a call that skips the command line
	// (the client itself prints a curl for it) must not skip the judge. A system version is left to the
	// store, which refuses it in its own words.
	target, gerr := s.store.Get(r.Context(), id)
	if errors.Is(gerr, sql.ErrNoRows) {
		http.Error(w, "playbook not found", http.StatusNotFound)
		return
	}
	if gerr != nil {
		slog.Error("failed to read playbook before activation", "id", id, "err", gerr)
		http.Error(w, "failed to read playbook", http.StatusInternalServerError)
		return
	}
	forced := false
	// Activating the version that is already active changes nothing, so it needs no verdict.
	if target.Source != "system" && !target.IsActive {
		if why := judgeRefusal(target); why != "" {
			if !body.Force {
				http.Error(w, why, http.StatusConflict)
				return
			}
			// A waiver is a decision that has to be attributable. With no identity provider enforcing, the name on
			// it would be the caller's own word, so it is refused, not recorded as unverified.
			if !verifiedCaller(r) {
				http.Error(w, "a waiver needs an identity provider: with none enforcing, the name on it would be the "+
					"caller's own word and the record would prove nothing (set HELPDESK_IDENTITY_PROVIDER=static or jwt). "+
					"The way without a waiver is to have the judge approve the version: faulttest vault playbook diff "+id+" --judge", http.StatusForbidden)
				return
			}
			// ...and it has to say why. A waiver with no reason is a decision nobody can read afterwards.
			if reason == "" {
				http.Error(w, `a waiver needs a reason: say why the judge's verdict is being set aside: {"reason": "...", "force": true}`, http.StatusBadRequest)
				return
			}
			forced = true
		}
	}
	// The store reports what was active before through activate's result; Activate
	// itself keeps its error-only signature for its other callers, so the previous
	// version is read first.
	before := s.activeBefore(r, id)
	if err := s.store.Activate(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, audit.ErrSystemPlaybook) {
			http.Error(w, "system playbooks cannot be activated via API — managed by system seeder. "+
				"To put a system version back, use rollback with a reason", http.StatusBadRequest)
			return
		}
		slog.Error("failed to activate playbook", "id", id, "err", err)
		http.Error(w, "failed to activate playbook", http.StatusInternalServerError)
		return
	}
	pb, err := s.store.Get(r.Context(), id)
	if err != nil {
		slog.Error("failed to re-fetch playbook after activation", "id", id, "err", err)
		http.Error(w, "activation succeeded but failed to fetch result", http.StatusInternalServerError)
		return
	}
	s.recordActivation(r, audit.ActivationPromote, pb, before, reason, forced)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(pb) //nolint:errcheck
}

// handleRollback puts an earlier version of a series back as the active one, a system
// version included, which activate refuses. A reason is required: it is the record of
// why the version that was live is no longer.
func (s *playbookServer) handleRollback(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		http.Error(w, "missing playbook ID", http.StatusBadRequest)
		return
	}
	reason, ok := readActivationReason(w, r)
	if !ok {
		return
	}
	if reason == "" {
		http.Error(w, `a reason is required to roll back: {"reason": "..."}`, http.StatusBadRequest)
		return
	}
	act, err := s.store.Rollback(r.Context(), id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "playbook not found", http.StatusNotFound)
		return
	case errors.Is(err, audit.ErrAlreadyActive):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case errors.Is(err, audit.ErrNotARollbackTarget):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		slog.Error("failed to roll back playbook", "id", id, "err", err)
		http.Error(w, "failed to roll back playbook", http.StatusInternalServerError)
		return
	}
	pb, err := s.store.Get(r.Context(), id)
	if err != nil {
		slog.Error("failed to re-fetch playbook after rollback", "id", id, "err", err)
		http.Error(w, "rollback succeeded but failed to fetch result", http.StatusInternalServerError)
		return
	}
	s.recordActivation(r, audit.ActivationRollback, pb, previousOf{ID: act.PreviousPlaybookID, Version: act.PreviousVersion}, reason, false)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(pb) //nolint:errcheck
}

// previousOf is the version that was active before an activation.
type previousOf struct{ ID, Version string }

// activeBefore reads the active version of the series the playbook belongs to, other
// than the playbook itself. Empty when it cannot be read: the event then says so and
// the activation is not held up by it.
func (s *playbookServer) activeBefore(r *http.Request, id string) previousOf {
	pb, err := s.store.Get(r.Context(), id)
	if err != nil {
		return previousOf{}
	}
	active, err := s.store.List(r.Context(), audit.PlaybookListQuery{SeriesID: pb.SeriesID, ActiveOnly: true, IncludeSystem: true})
	if err != nil {
		return previousOf{}
	}
	for _, a := range active {
		if a.PlaybookID != id {
			return previousOf{ID: a.PlaybookID, Version: a.Version}
		}
	}
	return previousOf{}
}

// activationBody is the optional JSON body of an activation or a rollback.
type activationBody struct {
	Reason string `json:"reason"`
	// Force activates a version the judge has not approved. It is a waiver: the event says so and who made it.
	// A rollback ignores it, and so does an activation of a version the judge did approve.
	Force bool `json:"force"`
}

// readActivationBody reads the optional {"reason": "...", "force": true} body. An absent body is
// no reason and no force; a body that is not JSON is refused.
func readActivationBody(w http.ResponseWriter, r *http.Request) (activationBody, bool) {
	if r.Body == nil {
		return activationBody{}, true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return activationBody{}, false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return activationBody{}, true
	}
	var body activationBody
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return activationBody{}, false
	}
	body.Reason = strings.TrimSpace(body.Reason)
	return body, true
}

// readActivationReason reads only the reason of an activation body.
func readActivationReason(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, ok := readActivationBody(w, r)
	return body.Reason, ok
}

// judgeRefusal is why a version may not be activated without force, or "" when the judge approved it.
// The judge is a gate against accidents, not a prediction of improvement; but a version it rejected, or
// never saw, does not go live without someone saying so on purpose. This was checked only by the
// command-line client until v0.37, so a direct call to the API skipped it.
func judgeRefusal(pb *audit.Playbook) string {
	if pb.JudgeVerdict == "APPROVE" {
		return ""
	}
	if pb.JudgeVerdict == "" {
		return "version " + pb.PlaybookID + " has no judge verdict, so nobody has reviewed it yet: " +
			"review it (faulttest vault playbook diff " + pb.PlaybookID + " --judge), or activate it on purpose with force"
	}
	by := ""
	if pb.JudgeModel != "" {
		by = " (" + pb.JudgeModel + ")"
	}
	return "the judge's verdict on version " + pb.PlaybookID + " is " + pb.JudgeVerdict + by + ", not APPROVE: " +
		"read why (faulttest vault playbook diff " + pb.PlaybookID + " --judge), or activate it on purpose with force"
}

// recordActivation writes the playbook_activated audit event. It is best effort in the
// sense that the activation has already happened: a failure is logged loudly, not
// turned into an error that would suggest nothing changed.
func (s *playbookServer) recordActivation(r *http.Request, kind string, pb *audit.Playbook, before previousOf, reason string, forced bool) {
	if s.auditStore == nil {
		return
	}
	// By is the VERIFIED identity when one is enforced (callerID), not the raw header, which any caller can
	// set. When none is, the name is the caller's own word and the event says so.
	verified := verifiedCaller(r)
	ev := audit.NewPlaybookActivationEvent(audit.PlaybookActivation{
		Kind: kind, PlaybookID: pb.PlaybookID, SeriesID: pb.SeriesID, Version: pb.Version, Name: pb.Name, Source: pb.Source,
		PreviousPlaybookID: before.ID, PreviousVersion: before.Version,
		By: callerID(r), Reason: reason, JudgeVerdict: pb.JudgeVerdict, Forced: forced, Unverified: !verified,
		ActivatedAt: time.Now().UTC(),
	})
	if err := s.auditStore.Record(r.Context(), ev); err != nil {
		slog.Error("playbook activated but its audit event could not be recorded",
			"playbook", pb.PlaybookID, "series", pb.SeriesID, "kind", kind, "err", err)
	}
}
