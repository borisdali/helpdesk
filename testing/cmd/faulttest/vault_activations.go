package main

// `faulttest vault activations`: the playbook versions that were put live or put back, and which of those were
// WAIVERS: an activation over a judge that had not approved the version. Every activation is already a
// hash-chained `playbook_activated` event; this reads them through the gateway's events route, because a
// customer should not have to build that query, and `forced` has no server-side filter.

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	neturl "net/url"
	"os"
	"sort"
	"time"

	"helpdesk/internal/audit"
)

const activationsUsage = `Usage: faulttest vault playbook history [--series ID] [--forced] [--since DATE] [--limit N] [--json] --gateway URL [--api-key KEY]

  Lists the playbook versions that were activated or rolled back, newest first, with who did it, the judge's verdict at the
  time and the reason. --forced keeps the WAIVERS: an activation over a judge that had not approved the version.`

// activationsDefaultLimit is how many of the most recent activation events are read when --limit is not given.
const activationsDefaultLimit = 200

type activationsCLI struct {
	cfg    *HarnessConfig
	series string
	forced bool
	since  time.Time
	limit  int
	asJSON bool
}

func parseActivationsArgs(args []string) (*activationsCLI, error) {
	fs := flag.NewFlagSet("vault activations", flag.ExitOnError)
	c := &activationsCLI{}
	var since string
	fs.StringVar(&c.series, "series", "", "Only this playbook series (pbs_...)")
	fs.BoolVar(&c.forced, "forced", false, "Only waivers: activations over a judge that had not approved the version")
	fs.StringVar(&since, "since", "", "Only activations on or after this date (YYYY-MM-DD or RFC 3339)")
	fs.IntVar(&c.limit, "limit", activationsDefaultLimit, "How many of the most recent activation events to read")
	fs.BoolVar(&c.asJSON, "json", false, "Print the activations as JSON")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault activations")
	}
	if len(fs.Args()) != 0 {
		return nil, fmt.Errorf("%s", activationsUsage)
	}
	if c.limit < 1 || c.limit > 1000 {
		return nil, fmt.Errorf("--limit must be from 1 to 1000")
	}
	if since != "" {
		t, err := time.Parse("2006-01-02", since)
		if err != nil {
			if t, err = time.Parse(time.RFC3339, since); err != nil {
				return nil, fmt.Errorf("--since %q: want YYYY-MM-DD or RFC 3339", since)
			}
		}
		c.since = t
	}
	return c, nil
}

// fetchActivations reads the playbook_activated events (the series' own events when one is named: their trace is
// "playbook:<series>") and returns their payloads, newest first.
func fetchActivations(c *activationsCLI) ([]audit.PlaybookActivation, error) {
	q := neturl.Values{}
	q.Set("event_type", string(audit.EventTypePlaybookActivated))
	q.Set("limit", fmt.Sprint(c.limit))
	if c.series != "" {
		q.Set("trace_id", "playbook:"+c.series)
	}
	if !c.since.IsZero() {
		q.Set("since", c.since.UTC().Format(time.RFC3339))
	}
	var events []audit.Event
	if err := getJSON(c.cfg.GatewayURL, c.cfg.GatewayAPIKey, "/api/v1/governance/events?"+q.Encode(), &events); err != nil {
		return nil, fmt.Errorf("reading the activation events: %w", err)
	}
	var out []audit.PlaybookActivation
	for _, ev := range events {
		if ev.PlaybookActivation == nil {
			continue
		}
		a := *ev.PlaybookActivation
		if a.ActivatedAt.IsZero() {
			a.ActivatedAt = ev.Timestamp
		}
		if c.forced && !a.Forced {
			continue
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ActivatedAt.After(out[j].ActivatedAt) })
	return out, nil
}

// formatActivations is the table (or JSON) a person reads.
func formatActivations(w io.Writer, acts []audit.PlaybookActivation, c *activationsCLI) error {
	if c.asJSON {
		if acts == nil {
			acts = []audit.PlaybookActivation{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(acts)
	}
	if len(acts) == 0 {
		what := "No activation"
		if c.forced {
			what = "No waiver"
		}
		fmt.Fprintf(w, "%s on record", what)
		if c.series != "" {
			fmt.Fprintf(w, " for %s", c.series)
		}
		fmt.Fprintln(w, ".")
		return nil
	}
	waived := 0
	fmt.Fprintf(w, "%-17s %-9s %-30s %-24s %-28s %s\n", "WHEN (UTC)", "KIND", "SERIES", "VERSION", "BY", "JUDGE")
	for _, a := range acts {
		by := blankOr(a.By, "(not recorded)")
		if a.Unverified {
			by += " (unverified)"
		}
		judge := blankOr(a.JudgeVerdict, "none")
		if a.Forced {
			judge += "  WAIVED"
			waived++
		}
		fmt.Fprintf(w, "%-17s %-9s %-30s %-24s %-28s %s\n", a.ActivatedAt.UTC().Format("2006-01-02 15:04"), a.Kind, a.SeriesID,
			versionRef(a.Version, a.PlaybookID), by, judge)
		if a.Forced && a.Reason != "" {
			fmt.Fprintf(w, "                  reason given: %s\n", pmClip(a.Reason, 160))
		}
	}
	fmt.Fprintf(w, "\n%d activation(s) read, %d waived (activated although the judge had not approved the version).\n", len(acts), waived)
	if c.forced {
		fmt.Fprintln(w, "Only waivers are shown (--forced); the most recent activation events were read, so an older waiver needs a larger --limit or an earlier --since.")
	} else if len(acts) >= c.limit {
		fmt.Fprintf(w, "The %d most recent activation events were read; --since or a larger --limit reads more.\n", c.limit)
	}
	return nil
}

func vaultActivations(args []string) {
	c, err := parseActivationsArgs(args)
	if err == nil {
		var acts []audit.PlaybookActivation
		if acts, err = fetchActivations(c); err == nil {
			err = formatActivations(os.Stdout, acts, c)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
