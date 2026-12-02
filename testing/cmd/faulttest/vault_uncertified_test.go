package main

import (
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

func cert(fault, series, model, version string, stable, clean, attr bool) audit.FaultStabilityCert {
	return audit.FaultStabilityCert{FaultID: fault, PlaybookSeriesID: series, DiagnosisModel: model, PlaybookVersion: version,
		IsStable: stable, IsClean: clean, AttributionConsistent: attr}
}

func TestAssessSeriesCerts(t *testing.T) {
	active := []playbookRef{
		{SeriesID: "pbs_triage", Version: "1.7", Source: "system"},
		{SeriesID: "pbs_remed", Version: "1.6", Source: "generated"},
		{SeriesID: "pbs_vac_triage", Version: "1.0"},
		{SeriesID: "pbs_vac_remed", Version: "1.2"},
		{SeriesID: "pbs_other_model", Version: "1.0"},
		{SeriesID: "pbs_unnamed", Version: "1.0"},
	}
	certs := []audit.FaultStabilityCert{
		cert("f-idle", "pbs_triage", "m", "1.7", true, true, true),
		cert("f-lock", "pbs_triage", "m", "1.7", true, true, true),
		cert("f-idle::hop:pbs_remed", "pbs_remed", "m", "1.5", true, true, true), // earned on the version before
		cert("f-vac", "pbs_vac_triage", "m", "1.0", true, false, true),           // dirty
		cert("x", "pbs_other_model", "other", "1.0", true, true, true),
	}
	rows := assessSeriesCerts(active, certs, testCatalog(), "m")
	got := map[string]seriesCert{}
	for _, r := range rows {
		got[r.SeriesID] = r
	}
	want := map[string]string{
		"pbs_triage":      certTrusted,
		"pbs_remed":       certStale,
		"pbs_vac_triage":  certNotTrusted,
		"pbs_vac_remed":   certUncertified,
		"pbs_other_model": certOtherModel,
		"pbs_unnamed":     certUncertified,
	}
	for series, status := range want {
		if got[series].Status != status {
			t.Errorf("%s = %q, want %q (%v)", series, got[series].Status, status, got[series].Detail)
		}
	}
	if d := strings.Join(got["pbs_remed"].Detail, ";"); !strings.Contains(d, "earned on 1.5") {
		t.Errorf("a stale cert says which version it was earned on: %q", d)
	}
	if d := strings.Join(got["pbs_vac_triage"].Detail, ";"); !strings.Contains(d, "DIRTY") {
		t.Errorf("a cert that fails says why: %q", d)
	}
	if strings.Join(got["pbs_triage"].Faults, ",") != "f-idle,f-lock" {
		t.Errorf("faults that name a series = %v", got["pbs_triage"].Faults)
	}

	// The worst come first, so the series that need attention are at the top.
	if rows[0].Status != certNotTrusted || rows[len(rows)-1].Status != certTrusted {
		t.Errorf("order = %s ... %s, want worst first and trusted last", rows[0].Status, rows[len(rows)-1].Status)
	}
}

// One stale cert among good ones makes the series stale; a version-less cert is stale, not fresh.
func TestAssessSeriesCerts_OneBadCertDecides(t *testing.T) {
	active := []playbookRef{{SeriesID: "pbs_s", Version: "2.0"}}
	rows := assessSeriesCerts(active, []audit.FaultStabilityCert{
		cert("a", "pbs_s", "m", "2.0", true, true, true),
		cert("b", "pbs_s", "m", "", true, true, true),
	}, nil, "m")
	if rows[0].Status != certStale || len(rows[0].Detail) != 1 || !strings.Contains(rows[0].Detail[0], "predates version tracking") {
		t.Errorf("rows = %+v", rows)
	}
	// Not trusted outranks stale.
	rows = assessSeriesCerts(active, []audit.FaultStabilityCert{
		cert("a", "pbs_s", "m", "1.0", true, true, true),
		cert("b", "pbs_s", "m", "2.0", false, true, true),
	}, nil, "m")
	if rows[0].Status != certNotTrusted {
		t.Errorf("status = %s, want NOT TRUSTED", rows[0].Status)
	}
}

func TestFormatSeriesCerts(t *testing.T) {
	rows := []seriesCert{
		{SeriesID: "pbs_remed", Version: "1.6", Status: certStale, Detail: []string{"f::hop:pbs_remed: earned on 1.5"}, Faults: []string{"f-idle"}},
		{SeriesID: "pbs_unnamed", Version: "1.0", Status: certUncertified},
		{SeriesID: "pbs_ok", Version: "1.0", Status: certTrusted, Faults: []string{"f-x"}},
	}
	out := formatSeriesCerts(rows, "m", false)
	for _, want := range []string{"model m", "pbs_remed", "STALE", "earned on 1.5", "no catalog fault names it", "pbs_ok", "1 of 3 active series are trusted", "vault certify"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	problems := formatSeriesCerts(rows, "m", true)
	if strings.Contains(problems, "pbs_ok") || !strings.Contains(problems, "pbs_remed") {
		t.Errorf("--problems hides the trusted and keeps the rest:\n%s", problems)
	}
	if !strings.Contains(formatSeriesCerts([]seriesCert{{SeriesID: "a", Status: certTrusted}}, "m", true), "(none)") {
		t.Error("--problems with nothing wrong says so")
	}
}
