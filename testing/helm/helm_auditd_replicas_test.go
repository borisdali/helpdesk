package helm_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The audit log is a hash chain. Two auditd pods that append without coordination fork it, and a
// default rolling update runs two pods at once. So the chart is safe by default (one replica,
// Recreate), allows more only with a Postgres backend, and refuses an unsafe combination when it
// renders instead of when the chain forks.

func auditdSpec(t *testing.T, setFlags ...string) (replicas int, strategy string) {
	t.Helper()
	dep, ok := render(t, setFlags...)["Deployment/test-auditd"]
	if !ok {
		t.Fatal("Deployment/test-auditd not found")
	}
	spec, _ := dep["spec"].(map[string]any)
	switch v := spec["replicas"].(type) {
	case int:
		replicas = v
	case int64:
		replicas = int(v)
	case float64:
		replicas = int(v)
	default:
		t.Fatalf("spec.replicas = %#v", spec["replicas"])
	}
	strat, _ := spec["strategy"].(map[string]any)
	strategy, _ = strat["type"].(string)
	return replicas, strategy
}

// helmFails renders the chart expecting it to be refused, and returns helm's message.
func helmFails(t *testing.T, setFlags ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not in PATH; skipping Helm chart tests")
	}
	args := []string{"template", "test", chartPath(t)}
	for _, f := range setFlags {
		args = append(args, "--set", f)
	}
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err == nil {
		t.Fatalf("helm template %v rendered; it must be refused:\n%s", setFlags, out)
	}
	return string(out)
}

func TestAuditd_DefaultsToOneReplicaAndRecreate(t *testing.T) {
	replicas, strategy := auditdSpec(t)
	if replicas != 1 || strategy != "Recreate" {
		t.Errorf("replicas = %d, strategy = %q: the default must never run two auditd writers at once", replicas, strategy)
	}
}

func TestAuditd_PostgresMayRunSeveralReplicasWithARollingUpdate(t *testing.T) {
	replicas, strategy := auditdSpec(t,
		"governance.auditd.dsnSecret=auditd-dsn", "governance.auditd.replicas=3", "governance.auditd.strategy=RollingUpdate")
	if replicas != 3 || strategy != "RollingUpdate" {
		t.Errorf("replicas = %d, strategy = %q, want 3 and RollingUpdate", replicas, strategy)
	}
	// Postgres alone changes neither: more is a choice.
	replicas, strategy = auditdSpec(t, "governance.auditd.dsnSecret=auditd-dsn")
	if replicas != 1 || strategy != "Recreate" {
		t.Errorf("a Postgres backend alone gave replicas = %d, strategy = %q", replicas, strategy)
	}
}

func TestAuditd_RefusesToRenderWhatWouldShareASQLiteFile(t *testing.T) {
	for _, c := range []struct {
		name string
		set  []string
		want string
	}{
		{"several replicas on SQLite", []string{"governance.auditd.replicas=2"}, "replicas > 1 needs a Postgres backend"},
		{"a rolling update on SQLite", []string{"governance.auditd.strategy=RollingUpdate"}, "RollingUpdate needs a Postgres backend"},
		{"a strategy that is neither", []string{"governance.auditd.strategy=Blue", "governance.auditd.dsnSecret=x"}, "must be Recreate or RollingUpdate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if out := helmFails(t, c.set...); !strings.Contains(out, c.want) {
				t.Errorf("helm said:\n%s\nwant it to say %q", out, c.want)
			}
		})
	}
}

// A release upgraded with --reuse-values carries none of the keys added since it was installed.
func TestAuditd_RendersWhenTheNewValuesAreMissing(t *testing.T) {
	replicas, strategy := auditdSpec(t, "setjson:governance.auditd.replicas=null", "setjson:governance.auditd.strategy=null")
	if replicas != 1 || strategy != "Recreate" {
		t.Errorf("with the keys unset: replicas = %d, strategy = %q, want the safe defaults", replicas, strategy)
	}
}
