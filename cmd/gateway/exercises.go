package main

// Exercises (v0.37): what a test run on a verified clone left behind (internal/audit/exercise_store.go). The gateway passes
// them to the audit service, which is the one that has the drills and the playbook runs and so checks a record against what is
// on record. What the gateway adds is who recorded it: the caller's verified identity, never a name the body carries.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
)

// handleRecordExercise stores one exercise in the audit service.
// POST /api/v1/exercises
func (g *Gateway) handleRecordExercise(w http.ResponseWriter, r *http.Request) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "no audit service is configured; an exercise has to be recorded in it")
		return
	}
	var rec audit.ExerciseRecord
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rec); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	// Who recorded it is the caller the gateway verified. A name in the body is overwritten, so a record cannot be made to
	// look as if someone else wrote it.
	rec.RecordedBy = authz.PrincipalFromContext(r.Context()).EffectiveID()

	body, _ := json.Marshal(rec)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimSuffix(g.auditURL, "/")+"/v1/exercises", bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "could not reach the audit service: "+err.Error())
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		status := resp.StatusCode
		if status >= 500 {
			status = http.StatusBadGateway
		}
		writeError(w, status, fmt.Sprintf("the audit service did not record the exercise (%d): %s", resp.StatusCode, strings.TrimSpace(string(data))))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	w.Write(data) //nolint:errcheck
}

// handleListExercises passes the filters to the audit service.
// GET /api/v1/exercises?fault_id=&system_id=&kind=&outcome=&license=&drill=&since=&limit=
func (g *Gateway) handleListExercises(w http.ResponseWriter, r *http.Request) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "no audit service is configured")
		return
	}
	q := r.URL.Query()
	out := url.Values{}
	for _, k := range []string{"fault_id", "system_id", "kind", "outcome", "license", "drill", "since", "limit"} {
		if v := q.Get(k); v != "" {
			out.Set(k, v)
		}
	}
	g.proxyAuditGet(w, r, "/v1/exercises?"+out.Encode())
}

// handleGetExercise returns one exercise.
// GET /api/v1/exercises/{id}
func (g *Gateway) handleGetExercise(w http.ResponseWriter, r *http.Request) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "no audit service is configured")
		return
	}
	g.proxyAuditGet(w, r, "/v1/exercises/"+url.PathEscape(r.PathValue("id")))
}
