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
// fault whose verify_sql names an application_name, each injection that exists (the Docker
// script, the external script) must set that name.
func TestVerifySQLApplicationName_IsSetByEveryInjection(t *testing.T) {
	cat, err := LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`application_name\s*=\s*'([^']+)'`)
	checked := 0
	for _, f := range cat.Failures {
		m := re.FindStringSubmatch(f.Remediation.VerifySQL)
		if m == nil {
			continue
		}
		name := m[1]
		// The name can be set in a connection string (application_name=X), through the
		// environment (PGAPPNAME=X) or by the session itself (SET application_name='X').
		setter := regexp.MustCompile(`application_name\s*=\s*'?` + regexp.QuoteMeta(name) + `|PGAPPNAME=` + regexp.QuoteMeta(name))
		sets := func(text string) bool { return setter.MatchString(text) }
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
			if !sets(text) {
				t.Errorf("%s: verify_sql looks for application_name %q but its %s never sets it: the check is true before anyone acts",
					f.ID, name, label)
			}
		}
	}
	if checked == 0 {
		t.Error("no fault's verify_sql names an application_name: either the guard is out of date or the check was removed from db-idle-in-transaction")
	}
}
