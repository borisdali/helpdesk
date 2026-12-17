package main

// "What changed": beside a number that moved in `faulttest vault learning`, the changes the
// system has on record in the same window. It is the first of two sections that say more than
// "it moved" (the second is vault_learning_hypothesis.go) and it is deliberately the plain one:
// every line is a fact read from the vault, with the id to check it, and nothing here says one
// of them is the cause. A list of what changed is where to look, not what to conclude.
//
// It also says what it cannot see. The runs do not record the model or the agent build that
// ran them, and a version is listed by when it was stored, not when it went live, so a change
// of either kind would not show up. A reader who sees "no recorded change" must not take it for
// "nothing changed". The same two types are what a postmortem timeline reads, which is why the
// assembly here is pure over injected sources and knows nothing about the gateway.

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// changeItem is one recorded change.
type changeItem struct {
	// Ref is the id of what changed (a playbook version or a site note): what a reader
	// checks it against, and what a hypothesis may cite.
	Ref string
	// At is when it was recorded, zero when the record has no time.
	At   time.Time
	What string
}

// changeSet is the recorded changes of one comparison, and what was not looked at.
type changeSet struct {
	// Scope says what was compared ("pbs_x, v3 → v5" or "the recurrences of a class").
	Scope string
	Items []changeItem
	// NotRecorded lists what could have changed and is not on record, so that an empty
	// Items is read as "none recorded" and not "none".
	NotRecorded []string
}

// Refs is the set of ids the change set can be cited by.
func (c changeSet) Refs() map[string]bool {
	out := map[string]bool{}
	for _, it := range c.Items {
		if it.Ref != "" {
			out[it.Ref] = true
		}
	}
	return out
}

// Standing gaps in the record, printed with every change set.
const (
	notRecordedModel   = "the model and the agent build behind each run: runs do not record them, so a change of either would not show here"
	notRecordedLive    = "when a version went live: versions are listed by when they were stored"
	notRecordedTarget  = "the state, size and load of the target database at each run"
	notRecordedVersion = "which version of a series each run used: these runs did not record it"
)

// changeSources is where change sets read from. Each is a gateway call in the command and a
// stub in a test.
type changeSources struct {
	// Versions lists every stored version of a series.
	Versions func(seriesID string) ([]playbookRef, error)
	// Playbook reads one version's text.
	Playbook func(playbookID string) (*diffPlaybook, error)
	// NotesUsedBy lists the site notes a version was built with.
	NotesUsedBy func(playbookID string) ([]audit.SiteNote, error)
	// SeriesNotes lists every site note of a series, whatever its status.
	SeriesNotes func(seriesID string) ([]audit.SiteNote, error)
}

func changeStamp(t time.Time) string {
	if t.IsZero() {
		return "(no date)"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

// playbookChanges lists what is recorded between the baseline and the latest judged version of
// a series: each version stored after the baseline up to the latest, what its text changed
// against the version before it, the site notes it was built with and the judge's verdict.
func playbookChanges(l playbookLoop, src changeSources) changeSet {
	cs := changeSet{NotRecorded: []string{notRecordedModel, notRecordedLive, notRecordedTarget}}
	if l.Baseline == nil || l.Latest == nil {
		return cs
	}
	cs.Scope = fmt.Sprintf("%s, %s → %s", l.SeriesID, l.Baseline.Version, l.Latest.Version)
	stored, err := src.Versions(l.SeriesID)
	if err != nil {
		cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the versions of %s could not be read: %v", l.SeriesID, err))
		return cs
	}
	from := slices.IndexFunc(stored, func(p playbookRef) bool { return p.Version == l.Baseline.Version })
	to := slices.IndexFunc(stored, func(p playbookRef) bool { return p.Version == l.Latest.Version })
	if from < 0 || to < 0 || to <= from {
		cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the stored versions between %s and %s could not be found", l.Baseline.Version, l.Latest.Version))
		return cs
	}
	for i := from + 1; i <= to; i++ {
		prev, cur := stored[i-1], stored[i]
		curName, prevName := versionName(cur.Version, cur.PlaybookID), versionName(prev.Version, prev.PlaybookID)
		what := fmt.Sprintf("%s stored (source %s", curName, blankOr(cur.Source, "unknown"))
		if cur.JudgeVerdict != "" {
			what += ", judge " + cur.JudgeVerdict
			if cur.JudgeModel != "" {
				what += " by " + cur.JudgeModel
			}
		}
		what += ")"
		before, errB := src.Playbook(prev.PlaybookID)
		after, errA := src.Playbook(cur.PlaybookID)
		switch {
		case errB != nil || errA != nil:
			what += "; its text could not be compared with " + prevName
		default:
			what += ": " + strings.Join(summarizeTextChange(before, after), "; ") + " (against " + prevName + ")"
		}
		cs.Items = append(cs.Items, changeItem{Ref: cur.PlaybookID, At: cur.CreatedAt, What: what})

		notes, err := src.NotesUsedBy(cur.PlaybookID)
		if err != nil {
			cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the site notes %s was built with could not be read: %v", curName, err))
			continue
		}
		for _, n := range notes {
			line := fmt.Sprintf("%s was built with site note %s (%s): %q", curName, n.NoteID, noteProvenance(n), n.Text)
			if n.Status != audit.NoteConfirmed {
				line += " (now " + n.Status + ")"
			}
			cs.Items = append(cs.Items, changeItem{Ref: n.NoteID, At: n.ConfirmedAt, What: line})
		}
	}
	sortChanges(cs.Items)
	return cs
}

// recurrenceChanges lists what is recorded for the playbook series a failure class used,
// between the first time it was seen and the last: versions stored in that window and site
// notes confirmed, retired or redacted in it. Each run records the version it started with, so a
// version stored in the window is said to have been used by the class or not, and a switch from
// one version to another between two occurrences is listed as the change it is. A version that no
// run of the class used is still listed, because it was stored, but is not offered as a cause.
func recurrenceChanges(g recurrenceGroup, src changeSources) changeSet {
	cs := changeSet{NotRecorded: []string{notRecordedModel, notRecordedLive, notRecordedTarget}}
	if len(g.Occurrences) < 2 {
		cs.NotRecorded = append([]string{notRecordedVersion}, cs.NotRecorded...)
		return cs
	}
	start, end := g.Occurrences[0].At, g.Occurrences[len(g.Occurrences)-1].At
	cs.Scope = fmt.Sprintf("%s, %s → %s", g.Attribution, changeStamp(start), changeStamp(end))
	var series []string
	for _, o := range g.Occurrences {
		for _, s := range o.Series {
			if !slices.Contains(series, s) {
				series = append(series, s)
			}
		}
	}
	sort.Strings(series)
	in := func(t time.Time) bool { return !t.IsZero() && !t.Before(start) && !t.After(end) }
	for _, s := range series {
		versions, err := src.Versions(s)
		if err != nil {
			cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the versions of %s could not be read: %v", s, err))
		}
		// Which version each occurrence ran this series with, where its runs recorded it.
		usedBy := map[string][]string{}
		recorded := false
		for _, o := range g.Occurrences {
			if id := o.Used[s]; id != "" {
				recorded = true
				usedBy[id] = append(usedBy[id], o.RunID)
			}
		}
		label := func(id string) string {
			for _, v := range versions {
				if v.PlaybookID == id {
					return versionRef(v.Version, id)
				}
			}
			return id
		}
		for _, v := range versions {
			if in(v.CreatedAt) {
				what := fmt.Sprintf("%s: version %s stored (source %s)", s, versionRef(v.Version, v.PlaybookID), blankOr(v.Source, "unknown"))
				if recorded {
					if runs := usedBy[v.PlaybookID]; len(runs) > 0 {
						what += "; used by " + strings.Join(runs, ", ")
					} else {
						what += "; no run of this class used it"
					}
				}
				cs.Items = append(cs.Items, changeItem{Ref: v.PlaybookID, At: v.CreatedAt, What: what})
				// What it was built with. A version used by the class is listed with its notes, so that the
				// report says the note is in the version and not only that a note was confirmed and a
				// version was used: that link was read from `vault diff` and not from the postmortem.
				if src.NotesUsedBy != nil {
					used, nerr := src.NotesUsedBy(v.PlaybookID)
					if nerr != nil {
						cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the site notes %s was built with could not be read: %v", versionRef(v.Version, v.PlaybookID), nerr))
					}
					for _, n := range used {
						text := n.Text
						if n.Redacted() {
							text = "[text removed]"
						}
						cs.Items = append(cs.Items, changeItem{Ref: n.NoteID, At: v.CreatedAt,
							What: fmt.Sprintf("%s: version %s was built with site note %s (%s): %q", s, versionRef(v.Version, v.PlaybookID), n.NoteID, noteProvenance(n), text)})
					}
				}
			}
		}
		// The class moving from one version to another is a change in what ran, whatever was stored.
		prev, prevRun := "", ""
		for _, o := range g.Occurrences {
			id := o.Used[s]
			if id == "" {
				continue
			}
			if prev != "" && id != prev {
				cs.Items = append(cs.Items, changeItem{Ref: id, At: o.At,
					What: fmt.Sprintf("%s: the class ran version %s in %s where it had run %s in %s", s, label(id), o.RunID, label(prev), prevRun)})
			}
			prev, prevRun = id, o.RunID
		}
		notes, err := src.SeriesNotes(s)
		if err != nil {
			cs.NotRecorded = append(cs.NotRecorded, fmt.Sprintf("the site notes of %s could not be read: %v", s, err))
		}
		for _, n := range notes {
			for _, ev := range []struct {
				at   time.Time
				verb string
			}{{n.ConfirmedAt, "confirmed"}, {n.RetiredAt, "retired"}, {n.RedactedAt, "redacted"}} {
				if in(ev.at) {
					text := n.Text
					if n.Redacted() {
						text = "[text removed]"
					}
					cs.Items = append(cs.Items, changeItem{Ref: n.NoteID, At: ev.at,
						What: fmt.Sprintf("%s: site note %s %s (%s): %q", s, n.NoteID, ev.verb, noteProvenance(n), text)})
				}
			}
		}
	}
	// What the runs say about the version they used decides what is still a gap: nothing recorded
	// (older runs, or a gateway that did not say), some of it, or all of it.
	missing, slots := 0, 0
	for _, o := range g.Occurrences {
		for _, s := range o.Series {
			slots++
			if o.Used[s] == "" {
				missing++
			}
		}
	}
	switch {
	case slots > 0 && missing == slots:
		cs.NotRecorded = append([]string{notRecordedVersion}, cs.NotRecorded...)
	case missing > 0:
		cs.NotRecorded = append([]string{fmt.Sprintf("which version %d of %d run(s) of this class used: they recorded none, so what they ran is not listed", missing, slots)}, cs.NotRecorded...)
	}
	sortChanges(cs.Items)
	return cs
}

// noteProvenance says where a note came from, so that a lesson from a postmortem shows up as one
// when the next postmortem of the class lists what changed: the loop closing is visible.
func noteProvenance(n audit.SiteNote) string {
	run := ""
	if n.RunID != "" {
		run = ", run " + n.RunID
	}
	switch n.Source {
	case audit.NotePostmortem:
		return "from the postmortem of run " + blankOr(n.RunID, "(not recorded)")
	case audit.NoteGateFlag:
		return "flagged at a gate" + run
	case audit.NotePreRegistered:
		return "written ahead of time"
	}
	return "source " + blankOr(n.Source, "not recorded")
}

func sortChanges(items []changeItem) {
	sort.SliceStable(items, func(i, j int) bool { return items[i].At.Before(items[j].At) })
}

// versionName is how a stored version is shown: its label, or its id when it has none. A version
// stored with no label printed as "version  stored" (two spaces, a hole) on a real postmortem, and
// the id is what a hypothesis cites, so a reader can tell which version is meant.
func versionName(label, id string) string {
	return blankOr(label, id)
}

// ranVersions says, for one occurrence of a class, which version of each series its runs started with,
// as "label (id)": the label is looked up among the series' stored versions and, when it cannot be, the
// id stands alone. A series whose runs recorded no version is not in the map.
func ranVersions(o occurrence, src changeSources) map[string]string {
	out := map[string]string{}
	for series, id := range o.Used {
		label := ""
		if src.Versions != nil {
			if vs, err := src.Versions(series); err == nil {
				for _, v := range vs {
					if v.PlaybookID == id {
						label = v.Version
					}
				}
			}
		}
		out[series] = versionRef(label, id)
	}
	return out
}

// versionRef is versionName with the id beside the label, for a list of what ran in a class: two
// drafts of a series were both labelled 1.2, and a line that read "version 1.2 stored; used by
// plr_x" next to one that read "version 1.2 stored; no run used it" could not be told apart.
func versionRef(label, id string) string {
	if strings.TrimSpace(label) == "" {
		return id
	}
	return label + " (" + id + ")"
}

func blankOr(s, alt string) string {
	if strings.TrimSpace(s) == "" {
		return alt
	}
	return s
}

// formatChangeSet prints the section. It is printed whenever a number moved, including when
// nothing is on record, because "none recorded" next to a moved number is itself the finding.
func formatChangeSet(cs changeSet) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n  What changed, as recorded (%s)\n", cs.Scope)
	if len(cs.Items) == 0 {
		b.WriteString("    No change on record in this window.\n")
	}
	for _, it := range cs.Items {
		fmt.Fprintf(&b, "    %s  %s\n", changeStamp(it.At), it.What)
	}
	b.WriteString("  These are changes the vault has on record, listed where a number moved. None is shown to be\n")
	b.WriteString("  the cause. Not on record, so not listed:\n")
	for _, n := range cs.NotRecorded {
		fmt.Fprintf(&b, "    - %s\n", n)
	}
	return b.String()
}
