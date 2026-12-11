package main

// `faulttest vault chain`: the state of the audit chain, and accepting a fork in it.
//
// The audit trail is a hash chain: each event names the hash of the one before it, so editing or
// removing an event shows. It talks to auditd directly (--audit-url), not through the gateway.
//
// A fork is what two auditd instances that did not coordinate leave behind: two events name the
// same predecessor. Nothing is missing and every hash is valid, so it is not tampering, but the
// chain no longer verifies as one line. It cannot be repaired without rewriting history, which
// would defeat the point of the log, so an administrator acknowledges it: a checkpoint event
// naming the fork, who accepted it and why, appended to the chain. docs/AUDIT.md describes it.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

const chainUsage = `Usage: faulttest vault chain [status] --audit-url URL [--api-key KEY]
       faulttest vault chain acknowledge --reason "..." --operator WHO --audit-url URL [--api-key KEY]

  status        Verify the audit chain and say what is wrong with it, if anything. The exit
                status is 1 when something unexplained is wrong. A fork (two writers appended from
                the same tip) is told apart from a missing link or a hash that does not match,
                which is what tampering looks like.
  acknowledge   Accept every fork not yet accepted, in your name and with your reason. Takes the
                admin role. Nothing recorded is changed: a checkpoint event is appended to the
                chain. It cannot excuse a missing link or an altered event.`

// chainAPI makes one request to auditd.
func chainAPI(cfg *HarnessConfig, method, path string, body, into any) error {
	base := strings.TrimSuffix(cfg.AuditURL, "/")
	if base == "" {
		return fmt.Errorf("--audit-url is required: auditd's address, for example http://localhost:1199")
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.GatewayAPIKey)
	}
	if cfg.OperatorID != "" {
		req.Header.Set("X-User", cfg.OperatorID)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("auditd returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(raw, into)
}

// formatChainStatus says what verification found, in words an auditor can act on.
func formatChainStatus(st audit.ChainStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Audit chain: %d event(s)\n", st.TotalEvents)
	switch st.State {
	case audit.ChainValid:
		b.WriteString("State: valid. Every link and every hash holds.\n")
	case audit.ChainValidExplainedForks:
		fmt.Fprintf(&b, "State: valid, with %d explained fork(s). Every fork was acknowledged by an administrator; nothing else is wrong.\n", st.ExplainedForks)
	case audit.ChainForked:
		fmt.Fprintf(&b, "State: FORKED, %d unacknowledged. Two writers appended from the same tip. Every event is present and every hash is valid: this is not tampering.\n", st.Forks-st.ExplainedForks)
	case audit.ChainBroken:
		b.WriteString("State: BROKEN. A link is missing or a hash does not match, which is what an altered or removed event looks like. A checkpoint cannot explain it: investigate.\n")
	default:
		fmt.Fprintf(&b, "State: %s\n", blankOr(st.State, "not reported (an older auditd)"))
	}
	for _, p := range st.Problems {
		switch {
		case p.Kind == audit.ChainFork && p.Explained:
			fmt.Fprintf(&b, "  fork at %s (against %s): acknowledged by %s on %s: %s\n", p.EventID, p.SiblingID, p.AcknowledgedBy, changeStamp(p.AcknowledgedAt), p.Reason)
		case p.Kind == audit.ChainFork:
			fmt.Fprintf(&b, "  fork at %s (against %s): not acknowledged\n", p.EventID, p.SiblingID)
		default:
			fmt.Fprintf(&b, "  %s at %s: %s\n", strings.ReplaceAll(p.Kind, "_", " "), p.EventID, p.Detail)
		}
	}
	return b.String()
}

// chainOperator refuses an acknowledgement with no whole identity to put on it.
func chainOperator(cfg *HarnessConfig) error {
	op := strings.TrimSpace(cfg.OperatorID)
	switch {
	case op == "":
		return fmt.Errorf("acknowledging a fork needs --operator (or HELPDESK_OPERATOR): a checkpoint is made by a named person")
	case strings.HasSuffix(op, "@") || strings.ContainsAny(op, " \t"):
		return fmt.Errorf("--operator %q does not look like a whole identity (an address cut after the @, or split by a space?)", cfg.OperatorID)
	}
	return nil
}

// runChain runs one `vault chain` subcommand and returns its output. clean is false when the
// chain has something wrong that nobody has explained.
func runChain(out io.Writer, cfg *HarnessConfig, sub, reason string) (clean bool, err error) {
	switch sub {
	case "", "status":
		var st audit.ChainStatus
		if err := chainAPI(cfg, http.MethodGet, "/v1/verify", nil, &st); err != nil {
			return false, fmt.Errorf("verifying the chain: %w", err)
		}
		fmt.Fprint(out, formatChainStatus(st))
		if !st.Valid && st.State == audit.ChainForked {
			fmt.Fprintln(out, "To accept it: faulttest vault chain acknowledge --reason \"...\" --operator <admin>")
		}
		return st.Valid, nil
	case "acknowledge":
		if err := chainOperator(cfg); err != nil {
			return false, err
		}
		if strings.TrimSpace(reason) == "" {
			return false, fmt.Errorf("acknowledge needs --reason: say what happened and what was done (for example, two auditd pods overlapped in a rolling update)")
		}
		var resp struct {
			Acknowledged []audit.AcknowledgedFork `json:"acknowledged"`
			Status       audit.ChainStatus        `json:"status"`
		}
		if err := chainAPI(cfg, http.MethodPost, "/v1/verify/acknowledge", map[string]string{"reason": reason}, &resp); err != nil {
			return false, err
		}
		if len(resp.Acknowledged) == 0 {
			fmt.Fprintln(out, "Nothing to acknowledge: no fork is waiting for it.")
		} else {
			fmt.Fprintf(out, "Acknowledged %d fork(s) as %s. A checkpoint event now records it in the chain; nothing recorded was changed.\n", len(resp.Acknowledged), cfg.OperatorID)
			for _, f := range resp.Acknowledged {
				fmt.Fprintf(out, "  %s (against %s)\n", f.EventID, f.SiblingID)
			}
		}
		fmt.Fprint(out, formatChainStatus(resp.Status))
		return resp.Status.Valid, nil
	}
	return false, fmt.Errorf("unknown chain subcommand %q\n%s", sub, chainUsage)
}

func vaultChain(args []string) {
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("vault chain", flag.ExitOnError)
	reason := fs.String("reason", "", "Why the fork is accepted (acknowledge only; required)")
	cfg := loadConfig(fs, args)
	clean, err := runChain(os.Stdout, cfg, sub, *reason)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if !clean {
		os.Exit(1)
	}
}
