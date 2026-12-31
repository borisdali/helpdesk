package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"

	"helpdesk/internal/audit"
)

// ── vault capture fidelity: the three dimensions in one place ──
//
// Is a replay of this capture worth believing? Three questions, each its own check with its own limits:
//
//	clone        is the database like the original? (before the replay)
//	environment  is what it runs on like the original? (before the replay)
//	scenario     did it play out like the original? (after the replay: it needs the replay's run)
//
// There is no combined score: a single grade would hide which dimension is weak. Each dimension has a line of its own, and one flag
// is raised only for the two cases that make a result meaningless, a void scenario and a different major version. Everything else is
// for the reader to weigh with the limits each section states. None of this allows or refuses a replay: only the license does that.

type statusLine struct {
	Dimension string
	Status    string
}

type fidelityReport struct {
	CaptureID string
	Source    string
	Lines     []statusLine
	Flags     []string // the decisive findings, and only those
	Clone     *cloneFidelity
	CloneErr  string
	Scenario  *scenarioFidelity
	Pending   bool // no replay run was given
}

const environmentNotOnRecord = "not on record: the host the database runs on (CPU, memory, disk, container or pod limits) is not read yet"

// firstSentence is the part of a note up to its first full stop, for a status line.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i]
	}
	return strings.TrimSuffix(s, ".")
}

func cloneStatus(f cloneFidelity) string {
	var parts []string
	if f.Facts != nil {
		d := f.Facts.differing()
		if len(d) == 0 {
			parts = append(parts, fmt.Sprintf("like the source on every recorded fact (PostgreSQL %s and %s", f.Facts.SourceVersion, f.Facts.CloneVersion))
		} else {
			parts = append(parts, fmt.Sprintf("%d of %d recorded facts differ (PostgreSQL %s and %s", len(d), len(f.Facts.Rows), f.Facts.SourceVersion, f.Facts.CloneVersion))
		}
		if f.Facts.MajorSame {
			parts[0] += ", the same major"
		} else {
			parts[0] += ", DIFFERENT MAJOR VERSIONS"
		}
		if f.Facts.SourceBytes > 0 && f.Facts.CloneBytes > 0 {
			parts[0] += fmt.Sprintf(", size %.2f×", float64(f.Facts.CloneBytes)/float64(f.Facts.SourceBytes))
		}
		parts[0] += ")"
	} else {
		parts = append(parts, "database facts not compared: "+blankOr(firstSentence(f.FactsNote), "not read"))
	}
	switch f.LicenseOutcome {
	case "licensed":
		parts = append(parts, "the license would accept this connection")
	case "refused":
		parts = append(parts, "the license would REFUSE this connection")
	case "":
		if len(f.Drills) == 0 && len(f.Exempt) == 0 && destructiveImpact(f.Impact) {
			parts = append(parts, "no counted drill on record")
		}
	}
	return strings.Join(parts, "; ")
}

func scenarioStatus(s *scenarioFidelity, pending bool) string {
	switch {
	case s != nil:
		return s.Verdict
	case pending:
		return "pending a replay: give the replay's entry run to compare it with the original"
	}
	return "not compared"
}

// fidelityReportOf puts the three dimensions side by side. It decides nothing: it raises a flag only for what the checks themselves
// call decisive.
func fidelityReportOf(c audit.CapturedFault, clone *cloneFidelity, cloneErr string, scenario *scenarioFidelity, pending bool) fidelityReport {
	r := fidelityReport{CaptureID: c.CaptureID, Source: c.TargetKey, Clone: clone, CloneErr: cloneErr, Scenario: scenario, Pending: pending}
	cs := "could not be read: " + cloneErr
	if clone != nil {
		cs = cloneStatus(*clone)
		if clone.Facts != nil && !clone.Facts.MajorSame {
			r.Flags = append(r.Flags, "A DIFFERENT MAJOR VERSION: a replay on this clone is not the same failure")
		}
	}
	r.Lines = []statusLine{{"Clone", cs}, {"Environment", environmentNotOnRecord}, {"Scenario", scenarioStatus(scenario, pending)}}
	if scenario != nil && scenario.Verdict == verdictVoid {
		r.Flags = append(r.Flags, "THE REPLAY'S RESULT IS VOID: it did not reproduce the original scenario")
	}
	return r
}

func renderFidelityReport(w io.Writer, r fidelityReport) {
	fmt.Fprintf(w, "Fidelity of a replay of capture %s (database %s)\n\n", r.CaptureID, blankOr(r.Source, "not recorded"))
	for _, l := range r.Lines {
		fmt.Fprintf(w, "  %-12s %s\n", l.Dimension, l.Status)
	}
	fmt.Fprintln(w)
	if len(r.Flags) > 0 {
		for _, f := range r.Flags {
			fmt.Fprintf(w, "!! %s\n", f)
		}
	} else {
		fmt.Fprintln(w, "No decisive difference was found. That is not a verdict that the replay is faithful: read what each dimension could not see, below.")
	}
	fmt.Fprintln(w, "\nThis reports and never allows or refuses a replay: only the license does that. There is no combined score.")

	fmt.Fprintln(w, "\n── Clone ─────────────────────────────────────────────────────")
	if r.Clone != nil {
		renderCloneFidelity(w, *r.Clone)
	} else {
		fmt.Fprintf(w, "Could not be read: %s\n", r.CloneErr)
	}
	fmt.Fprintln(w, "\n── Environment ───────────────────────────────────────────────")
	fmt.Fprintf(w, "This is %s.\n", environmentNotOnRecord)
	fmt.Fprintln(w, "\n── Scenario ──────────────────────────────────────────────────")
	if r.Scenario != nil {
		renderScenarioFidelity(w, *r.Scenario)
	} else if r.Pending {
		fmt.Fprintln(w, "There is no replay to compare yet. Run the captured fault on a clone, then give its entry run: faulttest vault capture fidelity <cf_id> <replay-run>.")
	}
}

// runCapturesFidelity is `vault capture fidelity <cf_id> [<replay-run>] [--clone-conn ...]`: all three dimensions.
func runCapturesFidelity(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture fidelity", flag.ExitOnError)
	cloneConn := registerCloneConnFlag(fs)
	cfg := loadConfig(fs, args)
	a := fs.Args()
	usage := fmt.Errorf("usage: faulttest vault capture fidelity <cf_id> [<replay entry run, plr_...>] [--clone-conn <connection string>]")
	if len(a) < 1 || len(a) > 2 || !strings.HasPrefix(a[0], "cf_") || (len(a) == 2 && !strings.HasPrefix(a[1], "plr_")) {
		return usage
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(a[0]), nil, &c); err != nil {
		return err
	}
	var clone *cloneFidelity
	cloneErr := ""
	if f, err := gatherCloneFidelity(cfg, c, *cloneConn); err != nil {
		cloneErr = err.Error()
	} else {
		clone = &f
	}
	var scenario *scenarioFidelity
	if len(a) == 2 {
		s, err := gatherScenarioFidelity(cfg, c, a[1])
		if err != nil {
			return err // a replay that was named and cannot be compared is an error, not a quiet gap
		}
		scenario = &s
	}
	renderFidelityReport(out, fidelityReportOf(c, clone, cloneErr, scenario, len(a) == 1))
	return nil
}
