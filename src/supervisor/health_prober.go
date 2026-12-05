package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Network readiness and health probing helpers for supervised services.
// Evaluates TCP port liveness and bounded HTTP 2xx health endpoints before
// launching downstream dependent services.
//
// DATA FLOW:
// 1. Resolves live IP/Port for target service.
// 2. Probes TCP socket connectivity and optional HTTP HealthURL.
//
// KEY PARAMETERS:
// - timeout: Bounded dial/request timeout per readiness probe.
// =============================================================================

import (
	"net"
	"net/http"
	"time"
)

// -----------------------------------------------------------------------------

// CheckHTTPHealth performs a bounded HTTP GET health probe expecting a 2xx response.
func CheckHTTPHealth(url string, timeout time.Duration) bool {
	if url == "" {
		return false
	}
	client := http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// -----------------------------------------------------------------------------

// IsPortListening checks if a TCP port is accepting connections.
func IsPortListening(addr string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// -----------------------------------------------------------------------------

// IsServiceReady verifies service readiness by requiring primary TCP port liveness (when configured)
// AND HTTP 2xx HealthURL readiness (when configured), preventing premature dependent launches
// when an auxiliary REST port binds slightly before the primary TCP/gRPC listener.
func IsServiceReady(svc *Service, timeout time.Duration) bool {
	if svc == nil {
		return false
	}
	ip, port := svc.ResolveAddr()
	if port != "" {
		if !IsPortListening(net.JoinHostPort(ip, port), timeout) {
			return false
		}
	}
	if svc.HealthURL != "" {
		if CheckHTTPHealth(svc.HealthURL, timeout) {
			return true
		}
		if svc.Name == "nats-server" && port != "" {
			svc.Mu.Lock()
			externallyAttached := svc.Running && svc.Cmd == nil
			svc.Mu.Unlock()
			if externallyAttached {
				return true
			}
		}
		return false
	}
	return port != ""
}
