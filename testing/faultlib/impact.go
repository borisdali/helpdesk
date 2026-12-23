package faultlib

import (
	"fmt"
	"strings"
)

// What a fault's injection does to its target, and so whether the target has to be a verified clone.
//
// This is a third classification beside two that already exist, and answers a different question from each:
//
//   - ActionClass (read, write, destructive, escalation) classifies an AGENT or operator action, by its verb, for the
//     policy engine: may it run, does it need approval. Nothing here goes through the policy engine.
//   - severity (critical, high, medium) says how bad the failure scenario is.
//   - impact says what the HARNESS's injection does to the target: whether its effect would survive the fault's own
//     teardown. The action classes cannot say that (opening sessions and changing archive_command are both "write"), and
//     it is what decides whether the target must be a verified clone.
const (
	// ImpactRuntime is transient state only: sessions, locks, a temporary object. The teardown ends it and nothing
	// durable changed. It needs no clone.
	ImpactRuntime = "runtime"
	// ImpactConfig changes the instance's configuration or the access it allows. The teardown restores it.
	ImpactConfig = "config"
	// ImpactData creates, changes or destroys durable data, the data directory, WAL or the backup repository.
	ImpactData = "data"
	// ImpactHost stops, pauses or kills a process or container, or fills a disk: it affects what the instance can do at all.
	ImpactHost = "host"
)

// Impacts lists the valid values, in the order the documentation gives them.
var Impacts = []string{ImpactRuntime, ImpactConfig, ImpactData, ImpactHost}

// ValidImpact reports whether s is one of the four values.
func ValidImpact(s string) bool {
	for _, v := range Impacts {
		if s == v {
			return true
		}
	}
	return false
}

// ImpactProblem says what is wrong with a fault's impact, or "" when it is fine. A fault with no impact is a problem
// because the safe reading of "unknown" is the strictest one, and the author should say what the fault does.
func (f Failure) ImpactProblem() string {
	switch {
	case strings.TrimSpace(f.Impact) == "":
		return fmt.Sprintf("missing impact: say what the injection does to the target (%s)", strings.Join(Impacts, ", "))
	case !ValidImpact(f.Impact):
		return fmt.Sprintf("impact %q is not one of %s", f.Impact, strings.Join(Impacts, ", "))
	}
	return ""
}

// EffectiveImpact is the impact the harness acts on: the declared one, or ImpactData when it is missing or not a valid
// value. The strict reading is the default so that a catalog nobody has classified can never be injected into a server
// that is not a verified clone by leaving the field out.
func (f Failure) EffectiveImpact() string {
	if ValidImpact(f.Impact) {
		return f.Impact
	}
	return ImpactData
}

// NeedsClone reports whether the fault may run only on a verified clone.
//
// It applies to faults against a DATABASE: a drill record names a database clone, so it cannot license a Kubernetes
// workload. The k8s-* and compound-* faults deploy a broken workload of their own into a namespace and are covered by the
// tag and environment checks (and the namespace guards in their own scripts); a license for a disposable cluster is not
// part of this rule. A runtime fault needs no clone.
func (f Failure) NeedsClone() bool {
	if f.EffectiveImpact() == ImpactRuntime {
		return false
	}
	return f.Category == "database" || f.Category == "host"
}
