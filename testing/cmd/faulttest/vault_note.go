package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// ── vault note ────────────────────────────────────────────────────────────
//
// A site note is something a named person knows about the system a database serves ("the
// loader ldgr_sync keeps staging state between batches; never terminate it"), recorded so it
// can outlive the incident that surfaced it and reach the next playbook version. Written ahead
// of time (add) or flagged at a gate during an incident (flag), a note is a proposal until
// someone with the dba_lead role confirms it, and only a confirmed note is used when a new
// version is generated. docs/VAULT.md describes the commands.

const noteUsage = `Usage: faulttest vault note <add|flag|list|show|confirm|retire|redact> ...

  add <series-id> "<text>" [--applies-to "..."] [--valid-until DATE] [--review-by DATE]
        Record what you know ahead of time. Born confirmed when you hold the dba_lead role,
        proposed otherwise.
  flag <run-id> "<text>" [--series <series-id>]
        Flag a line at a gate, during an incident. Always proposed, and linked to the run:
        confirming it is a separate act, later.
  list  [--series <series-id>] [--status proposed|confirmed|retired|all] [--origin real|faulttest|all]
        The notes, proposals first, with the versions that embed each. Notes raised on
        fault-injected incidents are left out unless --origin says otherwise.
  show  <note-id>
        One note in full, with the versions built with it.
  confirm <note-id>
        Needs the dba_lead role.
  retire  <note-id> --reason "..."
        Needs the dba_lead role. The reason is recorded.
  redact  <note-id> --reason "..."
        Needs the admin role. Removes the note's words, the one way text leaves the system:
        for something that should never have been stored (a credential, a hostname). The
        note stays, retired, with its links.

Writing a note needs --operator (or HELPDESK_OPERATOR): a note has a named author.
Dates are YYYY-MM-DD (valid-until runs to the end of that day) or RFC 3339.`

const noteDateLayout = "2006-01-02"

// noteListStatuses are the values --status accepts, besides "all".
var noteListStatuses = []string{audit.NoteProposed, audit.NoteConfirmed, audit.NoteRetired}

// noteDetail is a note with the drafts built with it, as the gateway returns it.
type noteDetail struct {
	audit.SiteNote
	Uses []audit.SiteNoteUse `json:"uses"`
}

// noteAPI makes one request to the site notes API. Body, when set, is sent as JSON; into, when
// set, receives the JSON answer. A refusal comes back as an error carrying the gateway's own
// words, which are the product's answer (it names the role that is missing, or the rule).
func noteAPI(cfg *HarnessConfig, method, path string, body, into any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	base := cfg.GatewayURL
	if base == "" {
		base = "http://localhost:8080"
	}
	req, err := http.NewRequest(method, strings.TrimSuffix(base, "/")+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.GatewayAPIKey)
	}
	if cfg.OperatorID != "" {
		req.Header.Set("X-User", cfg.OperatorID)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("gateway returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if into == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("decoding the response: %w", err)
	}
	return nil
}

// requireOperator refuses a write with no named author before anything is sent, and one whose
// operator is plainly not a whole identity: an address ending in "@", or with a space in it, is an
// argument split in the wrong place. Sent as it is, it matches no user, the service falls back to
// its own account, and the note ends up written by nobody.
func requireOperator(cfg *HarnessConfig, what string) error {
	op := strings.TrimSpace(cfg.OperatorID)
	if op == "" {
		return fmt.Errorf("%s needs --operator (or HELPDESK_OPERATOR): it is done by a named person, and the role check is made against that person", what)
	}
	if strings.HasSuffix(op, "@") || strings.ContainsAny(op, " \t") {
		return fmt.Errorf("--operator %q does not look like a whole identity (an address cut after the @, or split by a space?): %s needs a person the service knows", cfg.OperatorID, what)
	}
	return nil
}

// noteText is the text of a note: the one argument after the series or run. It must be a single,
// quoted argument. Joining several would let a stray word (the second half of a split flag value, a
// mistyped option) into a durable note without a sign, and a note outlives the command that wrote it.
func noteText(sub, first string, pos []string) (string, error) {
	if len(pos) > 2 {
		return "", fmt.Errorf("the text of the note must be one quoted argument, but %d arguments follow the %s: %q\n"+
			"  Quote the text. If it is already quoted, one of these is a stray word, such as the second half of a --flag value split by a space",
			len(pos)-1, first, pos[1:])
	}
	text := strings.TrimSpace(pos[1])
	if text == "" {
		return "", fmt.Errorf("%s needs the text of the note, and it is empty", sub)
	}
	return text, nil
}

func fmtNoteDate(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(noteDateLayout)
}

// ── add ───────────────────────────────────────────────────────────────────

func runNoteAdd(out io.Writer, cfg *HarnessConfig, seriesID, text, appliesTo, validUntil, reviewBy string) error {
	if err := requireOperator(cfg, "recording a note"); err != nil {
		return err
	}
	if strings.HasPrefix(seriesID, "pb_") {
		return fmt.Errorf("%q looks like a playbook ID, not a series ID: a note bears on a series (e.g. pbs_connection_remediate), so it carries over to every version", seriesID)
	}
	var n noteCreated
	err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes", map[string]string{
		"series_id": seriesID, "text": text, "applies_to": appliesTo,
		"source": audit.NotePreRegistered, "valid_until": validUntil, "review_by": reviewBy,
	}, &n)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Recorded %s for %s (%s)\n", n.NoteID, n.SeriesID, n.Status)
	n.printWarnings(out)
	printNoteNext(out, &n.SiteNote)
	return nil
}

// noteCreated is the answer to recording a note: the note, and what the service had to say
// about it that did not stop it being recorded (a series that does not exist).
type noteCreated struct {
	audit.SiteNote
	Warnings []string `json:"warnings"`
}

func (n noteCreated) printWarnings(out io.Writer) {
	for _, w := range n.Warnings {
		w = strings.TrimSpace(w)
		if !strings.HasSuffix(w, ".") && !strings.HasSuffix(w, "?") && !strings.HasSuffix(w, "!") {
			w += "."
		}
		fmt.Fprintf(out, "Warning: %s\n", w)
	}
}

// printNoteNext says what happens to a note next, which depends on its status.
func printNoteNext(out io.Writer, n *audit.SiteNote) {
	switch n.Status {
	case audit.NoteConfirmed:
		fmt.Fprintf(out, "Confirmed by %s: it will be used when a new version of %s is generated.\n", n.ConfirmedBy, n.SeriesID)
	case audit.NoteProposed:
		fmt.Fprintf(out, "Proposed: nothing changes until someone with the dba_lead role confirms it.\n  faulttest vault note confirm %s\n", n.NoteID)
	}
	if !n.ValidUntil.IsZero() {
		fmt.Fprintf(out, "Valid until %s: after that it is left out of new versions (a version that already has it keeps its rule until the next one).\n", fmtNoteDate(n.ValidUntil))
	}
}

// ── flag ──────────────────────────────────────────────────────────────────

// seriesOfRun reads the series a run belongs to, so a flag raised on a run needs no series.
func seriesOfRun(cfg *HarnessConfig, runID string) (string, error) {
	var run struct {
		SeriesID string `json:"series_id"`
	}
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/playbook-runs/"+neturl.PathEscape(runID), nil, &run); err != nil {
		return "", fmt.Errorf("reading run %s: %w", runID, err)
	}
	if run.SeriesID == "" {
		return "", fmt.Errorf("run %s has no series: pass --series", runID)
	}
	return run.SeriesID, nil
}

func runNoteFlag(out io.Writer, cfg *HarnessConfig, runID, text, series string) error {
	if err := requireOperator(cfg, "flagging a note"); err != nil {
		return err
	}
	if !strings.HasPrefix(runID, "plr_") {
		return fmt.Errorf("%q does not look like a run ID (plr_...): flag takes the run the line is about; use `vault note add` to record knowledge not tied to a run", runID)
	}
	if series == "" {
		var err error
		if series, err = seriesOfRun(cfg, runID); err != nil {
			return err
		}
	}
	var n noteCreated
	err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes", map[string]string{
		"series_id": series, "text": text, "source": audit.NoteGateFlag, "run_id": runID,
	}, &n)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Flagged %s for %s, linked to run %s (%s)\n", n.NoteID, n.SeriesID, runID, n.Status)
	n.printWarnings(out)
	fmt.Fprintf(out, "A flag raised in the middle of an incident is a proposal: nothing changes until someone with the dba_lead role confirms it.\n  faulttest vault note confirm %s\n", n.NoteID)
	fmt.Fprintf(out, "If the line is about what a fix should have done, check the series: this one is %s (use --series to put it on another).\n", n.SeriesID)
	return nil
}

// ── confirm / retire ──────────────────────────────────────────────────────

func runNoteConfirm(out io.Writer, cfg *HarnessConfig, id string) error {
	if err := requireOperator(cfg, "confirming a note"); err != nil {
		return err
	}
	var n audit.SiteNote
	if err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id)+"/confirm", nil, &n); err != nil {
		return err
	}
	fmt.Fprintf(out, "Confirmed %s for %s (written by %s, confirmed by %s)\n", n.NoteID, n.SeriesID, n.CreatedBy, n.ConfirmedBy)
	fmt.Fprintf(out, "It will be used when a new version of %s is generated.\n", n.SeriesID)
	// A lab incident shares its series with real ones, so a confirmed lab note reaches real
	// playbook versions all the same. Say so, so that confirming it is a decision.
	if (originCache{}).of(cfg, n) == audit.IncidentOriginFaulttest {
		fmt.Fprintf(out, "Note: it was raised on a fault-injected incident (run %s). The series is shared with real incidents, so this lab-derived line will reach real playbook versions.\n", n.RunID)
	}
	return nil
}

func runNoteRetire(out io.Writer, cfg *HarnessConfig, id, reason string) error {
	if err := requireOperator(cfg, "retiring a note"); err != nil {
		return err
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason is required: a rule that was once someone's knowledge and no longer is, is worth knowing why")
	}
	var n audit.SiteNote
	if err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id)+"/retire", map[string]string{"reason": reason}, &n); err != nil {
		return err
	}
	fmt.Fprintf(out, "Retired %s (%s)\n", n.NoteID, n.RetiredReason)
	var d noteDetail
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id), nil, &d); err == nil && len(d.Uses) > 0 {
		fmt.Fprintf(out, "Versions built with it keep its rule until a new version replaces them: see `faulttest vault note show %s`.\n", n.NoteID)
	}
	return nil
}

func runNoteRedact(out io.Writer, cfg *HarnessConfig, id, reason string) error {
	if err := requireOperator(cfg, "redacting a note"); err != nil {
		return err
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason is required: say why, not what (the reason is recorded in the clear)")
	}
	var n audit.SiteNote
	if err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id)+"/redact", map[string]string{"reason": reason}, &n); err != nil {
		return err
	}
	fmt.Fprintf(out, "Redacted %s: its text is gone, and the note is %s.\n", n.NoteID, n.Status)
	fmt.Fprintln(out, "The audit trail keeps a digest of the content that was removed, not the content.")
	var d noteDetail
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id), nil, &d); err == nil && len(d.Uses) > 0 {
		fmt.Fprintf(out, "A version built with it still carries the rule, in its own text: a version's text is a new version's to replace (see `faulttest vault note show %s`).\n", n.NoteID)
	}
	return nil
}

// ── list / show ───────────────────────────────────────────────────────────

// noteRow is one note with where it is embedded, ready to print.
type noteRow struct {
	Note     audit.SiteNote
	Versions []embeddedVersion // the playbook versions built with the note
	UsesErr  bool              // the uses could not be read
	NoSeries bool              // the series has no playbook version at all (read successfully)
}

// embeddedVersion is a playbook version a note was used to build.
type embeddedVersion struct {
	PlaybookID string
	SeriesID   string
	Version    string // empty when the version could not be resolved
	Active     bool
}

func (v embeddedVersion) label() string {
	if v.Version == "" {
		return v.PlaybookID
	}
	s := v.SeriesID + " " + v.Version
	if v.Active {
		s += " (active)"
	}
	return s
}

// noteOrder puts what needs a person first: proposals, then confirmed, then retired; the
// oldest first within each, which is the order they were written in.
func noteOrder(status string) int {
	switch status {
	case audit.NoteProposed:
		return 0
	case audit.NoteConfirmed:
		return 1
	}
	return 2
}

// noteWarnings are the lines that say a note needs attention. The one that matters most is a
// note that is retired, expired or past review while an active version still carries its
// rule: a stale note does not remove its rule, so the debt has to be visible.
func noteWarnings(r noteRow, now time.Time) []string {
	n := r.Note
	var embeddedActive []string
	for _, v := range r.Versions {
		if v.Active {
			embeddedActive = append(embeddedActive, v.SeriesID+" "+v.Version)
		}
	}
	still := ""
	if len(embeddedActive) > 0 {
		still = fmt.Sprintf(", but its rule is still in %s, the active version: generate and activate a new version to take it out", strings.Join(embeddedActive, ", "))
	}
	var w []string
	switch {
	case n.Status == audit.NoteRetired && still != "":
		w = append(w, "STALE: retired"+still)
	case n.Status != audit.NoteRetired && n.Expired(now):
		w = append(w, fmt.Sprintf("EXPIRED %s: left out of new versions%s", fmtNoteDate(n.ValidUntil), still))
	}
	if n.Status != audit.NoteRetired && n.PastReview(now) {
		w = append(w, fmt.Sprintf("REVIEW DUE since %s: is it still true?", fmtNoteDate(n.ReviewBy)))
	}
	if r.NoSeries && n.Status != audit.NoteRetired {
		w = append(w, fmt.Sprintf("NO SUCH SERIES: no playbook version belongs to %s, so this note reaches nothing until one does (a typo? `faulttest vault note retire` it and add it again)", n.SeriesID))
	}
	if r.UsesErr {
		w = append(w, "could not read which versions embed this note")
	}
	return w
}

func formatNote(r noteRow, now time.Time, full bool) string {
	n := r.Note
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %-9s  %s  by %s on %s\n", n.NoteID, n.Status, n.SeriesID, n.CreatedBy, fmtNoteDate(n.CreatedAt))
	fmt.Fprintf(&b, "  %s\n", n.Text)
	var facts []string
	if n.AppliesTo != "" {
		facts = append(facts, "applies to: "+n.AppliesTo)
	}
	if n.Source == audit.NoteGateFlag {
		facts = append(facts, "flagged at a gate on "+n.RunID)
	}
	if !n.ValidUntil.IsZero() {
		facts = append(facts, "valid until "+fmtNoteDate(n.ValidUntil))
	}
	if !n.ReviewBy.IsZero() {
		facts = append(facts, "review by "+fmtNoteDate(n.ReviewBy))
	}
	if n.ConfirmedBy != "" {
		facts = append(facts, "confirmed by "+n.ConfirmedBy+" on "+fmtNoteDate(n.ConfirmedAt))
	}
	// A redaction retires a note that was still live. Saying so twice, with the same reason,
	// is noise: one line says both.
	retiredByRedaction := n.Redacted() && n.RetiredBy == n.RedactedBy && strings.HasPrefix(n.RetiredReason, "text redacted: ")
	if n.Status == audit.NoteRetired && !retiredByRedaction {
		facts = append(facts, fmt.Sprintf("retired by %s on %s: %s", n.RetiredBy, fmtNoteDate(n.RetiredAt), n.RetiredReason))
	}
	if retiredByRedaction {
		facts = append(facts, fmt.Sprintf("text redacted, and the note retired, by %s on %s: %s", n.RedactedBy, fmtNoteDate(n.RedactedAt), n.RedactedReason))
	} else if n.Redacted() {
		facts = append(facts, fmt.Sprintf("text redacted by %s on %s: %s", n.RedactedBy, fmtNoteDate(n.RedactedAt), n.RedactedReason))
	}
	if len(facts) > 0 {
		fmt.Fprintf(&b, "  %s\n", strings.Join(facts, " · "))
	}
	switch {
	case len(r.Versions) > 0:
		var labels []string
		for _, v := range r.Versions {
			labels = append(labels, v.label())
		}
		fmt.Fprintf(&b, "  built into: %s\n", strings.Join(labels, ", "))
	case full && n.Status == audit.NoteConfirmed && !r.UsesErr:
		b.WriteString("  not built into any version yet\n")
	}
	for _, w := range noteWarnings(r, now) {
		fmt.Fprintf(&b, "  ! %s\n", w)
	}
	if n.Status == audit.NoteProposed {
		fmt.Fprintf(&b, "  needs a dba_lead: faulttest vault note confirm %s\n", n.NoteID)
	}
	return b.String()
}

// seriesInfo is what is known of one series' versions. known is false when they could not be
// read, which is different from a series with none: only the second is worth saying.
type seriesInfo struct {
	byID  map[string]playbookRef
	known bool
}

// seriesCache reads each series' versions once per command.
type seriesCache map[string]*seriesInfo

func (c seriesCache) get(cfg *HarnessConfig, series string) *seriesInfo {
	if info, ok := c[series]; ok {
		return info
	}
	info := &seriesInfo{byID: map[string]playbookRef{}}
	if versions, err := fetchSeriesVersions(cfg.GatewayURL, cfg.GatewayAPIKey, series); err == nil {
		info.known = true
		for _, v := range versions {
			info.byID[v.PlaybookID] = v
		}
	}
	c[series] = info
	return info
}

// resolveEmbedded turns a note's uses into versions. A series whose versions cannot be read
// leaves its uses as bare playbook IDs.
func resolveEmbedded(cfg *HarnessConfig, series string, uses []audit.SiteNoteUse, cache seriesCache) []embeddedVersion {
	info := cache.get(cfg, series)
	var out []embeddedVersion
	for _, u := range uses {
		ev := embeddedVersion{PlaybookID: u.PlaybookID, SeriesID: series}
		if v, ok := info.byID[u.PlaybookID]; ok {
			ev.Version, ev.Active = v.Version, v.IsActive
		}
		out = append(out, ev)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Version == "" || out[j].Version == "" {
			return out[i].PlaybookID < out[j].PlaybookID
		}
		return audit.CompareVersions(out[i].Version, out[j].Version) < 0
	})
	return out
}

func readNoteRow(cfg *HarnessConfig, n audit.SiteNote, cache seriesCache) noteRow {
	row := noteRow{Note: n}
	if info := cache.get(cfg, n.SeriesID); info.known && len(info.byID) == 0 {
		row.NoSeries = true
	}
	var d noteDetail
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes/"+neturl.PathEscape(n.NoteID), nil, &d); err != nil {
		row.UsesErr = true
		return row
	}
	row.Versions = resolveEmbedded(cfg, n.SeriesID, d.Uses, cache)
	return row
}

// originCache remembers the origin of the incident each run belongs to, for one command.
type originCache map[string]string

// of is where a note came from: the origin of the incident its run belongs to. A note tied to no
// run was written by a person ahead of time, so it is real. When the incident cannot be read the
// answer is empty, which every filter treats as shown: a failed lookup must never hide a note.
func (c originCache) of(cfg *HarnessConfig, n audit.SiteNote) string {
	if n.RunID == "" {
		return audit.IncidentOriginReal
	}
	if o, ok := c[n.RunID]; ok {
		return o
	}
	base := cfg.GatewayURL
	if base == "" {
		base = "http://localhost:8080"
	}
	o := ""
	if nar, err := fetchIncidentNarrative(base, cfg.GatewayAPIKey, n.RunID); err == nil && nar.IncidentRecord != nil {
		o = nar.IncidentRecord.Origin
	}
	c[n.RunID] = o
	return o
}

// noteOriginShown says whether a note of this origin is listed under the --origin filter. The
// default, real, leaves out the notes raised on fault-injected incidents, which would otherwise
// fill the list of proposals with lab output.
func noteOriginShown(filter, origin string) bool {
	switch filter {
	case "all":
		return true
	case audit.IncidentOriginFaulttest:
		return origin == audit.IncidentOriginFaulttest
	default:
		return origin != audit.IncidentOriginFaulttest
	}
}

func runNoteList(out io.Writer, cfg *HarnessConfig, series, status, origin string, now time.Time) error {
	if origin == "" {
		origin = audit.IncidentOriginReal
	}
	switch origin {
	case audit.IncidentOriginReal, audit.IncidentOriginFaulttest, "all":
	default:
		return fmt.Errorf("--origin %q: want real, faulttest or all", origin)
	}
	q := neturl.Values{}
	if series != "" {
		q.Set("series_id", series)
	}
	if status != "" && status != "all" {
		valid := false
		for _, s := range noteListStatuses {
			valid = valid || s == status
		}
		if !valid {
			return fmt.Errorf("--status %q: want one of %s, or all", status, strings.Join(noteListStatuses, ", "))
		}
		q.Set("status", status)
	}
	path := "/api/v1/fleet/site-notes"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var notes []audit.SiteNote
	if err := noteAPI(cfg, http.MethodGet, path, nil, &notes); err != nil {
		return fmt.Errorf("reading the notes: %w", err)
	}
	// A note raised on a fault-injected incident is lab output: not listed unless asked for, and
	// the footer says how many were left out.
	origins := originCache{}
	var shown []audit.SiteNote
	for _, n := range notes {
		if noteOriginShown(origin, origins.of(cfg, n)) {
			shown = append(shown, n)
		}
	}
	hidden := len(notes) - len(shown)
	hiddenLine := ""
	switch {
	case hidden == 0:
	case origin == audit.IncidentOriginFaulttest:
		hiddenLine = fmt.Sprintf("%d note(s) not raised on a fault-injected incident not shown (--origin all).\n", hidden)
	default:
		hiddenLine = fmt.Sprintf("%d note(s) raised on fault-injected incidents not shown (--origin all).\n", hidden)
	}
	notes = shown
	if len(notes) == 0 {
		if hidden > 0 {
			fmt.Fprintln(out, "No site notes of this origin.")
			fmt.Fprint(out, hiddenLine)
			return nil
		}
		fmt.Fprintln(out, "No site notes.")
		fmt.Fprintln(out, "Record one with: faulttest vault note add <series-id> \"<what you know>\" --operator <you>")
		return nil
	}
	sort.SliceStable(notes, func(i, j int) bool {
		if a, b := noteOrder(notes[i].Status), noteOrder(notes[j].Status); a != b {
			return a < b
		}
		return notes[i].CreatedAt.Before(notes[j].CreatedAt)
	})
	cache := seriesCache{}
	counts := map[string]int{}
	redacted := 0
	for _, n := range notes {
		counts[n.Status]++
		if n.Redacted() {
			redacted++
		}
		fmt.Fprint(out, formatNote(readNoteRow(cfg, n, cache), now, false))
		fmt.Fprintln(out)
	}
	// A redacted note is also retired, so it is shown as a part of that count, not beside it:
	// the numbers still add up to the total.
	retired := fmt.Sprintf("%d retired", counts[audit.NoteRetired])
	if redacted > 0 {
		retired += fmt.Sprintf(" (%d redacted)", redacted)
	}
	fmt.Fprintf(out, "%d note(s): %d proposed (need a dba_lead), %d confirmed, %s.\n",
		len(notes), counts[audit.NoteProposed], counts[audit.NoteConfirmed], retired)
	fmt.Fprint(out, hiddenLine)
	return nil
}

func runNoteShow(out io.Writer, cfg *HarnessConfig, id string, now time.Time) error {
	var n audit.SiteNote
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes/"+neturl.PathEscape(id), nil, &n); err != nil {
		return err
	}
	fmt.Fprint(out, formatNote(readNoteRow(cfg, n, seriesCache{}), now, true))
	if (originCache{}).of(cfg, n) == audit.IncidentOriginFaulttest {
		fmt.Fprintf(out, "Raised on a fault-injected incident (run %s): lab output, not something that happened in production.\n", n.RunID)
	}
	return nil
}

// ── dispatch ──────────────────────────────────────────────────────────────

func vaultNote(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, noteUsage)
		os.Exit(1)
	}
	if err := runNoteCommand(os.Stdout, args[0], args[1:], time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// runNoteCommand runs one `vault note` subcommand. Its errors are the caller's to print.
func runNoteCommand(out io.Writer, sub string, args []string, now time.Time) error {
	fs := flag.NewFlagSet("vault note "+sub, flag.ContinueOnError)
	var appliesTo, validUntil, reviewBy, series, status, reason, origin string
	switch sub {
	case "add":
		fs.StringVar(&appliesTo, "applies-to", "", "The condition under which the note holds (a server, a window), carried into the rule as written. The agent reads it as a CONDITION: leave it empty for a note that holds everywhere and at every hour")
		fs.StringVar(&validUntil, "valid-until", "", "After this date the note is left out of new versions (YYYY-MM-DD, to the end of that day, or RFC 3339)")
		fs.StringVar(&reviewBy, "review-by", "", "Show the note as due for review from this date (YYYY-MM-DD or RFC 3339)")
	case "flag":
		fs.StringVar(&series, "series", "", "The series the note bears on (default: the run's own series)")
	case "list":
		fs.StringVar(&series, "series", "", "Only the notes of this series")
		fs.StringVar(&status, "status", "", "proposed, confirmed, retired or all (default: all)")
		fs.StringVar(&origin, "origin", "real", "real (default; leaves out notes raised on fault-injected incidents), faulttest or all")
	case "retire":
		fs.StringVar(&reason, "reason", "", "Why the note is retired (required, recorded)")
	case "redact":
		fs.StringVar(&reason, "reason", "", "Why the text is removed: say why, not what (required, recorded in the clear)")
	case "show", "confirm":
	default:
		return fmt.Errorf("unknown note subcommand %q\n%s", sub, noteUsage)
	}
	cfg := loadConfig(fs, args)
	pos := fs.Args()
	switch sub {
	case "add":
		if len(pos) < 2 {
			return fmt.Errorf("add needs a series and the text of the note\n%s", noteUsage)
		}
		text, err := noteText("add", "series", pos)
		if err != nil {
			return err
		}
		return runNoteAdd(out, cfg, pos[0], text, appliesTo, validUntil, reviewBy)
	case "flag":
		if len(pos) < 2 {
			return fmt.Errorf("flag needs a run ID and the text of the note\n%s", noteUsage)
		}
		text, err := noteText("flag", "run ID", pos)
		if err != nil {
			return err
		}
		return runNoteFlag(out, cfg, pos[0], text, series)
	case "list":
		return runNoteList(out, cfg, series, status, origin, now)
	case "show":
		if len(pos) != 1 {
			return fmt.Errorf("show needs a note ID\n%s", noteUsage)
		}
		return runNoteShow(out, cfg, pos[0], now)
	case "confirm":
		if len(pos) != 1 {
			return fmt.Errorf("confirm needs a note ID\n%s", noteUsage)
		}
		return runNoteConfirm(out, cfg, pos[0])
	case "redact":
		if len(pos) != 1 {
			return fmt.Errorf("redact needs a note ID and --reason\n%s", noteUsage)
		}
		return runNoteRedact(out, cfg, pos[0], reason)
	default: // retire
		if len(pos) != 1 {
			return fmt.Errorf("retire needs a note ID and --reason\n%s", noteUsage)
		}
		return runNoteRetire(out, cfg, pos[0], reason)
	}
}
