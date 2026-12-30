package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/testutil"
)

// ── the database facts half of the clone check ──
//
// The source's facts were read when the incident's bundle was taken; the clone's are read now, by the SAME query
// (audit.SourceFactsSQL). What differs is reported with both values. Nothing is called "close enough": only a different major
// version is decisive, since a replay on another major version is not the same failure.

const (
	factSame       = "same"
	factDiffers    = "DIFFERS"
	factOnlySource = "only on the source"
	factOnlyClone  = "only on the clone"
)

type factRow struct {
	Name, Source, Clone, Result string
}

// factsComparison sets the source's facts beside a clone's.
type factsComparison struct {
	SourceAt, CloneAt time.Time
	SourceVersion     string
	CloneVersion      string
	MajorSame         bool
	SourceBytes       int64
	CloneBytes        int64
	Rows              []factRow // every setting and the extensions that was read on at least one side
}

func (c factsComparison) differing() []factRow {
	var out []factRow
	for _, r := range c.Rows {
		if r.Result != factSame {
			out = append(out, r)
		}
	}
	return out
}

// compareFacts compares the allowlisted facts of a source and a clone.
func compareFacts(src, clone *audit.SourceFacts) factsComparison {
	c := factsComparison{SourceAt: src.CollectedAt, CloneAt: clone.CollectedAt, SourceVersion: src.ServerVersion, CloneVersion: clone.ServerVersion,
		MajorSame: src.ServerMajor == clone.ServerMajor, SourceBytes: src.DatabaseBytes, CloneBytes: clone.DatabaseBytes}
	for _, name := range audit.FactSettings {
		sv, sok := src.Settings[name]
		cv, cok := clone.Settings[name]
		switch {
		case !sok && !cok:
			continue
		case sok && !cok:
			c.Rows = append(c.Rows, factRow{name, sv, "-", factOnlySource})
		case !sok && cok:
			c.Rows = append(c.Rows, factRow{name, "-", cv, factOnlyClone})
		case sv == cv:
			c.Rows = append(c.Rows, factRow{name, sv, cv, factSame})
		default:
			c.Rows = append(c.Rows, factRow{name, sv, cv, factDiffers})
		}
	}
	se, ce := append([]string(nil), src.Extensions...), append([]string(nil), clone.Extensions...)
	sort.Strings(se)
	sort.Strings(ce)
	res := factSame
	if strings.Join(se, ",") != strings.Join(ce, ",") {
		res = factDiffers
	}
	c.Rows = append(c.Rows, factRow{"extensions", blankOr(strings.Join(se, ", "), "none"), blankOr(strings.Join(ce, ", "), "none"), res})
	return c
}

func renderFactsComparison(w io.Writer, c factsComparison) {
	fmt.Fprintf(w, "\nDatabase facts: the source as it was when the incident's bundle was taken (%s) against the clone as it is now\n",
		c.SourceAt.UTC().Format("2006-01-02 15:04 UTC"))
	if c.MajorSame {
		fmt.Fprintf(w, "  PostgreSQL:    source %s, clone %s: the same major version\n", c.SourceVersion, c.CloneVersion)
	} else {
		fmt.Fprintf(w, "  PostgreSQL:    source %s, clone %s: DIFFERENT MAJOR VERSIONS. A replay on this clone is not the same failure.\n", c.SourceVersion, c.CloneVersion)
	}
	if c.SourceBytes > 0 && c.CloneBytes > 0 {
		fmt.Fprintf(w, "  Data size:     source %s, clone %s (the clone is %.2f× the source's at that time)\n",
			drillSizeText(c.SourceBytes), drillSizeText(c.CloneBytes), float64(c.CloneBytes)/float64(c.SourceBytes))
	} else {
		fmt.Fprintln(w, "  Data size:     not compared (one side did not record it)")
	}
	same, diff := 0, c.differing()
	for _, r := range c.Rows {
		if r.Result == factSame {
			same++
		}
	}
	fmt.Fprintf(w, "  Settings and extensions: %d the same, %d not\n", same, len(diff))
	for _, r := range diff {
		fmt.Fprintf(w, "    %-22s source %-14s clone %-14s %s\n", r.Name, r.Source, r.Clone, r.Result)
	}
}

// Readers of the clone, replaceable so that a test needs no database. They run the same query the incident agent ran on the source.
var (
	readCloneFacts = func(ctx context.Context, conn string) (*audit.SourceFacts, error) {
		out, err := testutil.QueryString(ctx, conn, audit.SourceFactsSQL())
		if err != nil {
			return nil, err
		}
		return audit.ParseSourceFacts(out, time.Now())
	}
	readCloneSystemID = func(ctx context.Context, conn string) (string, error) {
		return testutil.QueryString(ctx, conn, "SELECT system_identifier FROM pg_control_system()")
	}
)

// scrub takes a connection string out of an error, which is shown to a person and may be logged.
func scrub(err error, conn string) string {
	msg := err.Error()
	if conn != "" {
		msg = strings.ReplaceAll(msg, conn, "(the connection)")
	}
	return msg
}
