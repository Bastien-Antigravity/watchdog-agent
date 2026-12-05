package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Crash-loop circuit breaker backoff math and sliding-window crash evaluation
// for supervised ecosystem processes.
//
// DATA FLOW:
// 1. Computes capped exponential restart delays and half-open probe intervals.
// 2. Evaluates sliding crash windows to trip or reset service circuit breakers.
//
// KEY PARAMETERS:
// - base / maxBackoff: Restart delay bounds per supervised Service.
// =============================================================================

import (
	"time"
)

// -----------------------------------------------------------------------------

// ComputeRestartBackoff calculates capped exponential restart backoff base * 2^(crashCount-1).
func ComputeRestartBackoff(base, maxBackoff time.Duration, crashCount int) time.Duration {
	if base <= 0 {
		base = 1 * time.Second
	}
	if maxBackoff <= 0 {
		maxBackoff = 60 * time.Second
	}
	if maxBackoff < base {
		maxBackoff = base
	}
	delay := base
	for i := 1; i < crashCount; i++ {
		if delay >= maxBackoff/2 {
			return maxBackoff
		}
		delay *= 2
	}
	if delay > maxBackoff {
		return maxBackoff
	}
	return delay
}

// -----------------------------------------------------------------------------

// ComputeHalfOpenDelay calculates capped exponential backoff for half-open circuit breaker probes.
func ComputeHalfOpenDelay(base, maxBackoff time.Duration, halfOpenAttempts int) time.Duration {
	if maxBackoff <= 0 {
		maxBackoff = 60 * time.Second
	}
	probeBase := 15 * time.Second
	if base > 0 && base*4 < probeBase {
		probeBase = base * 4
	}
	if probeBase > maxBackoff {
		probeBase = maxBackoff
	}
	delay := probeBase
	for i := 0; i < halfOpenAttempts; i++ {
		if delay >= maxBackoff/2 {
			return maxBackoff
		}
		delay *= 2
	}
	if delay > maxBackoff {
		return maxBackoff
	}
	return delay
}
