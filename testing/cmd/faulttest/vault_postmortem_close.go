package main

// `faulttest vault postmortem close`: a named person's decision about what came of an incident's
// breach when the answer is not a lesson written into a note: a policy or an objective was changed
// instead, or nothing will be done and why. A "no" or an "instead" needs a name and a reason as much
// as a "yes". Without one, a breach nobody acted on cannot be told from one nobody saw.
//
// It is recorded as an audit event (audit.PostmortemClosure), hash-chained like the rest. A lesson
// is not closed this way: filing one with --lesson closes the loop by itself.

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"strings"

	"helpdesk/internal/audit"
)

const postmortemCloseUsage = `Usage: faulttest vault postmortem close <run-id> --kind policy|accepted --reason "..." --operator <you> [--owner <who>] [--ref <ticket or change>]
  policy    a policy or an objective was changed instead (--ref names what: a ticket, a change, a commit)
  accepted  nothing will be done, and the reason says why
  A lesson is not closed this way: file it with  faulttest vault postmortem <run-id> --lesson "..."`

// postmortemCloseCLI is what `vault postmortem close`'s arguments say.
type postmortemCloseCLI struct {
	cfg                 *HarnessConfig
	runID, kind, reason string
	owner, ref          string
}

// parsePostmortemCloseArgs reads the arguments, returning an error for a bad one. Checked here, before
// anything is sent, so that a closure that cannot be recorded says so at once.
func parsePostmortemCloseArgs(args []string) (*postmortemCloseCLI, error) {
	fs := flag.NewFlagSet("vault postmortem close", flag.ExitOnError)
	c := &postmortemCloseCLI{}
	fs.StringVar(&c.kind, "kind", "", "policy (a policy or objective was changed instead) or accepted (nothing will be done)")
	fs.StringVar(&c.reason, "reason", "", "Why, in your own words (required)")
	fs.StringVar(&c.owner, "owner", "", "Who now owns whatever remains, when someone does")
	fs.StringVar(&c.ref, "ref", "", "What was done: a ticket, a change, a commit (required for a policy change)")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault postmortem close")
	}
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "plr_") {
		return nil, fmt.Errorf("%s", postmortemCloseUsage)
	}
	c.runID = fs.Args()[0]
	probe := audit.PostmortemClosure{RunID: c.runID, Kind: c.kind, Reason: c.reason, ClosedBy: "x", Owner: c.owner, Ref: c.ref}
	if err := probe.Validate(); err != nil {
		return nil, fmt.Errorf("%s", strings.TrimPrefix(err.Error(), audit.ErrClosureInvalid.Error()+": "))
	}
	return c, nil
}

// closeOperator refuses a closure with no whole identity to put on it.
func closeOperator(cfg *HarnessConfig) error {
	op := strings.TrimSpace(cfg.OperatorID)
	switch {
	case op == "":
		return fmt.Errorf("closing a postmortem needs --operator (or HELPDESK_OPERATOR): a closure is made by a named person")
	case strings.HasSuffix(op, "@") || strings.ContainsAny(op, " \t"):
		return fmt.Errorf("--operator %q does not look like a whole identity (an address cut after the @, or split by a space?)", cfg.OperatorID)
	}
	return nil
}

// readClosures reads the closures of one incident, oldest first, or of every incident.
func readClosures(cfg *HarnessConfig, runID string) ([]audit.ClosureRecord, error) {
	path := "/api/v1/postmortem/closures"
	if runID != "" {
		path += "?run_id=" + neturl.QueryEscape(runID)
	}
	var recs []audit.ClosureRecord
	err := noteAPI(cfg, http.MethodGet, path, nil, &recs)
	return recs, err
}

// latestClosures keeps, for each incident, the last closure recorded: a later one supersedes an
// earlier, which stays in the trail.
func latestClosures(recs []audit.ClosureRecord) map[string]audit.ClosureRecord {
	out := map[string]audit.ClosureRecord{}
	for _, r := range recs {
		if cur, ok := out[r.RunID]; !ok || !r.At.Before(cur.At) {
			out[r.RunID] = r
		}
	}
	return out
}

// runPostmortemClose records a closure and says what it did, including what it supersedes.
func runPostmortemClose(out io.Writer, c *postmortemCloseCLI) error {
	if err := closeOperator(c.cfg); err != nil {
		return err
	}
	// What this replaces, said before it is done: a closure is not an edit, and a later one does not
	// erase the earlier.
	prior, perr := readClosures(c.cfg, c.runID)
	var rec audit.ClosureRecord
	if err := noteAPI(c.cfg, http.MethodPost, "/api/v1/postmortem/closures", map[string]string{
		"run_id": c.runID, "kind": c.kind, "reason": c.reason, "owner": c.owner, "ref": c.ref,
	}, &rec); err != nil {
		return err
	}
	fmt.Fprintf(out, "Closed %s as %s by %s: %s\n", rec.RunID, rec.Kind, rec.ClosedBy, rec.Reason)
	if rec.Ref != "" {
		fmt.Fprintf(out, "  ref: %s\n", rec.Ref)
	}
	if rec.Owner != "" {
		fmt.Fprintf(out, "  owner: %s\n", rec.Owner)
	}
	if perr == nil && len(prior) > 0 {
		last := prior[len(prior)-1]
		fmt.Fprintf(out, "This supersedes the closure of %s by %s (%s: %s). That one stays in the audit trail.\n",
			changeStamp(last.At), last.ClosedBy, last.Kind, last.Reason)
	}
	return nil
}

func vaultPostmortemClose(args []string) {
	c, err := parsePostmortemCloseArgs(args)
	if err == nil {
		err = runPostmortemClose(os.Stdout, c)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
