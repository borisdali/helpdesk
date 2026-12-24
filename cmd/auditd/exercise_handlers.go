package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"helpdesk/internal/audit"
)

// exerciseServer records what a test run on a verified clone left behind (internal/audit/exercise_store.go). It is the server
// that has both the drills and the playbook runs, so it is the one place that can check what a writer claims against what is
// on record: an exercise that says a drill licensed it must name a drill that is there, counted, current and a clone of this
// target; a hop must name a run that is there, and its duration is checked against that run's own start and finish.
type exerciseServer struct {
	store      *audit.ExerciseStore
	drills     *audit.RestoreDrillStore
	runs       *audit.PlaybookRunStore
	auditStore *audit.Store
	// recordEvent writes the exercise event; nil means auditStore.Record. A test replaces it to make that step fail.
	recordEvent func(context.Context, *audit.Event) error
}

// hopTolerance is how far a hop's stated duration may be from its run's, in seconds: the two are read from the same record,
// so the only difference is rounding.
const hopTolerance = 1

// handleRecordExercise stores one exercise and writes its hash-covered exercise audit event. The table is the query path; the
// event is the authority, and the row carries the event's ID.
// POST /v1/exercises
func (s *exerciseServer) handleRecordExercise(w http.ResponseWriter, r *http.Request) {
	var e audit.ExerciseRecord
	r.Body = http.MaxBytesReader(w, r.Body, maxExerciseBody)
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if e.ExerciseID == "" {
		e.ExerciseID = audit.NewExerciseID()
	}
	if e.RecordedAt.IsZero() {
		e.RecordedAt = time.Now().UTC()
	}
	e.AuditEventID = "" // the event cannot carry its own ID, and a writer does not choose it
	// The event is written before the row, so everything that can reject the record is checked first: no event is left behind
	// for a refused record.
	if err := e.Validate(); err != nil {
		http.Error(w, "invalid exercise: "+err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.store.Get(e.ExerciseID); err == nil {
		http.Error(w, "exercise "+e.ExerciseID+" already exists, records are immutable", http.StatusConflict)
		return
	}
	if code, msg := s.checkLicense(&e); code != 0 {
		http.Error(w, msg, code)
		return
	}
	if code, msg := s.checkHops(r, &e); code != 0 {
		http.Error(w, msg, code)
		return
	}
	// Everything above only reads. From here the record takes what it claims (its hops' runs, and its own run), atomically, so
	// that two writers racing for one restore cannot both get it; and gives the claims back if anything below fails, so that
	// the restore can be recorded by a request that succeeds.
	if code, msg := s.claim(e); code != 0 {
		http.Error(w, msg, code)
		return
	}
	saved := false
	defer func() {
		if !saved {
			if err := s.store.Release(e.ExerciseID); err != nil {
				slog.Error("failed to release an exercise's claims", "exercise", e.ExerciseID, "err", err)
			}
		}
	}()

	ev := &audit.Event{
		EventType:   audit.EventTypeExercise,
		TraceID:     e.ExerciseID,
		Origin:      "gateway",
		ActionClass: audit.ActionRead,
		Exercise:    &e,
	}
	record := s.recordEvent
	if record == nil {
		record = s.auditStore.Record
	}
	if err := record(r.Context(), ev); err != nil {
		slog.Error("failed to record exercise event", "exercise", e.ExerciseID, "err", err)
		http.Error(w, "failed to record the exercise event", http.StatusInternalServerError)
		return
	}
	e.AuditEventID = ev.EventID

	rec, err := s.store.Save(e)
	if err != nil {
		slog.Error("failed to save exercise", "exercise", e.ExerciseID, "event", ev.EventID, "err", err)
		http.Error(w, "failed to save the exercise: "+err.Error(), http.StatusInternalServerError)
		return
	}
	saved = true
	slog.Info("exercise recorded", "exercise", rec.ExerciseID, "fault", rec.FaultID, "license", rec.License,
		"outcome", rec.Outcome, "hops", len(rec.Hops), "event", ev.EventID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(rec) //nolint:errcheck
}

// maxExerciseBody bounds what one record may weigh: it is a handful of short fields and at most audit.MaxExerciseHops hops.
const maxExerciseBody = 1 << 20

// claim takes the exercise's claims, or says who already has one.
func (s *exerciseServer) claim(e audit.ExerciseRecord) (int, string) {
	conflict, err := s.store.Claim(e.ExerciseID, e.Claims())
	if err != nil {
		return http.StatusInternalServerError, "failed to claim the exercise's runs: " + err.Error()
	}
	if conflict == nil {
		return 0, ""
	}
	for i, h := range e.Hops {
		if audit.HopClaim(h.RunID) == conflict.Claim {
			return http.StatusConflict, fmt.Sprintf("hops[%d]: run %s is already a hop of exercise %s. A run is one restore: counted twice it would be two samples of it", i, h.RunID, conflict.Owner)
		}
	}
	return http.StatusConflict, "run " + e.RunID + " of " + e.FaultID + " is already recorded as exercise " + conflict.Owner
}

// checkLicense holds a writer to what it says licensed the run. An exempt exercise says nothing that can be checked here (the
// lab tag is the customer's statement, made in a file auditd does not read), and for that reason an estimate never uses one.
func (s *exerciseServer) checkLicense(e *audit.ExerciseRecord) (int, string) {
	if e.License != audit.ExerciseLicenseDrill {
		return 0, ""
	}
	d, err := s.drills.Get(e.LicenseDrillID)
	if errors.Is(err, audit.ErrDrillNotFound) {
		return http.StatusBadRequest, "license_drill_id " + e.LicenseDrillID + ": drill not found"
	} else if err != nil {
		return http.StatusInternalServerError, "failed to look up the drill: " + err.Error()
	}
	if !d.Counted() {
		return http.StatusBadRequest, fmt.Sprintf("license_drill_id %s is a drill that was %s: only a verified drill shows a target is a clone", d.DrillID, d.Status)
	}
	same, err := s.drills.List(audit.DrillQuery{SourceKey: d.SourceKey, Limit: 1000})
	if err != nil {
		return http.StatusInternalServerError, "failed to look up the source's drills: " + err.Error()
	}
	current := false
	for _, c := range audit.Current(same) {
		if c.DrillID == d.DrillID {
			current = true
		}
	}
	if !current {
		return http.StatusBadRequest, "license_drill_id " + d.DrillID + " has been superseded by a later record, so it no longer shows the target is a clone"
	}
	target := audit.NormalizeEndpoint(e.TargetEndpoint)
	switch {
	case d.CloneEndpoint == "" || d.SourceEndpoint == "":
		return http.StatusBadRequest, "license_drill_id " + d.DrillID + " records no endpoints, so it cannot show which server is the clone"
	case audit.NormalizeEndpoint(d.CloneEndpoint) != target:
		return http.StatusBadRequest, fmt.Sprintf("license_drill_id %s names %s as the clone, not %s", d.DrillID, audit.NormalizeEndpoint(d.CloneEndpoint), target)
	case audit.NormalizeEndpoint(d.SourceEndpoint) == target:
		return http.StatusBadRequest, "license_drill_id " + d.DrillID + " has the source at the target's own endpoint, so the target is not shown to be a clone"
	case d.CloneSystemID != e.TargetSystemID || d.SourceSystemID != e.TargetSystemID:
		return http.StatusBadRequest, "license_drill_id " + d.DrillID + " carries a different system identifier than the target's"
	}
	return 0, ""
}

// checkHops reads each hop's run and holds the writer's numbers to it. The duration of a hop is the run's own finish minus its
// start, never what the writer says: a caller that can post an exercise cannot post a faster restore.
func (s *exerciseServer) checkHops(r *http.Request, e *audit.ExerciseRecord) (int, string) {
	seen := map[string]bool{}
	for i := range e.Hops {
		h := &e.Hops[i]
		if seen[h.RunID] {
			return http.StatusBadRequest, fmt.Sprintf("hops[%d]: run %s is listed twice", i, h.RunID)
		}
		seen[h.RunID] = true
		run, err := s.runs.GetByRunID(r.Context(), h.RunID)
		if err != nil || run == nil {
			return http.StatusBadRequest, fmt.Sprintf("hops[%d]: run %s is not on record", i, h.RunID)
		}
		if run.SeriesID != h.SeriesID {
			return http.StatusBadRequest, fmt.Sprintf("hops[%d]: run %s is a run of %s, not %s", i, h.RunID, run.SeriesID, h.SeriesID)
		}
		if run.CompletedAt.IsZero() || !run.CompletedAt.After(run.StartedAt) {
			return http.StatusBadRequest, fmt.Sprintf("hops[%d]: run %s has not finished, so it has no duration", i, h.RunID)
		}
		took := int64(math.Round(run.CompletedAt.Sub(run.StartedAt).Seconds()))
		if diff := took - h.DurationSeconds; diff > hopTolerance || diff < -hopTolerance {
			return http.StatusBadRequest, fmt.Sprintf("hops[%d]: run %s took %ds by its own record, not the %ds stated", i, h.RunID, took, h.DurationSeconds)
		}
		h.DurationSeconds = took
		h.Outcome = run.Outcome
	}
	return 0, ""
}

// handleListExercises lists exercises, newest first.
// GET /v1/exercises?fault_id=ID&system_id=ID&kind=K&outcome=O&license=L&drill=ID&since=RFC3339&limit=N
func (s *exerciseServer) handleListExercises(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := audit.ExerciseQuery{
		FaultID:        q.Get("fault_id"),
		TargetSystemID: q.Get("system_id"),
		Kind:           q.Get("kind"),
		Outcome:        q.Get("outcome"),
		License:        q.Get("license"),
		LicenseDrillID: q.Get("drill"),
	}
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			http.Error(w, "invalid since (want RFC3339): "+err.Error(), http.StatusBadRequest)
			return
		}
		opts.Since = t
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	out, err := s.store.List(opts)
	if err != nil {
		http.Error(w, "failed to list exercises: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if out == nil {
		out = []audit.ExerciseRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out) //nolint:errcheck
}

// handleGetExercise returns one exercise.
// GET /v1/exercises/{exerciseID}
func (s *exerciseServer) handleGetExercise(w http.ResponseWriter, r *http.Request) {
	e, err := s.store.Get(r.PathValue("exerciseID"))
	if errors.Is(err, audit.ErrExerciseNotFound) {
		http.Error(w, "exercise not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "failed to look up the exercise: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(e) //nolint:errcheck
}
