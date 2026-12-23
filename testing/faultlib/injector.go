package faultlib

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"helpdesk/internal/infra"
	"helpdesk/testing/testutil"
)

// Injector handles failure injection and teardown.
type Injector struct {
	cfg *HarnessConfig

	mu         sync.Mutex
	lastOutput string // the output of the last Inject (shell_exec); see InjectOutput

	// licenseSrc is what the license check reads (license.go); zero means the real ones. mem holds the faults that have passed
	// the check, so that their teardown is not blocked by a failure to re-verify. A caller that builds a fresh Injector per
	// call shares one LicenseMemory between them (UseLicenseMemory).
	licenseSrc LicenseSources
	mem        *LicenseMemory
}

// NewInjector creates a new Injector with the given config.
func NewInjector(cfg *HarnessConfig) *Injector {
	return &Injector{cfg: cfg}
}

// Inject applies a failure mode. In external mode or when SSHHost is configured,
// ExternalInject is used when set.
func (i *Injector) Inject(ctx context.Context, f Failure) error {
	i.setOutput("")
	// Before anything runs: a fault that changes what it runs against runs only on a verified clone (license.go). Every entry
	// point injects through here, so none can skip the check.
	if err := i.checkLicense(ctx, f, "inject"); err != nil {
		return err
	}
	spec := f.Inject
	if (i.cfg.External || i.cfg.SSHHost != "") && f.ExternalInject.Type != "" {
		spec = f.ExternalInject
	}
	return i.exec(ctx, spec, "inject")
}

// InjectOutput is the output of the last Inject, for a script that reports
// something back (a PITR fault's PITR_TARGET line). Only shell_exec and
// ssh_exec injections keep their output; teardown's is not kept.
func (i *Injector) InjectOutput() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.lastOutput
}

func (i *Injector) setOutput(s string) {
	i.mu.Lock()
	i.lastOutput = s
	i.mu.Unlock()
}

// Teardown removes a failure mode. In external mode or when SSHHost is configured,
// ExternalTeardown is used when set.
func (i *Injector) Teardown(ctx context.Context, f Failure) error {
	// A teardown is as able to do harm as an injection when nothing was injected: it is checked too, unless this injector
	// injected the fault itself.
	if err := i.checkLicense(ctx, f, "teardown"); err != nil {
		return err
	}
	spec := f.Teardown
	if (i.cfg.External || i.cfg.SSHHost != "") && f.ExternalTeardown.Type != "" {
		spec = f.ExternalTeardown
	}
	return i.exec(ctx, spec, "teardown")
}

func (i *Injector) exec(ctx context.Context, spec InjectSpec, phase string) error {
	slog.Info("executing injection spec", "type", spec.Type, "phase", phase)

	var err error
	switch spec.Type {
	case "":
		return nil // no-op; skip wait
	case "sql":
		err = i.execSQL(ctx, spec)
	case "docker":
		err = i.execDocker(ctx, spec)
	case "docker_exec":
		err = i.execDockerExec(ctx, spec)
	case "kustomize":
		err = i.execKustomize(ctx, spec)
	case "kustomize_delete":
		err = i.execKustomizeDelete(ctx, spec)
	case "config":
		err = i.execConfig(ctx, spec)
	case "ssh_exec":
		err = i.execSSH(ctx, spec, phase)
	case "shell_exec":
		err = i.execShell(ctx, spec, phase)
	default:
		return fmt.Errorf("unknown inject type: %s", spec.Type)
	}
	if err != nil {
		return err
	}

	if spec.Wait != "" {
		d, parseErr := time.ParseDuration(spec.Wait)
		if parseErr != nil {
			slog.Warn("invalid wait duration, skipping", "phase", phase, "wait", spec.Wait, "err", parseErr)
		} else {
			slog.Info("waiting after injection", "phase", phase, "duration", d)
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func (i *Injector) execSQL(ctx context.Context, spec InjectSpec) error {
	connStr := i.resolvedConnStr()
	if spec.Target == "replica" {
		if i.cfg.ReplicaConnStr == "" {
			return fmt.Errorf("this fault targets the replica but --replica-conn is not set; provide a replica connection string to run it")
		}
		connStr = i.resolvedReplicaConnStr()
	}

	if spec.ScriptInline != "" {
		return testutil.RunSQLString(ctx, connStr, spec.ScriptInline)
	}
	if spec.Script != "" {
		scriptPath := filepath.Join(i.cfg.TestingDir, spec.Script)
		if spec.ExecVia == "pgloader" {
			return testutil.RunSQLViaPgloader(ctx, scriptPath)
		}
		return testutil.RunSQL(ctx, connStr, scriptPath)
	}
	return nil
}

func (i *Injector) resolvedConnStr() string {
	connStr, _ := i.resolvedConnEnv()
	return connStr
}

// resolvedReplicaConnStr resolves cfg.ReplicaConnStr through the infra config
// the same way resolvedConnStr resolves the primary, so callers can pass an
// infra key (e.g. "alloydb-replica") instead of a raw DSN.
func (i *Injector) resolvedReplicaConnStr() string {
	if i.cfg.InfraConfigPath != "" && i.cfg.ReplicaConnStr != "" {
		if cfg, err := infra.Load(i.cfg.InfraConfigPath); err == nil {
			if db, _, ok := cfg.FindDBByConnStr(i.cfg.ReplicaConnStr); ok {
				return db.ResolvedConnectionString()
			}
		}
	}
	return i.cfg.ReplicaConnStr
}

func (i *Injector) execDocker(ctx context.Context, spec InjectSpec) error {
	switch spec.Action {
	case "stop":
		return testutil.DockerComposeStop(ctx, spec.Service)
	case "start":
		return testutil.DockerComposeStart(ctx, spec.Service)
	case "kill":
		sig := spec.Signal
		if sig == "" {
			sig = "SIGKILL"
		}
		return testutil.DockerComposeKill(ctx, sig, spec.Service)
	case "pause":
		return testutil.DockerComposePause(ctx, spec.Service)
	case "unpause":
		return testutil.DockerComposeUnpause(ctx, spec.Service)
	default:
		return fmt.Errorf("unknown docker action: %s", spec.Action)
	}
}

func (i *Injector) execDockerExec(ctx context.Context, spec InjectSpec) error {
	container := spec.ExecVia
	if container == "" {
		container = "helpdesk-test-pgloader"
	}
	if spec.ScriptInline != "" {
		return testutil.DockerExecInlineScript(ctx, container, []byte(spec.ScriptInline), spec.User, spec.Detach)
	}
	scriptPath := filepath.Join(i.cfg.TestingDir, spec.Script)
	return testutil.DockerCopyAndExec(ctx, container, scriptPath, spec.Detach)
}

func (i *Injector) execKustomize(ctx context.Context, spec InjectSpec) error {
	overlayDir := filepath.Join(i.cfg.TestingDir, spec.Overlay)
	return testutil.KustomizeApply(ctx, overlayDir, i.cfg.KubeContext)
}

func (i *Injector) execKustomizeDelete(ctx context.Context, spec InjectSpec) error {
	overlayDir := filepath.Join(i.cfg.TestingDir, spec.Overlay)
	if err := testutil.KustomizeDelete(ctx, overlayDir, i.cfg.KubeContext); err != nil {
		return err
	}

	// If restore is specified, re-apply the base.
	if restore, ok := spec.Restore.(string); ok && restore != "" {
		restoreDir := filepath.Join(i.cfg.TestingDir, restore)
		return testutil.KustomizeApply(ctx, restoreDir, i.cfg.KubeContext)
	}
	return nil
}

func (i *Injector) execConfig(ctx context.Context, spec InjectSpec) error {
	// Config override: temporarily change the connection string.
	if newConn, ok := spec.Override["connection_string"]; ok {
		i.cfg.ConnStr = newConn
	}
	return nil
}

// execShell runs an inline bash script or script file on the local host.
// Useful for multi-step inject/teardown that mix docker exec, docker cp, etc.
func (i *Injector) execShell(ctx context.Context, spec InjectSpec, phase string) error {
	var scriptContent []byte
	if spec.ScriptInline != "" {
		scriptContent = []byte(spec.ScriptInline)
	} else if spec.Script != "" {
		path := filepath.Join(i.cfg.TestingDir, spec.Script)
		var err error
		scriptContent, err = os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("shell_exec: reading %s: %v", path, err)
		}
	} else {
		return fmt.Errorf("shell_exec: script or script_inline is required")
	}
	connStr, pgpassword := i.resolvedConnEnv()
	cmd := exec.CommandContext(ctx, "bash", "-s")
	cmd.Stdin = bytes.NewReader(scriptContent)
	// Expose the resolved connection string so scripts can use $FAULTTEST_CONN.
	// Also set PGPASSWORD when the infra config supplies a password via
	// password_env, preventing psql from opening /dev/tty and hanging.
	env := append(os.Environ(), "FAULTTEST_CONN="+connStr)
	if pgpassword != "" {
		env = append(env, "PGPASSWORD="+pgpassword)
	}
	// Expose the infra config's container_name so scripts (e.g.
	// db-connection-refused's "docker stop $FAULTTEST_CONTAINER") never need
	// to hardcode a name.
	env = append(env, "FAULTTEST_CONTAINER="+i.resolvedContainerName())
	if i.cfg.KubeContext != "" {
		env = append(env, "FAULTTEST_K8S_CONTEXT="+i.cfg.KubeContext)
	}
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("shell_exec: %v\n%s", err, output)
	}
	if phase == "inject" {
		i.setOutput(string(output))
	}
	slog.Info("shell_exec completed", "output", strings.TrimSpace(string(output)))
	return nil
}

// resolvedConnEnv returns the libpq connection string and, separately, the
// password to set as PGPASSWORD. --conn (cfg.ConnStr) is documented as the
// literal injection DSN, not necessarily an infra config key — so lookup
// uses FindDBByConnStr, which matches by config key, display name, or full/
// endpoint connection string, not a literal map-key lookup. The entry's
// ResolvedConnectionString() is used and its password_env value is read from
// the environment when a match is found. Falls back to cfg.ConnStr / "" when
// no match is found or no infra config is configured.
func (i *Injector) resolvedConnEnv() (connStr, pgpassword string) {
	if i.cfg.InfraConfigPath != "" {
		if cfg, err := infra.Load(i.cfg.InfraConfigPath); err == nil {
			if db, _, ok := cfg.FindDBByConnStr(i.cfg.ConnStr); ok {
				pw := ""
				if db.PasswordEnv != "" {
					pw = os.Getenv(db.PasswordEnv)
				}
				return db.ResolvedConnectionString(), pw
			}
		}
	}
	return i.cfg.ConnStr, ""
}

// resolvedContainerName returns the container name for the current injection
// target. Checked in order: (1) infra config container_name matched via
// FindDBByConnStr against the --conn DSN (key, name, or connection-string
// match — see resolvedConnEnv), (2) AutoDBContainerName when --auto-db is
// active. Exposed as $FAULTTEST_CONTAINER to shell_exec/ssh_exec
// inject/teardown scripts so they never need to hardcode a name.
func (i *Injector) resolvedContainerName() string {
	if i.cfg.InfraConfigPath != "" {
		if cfg, err := infra.Load(i.cfg.InfraConfigPath); err == nil {
			if db, _, ok := cfg.FindDBByConnStr(i.cfg.ConnStr); ok {
				return db.ContainerName
			}
		}
	}
	return i.cfg.AutoDBContainerName
}

// execSSH runs a script on a remote host via SSH.
// spec.ExecVia is the target in "user@host" or "host" form; cfg.SSHHost is used
// as fallback when ExecVia is empty. The SSH user from HarnessConfig is prepended
// when no "@" is present. Script content is streamed via stdin.
//
// An inject script's output is kept (see InjectOutput), as for shell_exec: a
// point-in-time fault on a VM prints its recovery target over SSH.
func (i *Injector) execSSH(ctx context.Context, spec InjectSpec, phase string) error {
	target := spec.ExecVia
	if target == "" {
		target = i.cfg.SSHHost
	}
	if target == "" {
		return fmt.Errorf("ssh_exec: exec_via (remote host) is required; pass --ssh-host or set exec_via in the catalog")
	}

	// If ExecVia has no "@", prepend the configured SSH user.
	if !strings.Contains(target, "@") && i.cfg.SSHUser != "" {
		target = i.cfg.SSHUser + "@" + target
	}

	// Resolve script content.
	var scriptContent []byte
	switch {
	case spec.ScriptInline != "":
		scriptContent = []byte(spec.ScriptInline)
	case spec.Script != "":
		scriptPath := filepath.Join(i.cfg.TestingDir, spec.Script)
		var err error
		scriptContent, err = os.ReadFile(scriptPath)
		if err != nil {
			return fmt.Errorf("ssh_exec: reading script %s: %v", scriptPath, err)
		}
	default:
		return fmt.Errorf("ssh_exec: script or script_inline is required")
	}

	// Prepend a profile source + variable exports so the remote script can use
	// $FAULTTEST_CONN and $FAULTTEST_CONTAINER without requiring the SSH server
	// to accept env vars. Non-interactive bash -s sessions don't load ~/.bashrc
	// or ~/.profile, so docker/kubectl may not be in PATH without this.
	connStr, _ := i.resolvedConnEnv()
	var preamble strings.Builder
	// Extend PATH to cover common Docker/kubectl install locations.
	// Non-interactive SSH sessions on macOS/Linux start with a minimal PATH
	// (/usr/bin:/bin) — Docker Desktop, Homebrew, and nvm all install outside
	// that. We extend rather than replace so any existing entries are kept.
	preamble.WriteString(`export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin:$PATH"` + "\n")
	fmt.Fprintf(&preamble, "export FAULTTEST_CONN=%q\n", connStr)
	if containerName := i.resolvedContainerName(); containerName != "" {
		fmt.Fprintf(&preamble, "export FAULTTEST_CONTAINER=%q\n", containerName)
	}
	scriptContent = append([]byte(preamble.String()), scriptContent...)

	args := []string{"-o", "StrictHostKeyChecking=no", "-o", "BatchMode=yes"}
	if i.cfg.SSHKeyPath != "" {
		args = append(args, "-i", i.cfg.SSHKeyPath)
	}
	if i.cfg.SSHPort != 0 {
		args = append(args, "-p", fmt.Sprintf("%d", i.cfg.SSHPort))
	}
	args = append(args, target, "bash -s")

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = bytes.NewReader(scriptContent)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ssh_exec on %s: %v\n%s", target, err, output)
	}
	if phase == "inject" {
		i.setOutput(string(output))
	}
	slog.Info("ssh_exec completed", "target", target, "output", strings.TrimSpace(string(output)))
	return nil
}
