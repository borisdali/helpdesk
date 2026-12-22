package main

import (
	"strings"
	"testing"

	"helpdesk/testing/faultlib"
)

// `faulttest example` prints the templates customers copy from. A template that fails its own validator is a trap for the first
// thing a customer does, so each one must pass the required-field checks, impact included.
func TestExampleTemplates_PassTheirOwnValidation(t *testing.T) {
	for name, tpl := range map[string]string{
		"database": exampleDatabase, "kubernetes": exampleKubernetes, "host": exampleHost, "compound": exampleCompound,
	} {
		cat, err := LoadCatalogFromBytes([]byte(tpl), "custom")
		if err != nil {
			t.Errorf("%s template does not parse: %v", name, err)
			continue
		}
		if len(cat.Failures) == 0 {
			t.Errorf("%s template has no entry", name)
		}
		for _, f := range cat.Failures {
			if p := requiredFieldProblems(f); len(p) != 0 {
				t.Errorf("%s template, entry %s: %s", name, f.ID, strings.Join(p, "; "))
			}
		}
	}
}

// A customer's own catalog must say what each fault does to its target: that is what decides whether it may run on anything
// but a verified clone. `faulttest validate` refuses an entry that leaves it out or gets it wrong.
func TestRequiredFieldProblems_ImpactIsRequired(t *testing.T) {
	ok := Failure{ID: "x", Name: "n", Category: "database", Impact: faultlib.ImpactRuntime, Inject: faultlib.InjectSpec{Type: "sql"}}
	if p := requiredFieldProblems(ok); len(p) != 0 {
		t.Fatalf("a complete entry has problems: %v", p)
	}
	for _, c := range []struct {
		name   string
		mutate func(*Failure)
		want   string
	}{
		{"no impact", func(f *Failure) { f.Impact = "" }, "missing impact"},
		{"an impact that is not one of the four", func(f *Failure) { f.Impact = "harmless" }, `impact "harmless" is not one of`},
		{"no id", func(f *Failure) { f.ID = "" }, "missing id"},
		{"no inject type", func(f *Failure) { f.Inject.Type = "" }, "missing inject.type"},
	} {
		f := ok
		c.mutate(&f)
		got := strings.Join(requiredFieldProblems(f), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: problems = %q, want %q", c.name, got, c.want)
		}
	}
	// All four values are accepted.
	for _, v := range faultlib.Impacts {
		f := ok
		f.Impact = v
		if p := requiredFieldProblems(f); len(p) != 0 {
			t.Errorf("impact %q rejected: %v", v, p)
		}
	}
}
