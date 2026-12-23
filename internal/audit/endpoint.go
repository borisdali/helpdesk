package audit

import (
	"net"
	"strings"
)

// NormalizeEndpoint lowercases a host:port, drops a trailing /database, and treats the loopback names as one, so that
// "localhost:5432", "127.0.0.1:5432" and "[::1]:5432" are the same place. A drill's endpoints and an exercise's target are
// compared through it: the harness (which reads the target) and auditd (which checks the exercise against the drill) must
// agree on what "the same address" means, so there is one implementation.
func NormalizeEndpoint(ep string) string {
	ep = strings.ToLower(strings.TrimSpace(ep))
	if i := strings.Index(ep, "/"); i >= 0 {
		ep = ep[:i]
	}
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		host, port = ep, "5432"
	}
	switch host {
	case "127.0.0.1", "::1", "0.0.0.0", "":
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}
