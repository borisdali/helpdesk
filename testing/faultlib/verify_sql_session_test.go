package faultlib

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// A recovery check that looks for a session by application_name is true before anyone acts
// unless every way the fault is injected names its session that way. db-idle-in-transaction
// shipped with a check on state = 'idle in transaction' while its injected session sat in
// pg_sleep (state "active"), so a run that terminated nothing scored as recovered; the fix
// checks the session's name, and the external variant, which builds its session separately,
// would have brought the same defect back without the name. This guards the pair: for every
// fault whose verify_sql or preserve_sql names an application_name, each injection that
// exists (the Docker script, the external script) must set that name.
func TestVerifySQLApplicationName_IsSetByEveryInjection(t *testing.T) {
	cat, err := LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`application_name\s*=\s*'([^']+)'`)
	checked := 0
	for _, f := range cat.Failures {
		// preserve_sql names the session too: a protected session nobody named would
		// make every run fail, not pass, but it is the same missing-name defect.
		for _, check := range []string{f.Remediation.VerifySQL, f.Remediation.PreserveSQL} {
			m := re.FindStringSubmatch(check)
			if m == nil {
				continue
			}
			checked += injectionsSettingName(t, f, m[1])
		}
	}
	if checked == 0 {
		t.Error("no fault's verify_sql names an application_name: either the guard is out of date or the check was removed from db-idle-in-transaction")
	}
}

// injectionsSettingName returns how many of f's injections it checked, and fails the
// test for each one that never sets application_name name.
func injectionsSettingName(t *testing.T, f Failure, name string) int {
	t.Helper()
	checked := 0
	// The name can be set in a connection string (application_name=X), through the
	// environment (PGAPPNAME=X) or by the session itself (SET application_name='X').
	setter := regexp.MustCompile(`application_name\s*=\s*'?` + regexp.QuoteMeta(name) + `|PGAPPNAME=` + regexp.QuoteMeta(name))
	for label, spec := range map[string]InjectSpec{"inject": f.Inject, "external_inject": f.ExternalInject} {
		text := spec.ScriptInline
		if spec.Script != "" {
			b, err := os.ReadFile(filepath.Join("..", spec.Script))
			if err != nil {
				t.Errorf("%s %s: cannot read %s: %v", f.ID, label, spec.Script, err)
				continue
			}
			text += string(b)
		}
		if text == "" {
			continue // this fault has no such variant
		}
		checked++
		if !setter.MatchString(text) {
			t.Errorf("%s: its recovery or preserve check looks for application_name %q but its %s never sets it",
				f.ID, name, label)
		}
	}
	return checked
}
