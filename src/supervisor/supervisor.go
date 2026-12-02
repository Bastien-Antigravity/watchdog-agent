package supervisor

// cli:allow-print

// =============================================================================
// ESSENTIAL PROCESS:
// Core supervisor engine managing lifecycle, port liveness, execution loops,
// process group management, stdout/stderr multiplexing, and graceful teardown
// for all supervised ecosystem child daemons.
//
// DATA FLOW:
// 1. Accepts service topology specifications and dynamic environment definitions.
// 2. Polls TCP listener ports to resolve dependency readiness.
// 3. Spawns child processes in isolated process groups and streams logs with ANSI prefixes.
// 4. Traps failures and executes auto-restart loops with exponential backoff.
//
// KEY PARAMETERS:
// - Services: Global slice of registered service topology definitions.
// - activeCmds: Mutex-guarded tracking list of active OS command handles.
// =============================================================================

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"
)

// MaxLogLineBytes caps a single piped subprocess stdout/stderr line to bound memory.
const MaxLogLineBytes = 64 * 1024

// -----------------------------------------------------------------------------

var (
	activeCmds              []*exec.Cmd
	activeCmdsMu            sync.Mutex
	Services                []*Service
	OnCircuitBreakerTripped func(svc *Service, crashCount int, window time.Duration)
	shuttingDown            atomic.Bool
)

// -----------------------------------------------------------------------------

// LogInfo writes a formatted message with watchdog prefix to stdout/logger
func LogInfo(svc, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if Logger != nil {
		Logger.Info("[%s] %s", svc, msg)
	} else {
		fmt.Printf("[%s] %s\n", svc, msg)
	}
}

// LogError writes a formatted error message with watchdog prefix to stderr/logger
func LogError(svc, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if Logger != nil {
		Logger.Error("[%s] %s", svc, msg)
	} else {
		fmt.Fprintf(os.Stderr, "[%s] %s\n", svc, msg)
	}
}

// FindServiceByName retrieves a registered service pointer by name
func FindServiceByName(name string) *Service {
	for _, s := range Services {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// RegisterCmd adds a command to the active list
func RegisterCmd(cmd *exec.Cmd) {
	activeCmdsMu.Lock()
	defer activeCmdsMu.Unlock()
	activeCmds = append(activeCmds, cmd)
}

// UnregisterCmd removes a command from the active list
func UnregisterCmd(cmd *exec.Cmd) {
	activeCmdsMu.Lock()
	defer activeCmdsMu.Unlock()
	for i, c := range activeCmds {
		if c == cmd {
			activeCmds = append(activeCmds[:i], activeCmds[i+1:]...)
			break
		}
	}
}

// BuildService executes the compilation step for a service
func BuildService(svc *Service) error {
	if svc.BuildCmd == "" {
		return nil
	}

	LogInfo(svc.Name, "Compiling binary with %s %v...", svc.BuildCmd, svc.BuildArgs)
	cmd := exec.Command(svc.BuildCmd, svc.BuildArgs...)
	cmd.Dir = svc.Path
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build failed for %s: %w", svc.Name, err)
	}
	LogInfo(svc.Name, "Build successful.")
	return nil
}

// KillAll halts all supervisor restart loops and kills all supervised command processes in parallel.
func KillAll() {
	shuttingDown.Store(true)
	for _, svc := range Services {
		svc.Mu.Lock()
		svc.Paused = true
		svc.Mu.Unlock()
	}

	activeCmdsMu.Lock()
	cmds := make([]*exec.Cmd, len(activeCmds))
	copy(cmds, activeCmds)
	activeCmdsMu.Unlock()

	var wg sync.WaitGroup
	for _, cmd := range cmds {
		if cmd != nil && cmd.Process != nil {
			wg.Add(1)
			go func(c *exec.Cmd) {
				defer wg.Done()
				utils.KillProcessGroup(c)
			}(cmd)
		}
	}
	wg.Wait()
}

// RestartAllServices unpauses all supervised services, clears crash history, and terminates active processes in parallel so the supervisor relaunches them.
func RestartAllServices() {
	for _, svc := range Services {
		svc.Mu.Lock()
		svc.Paused = false
		svc.ResetCrashLoopLocked()
		svc.Mu.Unlock()
	}

	activeCmdsMu.Lock()
	cmds := make([]*exec.Cmd, len(activeCmds))
	copy(cmds, activeCmds)
	activeCmdsMu.Unlock()

	var wg sync.WaitGroup
	for _, cmd := range cmds {
		if cmd != nil && cmd.Process != nil {
			wg.Add(1)
			go func(c *exec.Cmd) {
				defer wg.Done()
				utils.KillProcessGroup(c)
			}(cmd)
		}
	}
	wg.Wait()
}

// PipeOutput routes logs from subprocess stdout/stderr with service prefixes,
// capping individual lines at MaxLogLineBytes to prevent unbounded memory growth.
func PipeOutput(name, colorCode string, reader io.Reader) {
	pipeOutputToWriter(os.Stdout, name, colorCode, reader, MaxLogLineBytes)
}

func pipeOutputToWriter(w io.Writer, name, colorCode string, reader io.Reader, maxLineBytes int) {
	if maxLineBytes <= 0 {
		maxLineBytes = MaxLogLineBytes
	}
	r := bufio.NewReaderSize(reader, maxLineBytes)
	for {
		lineBuf := make([]byte, 0, 256)
		truncated := false
		var readErr error

		for {
			frag, err := r.ReadSlice('\n')
			if !truncated && len(frag) > 0 {
				remaining := maxLineBytes - len(lineBuf)
				if len(frag) > remaining {
					lineBuf = append(lineBuf, frag[:remaining]...)
					truncated = true
				} else {
					lineBuf = append(lineBuf, frag...)
				}
			}
			if err != bufio.ErrBufferFull {
				readErr = err
				break
			}
		}

		if len(lineBuf) > 0 || truncated {
			if len(lineBuf) > 0 && lineBuf[len(lineBuf)-1] == '\n' {
				lineBuf = lineBuf[:len(lineBuf)-1]
			}
			if truncated {
				_, _ = fmt.Fprintf(w, "%s[%s]%s %s ...[truncated]\n", colorCode, name, ColorReset, string(lineBuf))
			} else {
				_, _ = fmt.Fprintf(w, "%s[%s]%s %s\n", colorCode, name, ColorReset, string(lineBuf))
			}
		}

		if readErr != nil {
			break
		}
	}
}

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

// IsPortListening checks if TCP port listens
func IsPortListening(addr string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// IsServiceReady verifies service readiness via HealthURL (if set) or TCP port check.
func IsServiceReady(svc *Service, timeout time.Duration) bool {
	if svc == nil {
		return false
	}
	if svc.HealthURL != "" {
		if CheckHTTPHealth(svc.HealthURL, timeout) {
			return true
		}
		if svc.Name == "nats-server" {
			svc.Mu.Lock()
			externallyAttached := svc.Running && svc.Cmd == nil
			svc.Mu.Unlock()
			if !externallyAttached {
				return false
			}
		} else {
			return false
		}
	}
	ip, port := svc.ResolveAddr()
	if port == "" {
		return false
	}
	return IsPortListening(net.JoinHostPort(ip, port), timeout)
}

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

// MonitorAndSupervise is the supervisor runner loop
func MonitorAndSupervise(svc *Service, baseEnv []string, localIPs map[string]bool) {
	for {
		if shuttingDown.Load() {
			return
		}

		// 0. Check if supervision is paused by operator or waiting on half-open recovery probe
		svc.Mu.Lock()
		if svc.Paused {
			if svc.InCrashLoop && !svc.HalfOpenProbeAt.IsZero() {
				now := time.Now()
				if !now.Before(svc.HalfOpenProbeAt) {
					svc.Paused = false
					svc.HalfOpenProbeAt = time.Time{}
					svc.Mu.Unlock()
					LogInfo(svc.Name, "Circuit breaker half-open recovery probe triggered...")
				} else {
					sleepFor := time.Until(svc.HalfOpenProbeAt)
					if sleepFor > 250*time.Millisecond {
						sleepFor = 250 * time.Millisecond
					} else if sleepFor < 10*time.Millisecond {
						sleepFor = 10 * time.Millisecond
					}
					svc.Mu.Unlock()
					time.Sleep(sleepFor)
					continue
				}
			} else {
				svc.Mu.Unlock()
				time.Sleep(250 * time.Millisecond)
				continue
			}
		} else {
			svc.Mu.Unlock()
		}

		// 1. Wait for dependencies to be healthy
		for _, depName := range svc.Deps {
			depSvc := FindServiceByName(depName)
			if depSvc == nil {
				continue
			}

			depIP, depPort := depSvc.ResolveAddr()
			depAddr := net.JoinHostPort(depIP, depPort)
			LogInfo(svc.Name, "Waiting for dependency '%s' on %s...", depName, depAddr)
			lastLogTime := time.Now()
			waited := false
			backoff := 50 * time.Millisecond
			for {
				if shuttingDown.Load() {
					return
				}
				svc.Mu.Lock()
				isPaused := svc.Paused
				svc.Mu.Unlock()
				if isPaused {
					break
				}

				if IsServiceReady(depSvc, 500*time.Millisecond) {
					if waited {
						// Brief settling delay on initial cold boot to let runtime initialize after port opens
						time.Sleep(50 * time.Millisecond)
					}
					break
				}
				depIP, depPort = depSvc.ResolveAddr()
				depAddr = net.JoinHostPort(depIP, depPort)
				waited = true
				if time.Since(lastLogTime) >= 10*time.Second {
					LogInfo(svc.Name, "Still waiting for dependency '%s' on %s...", depName, depAddr)
					lastLogTime = time.Now()
				}
				time.Sleep(backoff)
				if backoff < 500*time.Millisecond {
					backoff *= 2
					if backoff > 500*time.Millisecond {
						backoff = 500 * time.Millisecond
					}
				}
			}
			svc.Mu.Lock()
			isPaused := svc.Paused
			svc.Mu.Unlock()
			if isPaused {
				break
			}
			LogInfo(svc.Name, "Dependency '%s' is ready.", depName)
		}

		svc.Mu.Lock()
		if svc.Paused {
			svc.Mu.Unlock()
			continue
		}
		svc.Mu.Unlock()

		// Special handling for NATS event bus / infrastructure service:
		if svc.Name == "nats-server" {
			checkHost := svc.IP
			if checkHost == "" {
				checkHost = "127.0.0.1"
			}
			addr := net.JoinHostPort(checkHost, svc.Port)

			// If NATS is already active on the target port (e.g. running via Docker container, brew services, or external daemon)
			if IsPortListening(addr, 500*time.Millisecond) {
				LogInfo(svc.Name, "NATS server is already online on %s (managed externally or via Docker). Attached.", addr)
				svc.Mu.Lock()
				svc.Running = true
				svc.Cmd = nil
				svc.Mu.Unlock()

				// Monitor port liveness in loop
				for {
					if shuttingDown.Load() {
						return
					}
					time.Sleep(3 * time.Second)
					if shuttingDown.Load() {
						return
					}
					if !IsPortListening(addr, 1*time.Second) {
						LogError(svc.Name, "NATS server on %s is no longer reachable! Re-entering supervision...", addr)
						svc.Mu.Lock()
						svc.Running = false
						svc.Mu.Unlock()
						break
					}
				}
				continue
			}

			// If NATS is not listening and we don't have a runnable native binary
			if svc.RunCmd == "" {
				LogError(svc.Name, "NATS server is not running on %s, and no native 'nats-server' binary was found in PATH on %s/%s.", addr, runtime.GOOS, runtime.GOARCH)

				// Check if Docker is available to start the container
				if dockerPath, err := exec.LookPath("docker"); err == nil {
					LogInfo(svc.Name, "Attempting auto-recovery: starting NATS container via Docker...")
					startCmd := exec.Command(dockerPath, "start", "nats-server")
					if err := startCmd.Run(); err != nil {
						portMap := svc.Port + ":" + svc.Port
						dockerArgs := []string{"run", "-d", "--name", "nats-server", "-p", portMap}
						httpPort := ""
						if AppConfig != nil && AppConfig.Config != nil {
							if capMap, ok := AppConfig.Capabilities["nats"].(map[string]interface{}); ok {
								httpPort = mapString(capMap, "http_port")
							}
						}
						if httpPort != "" {
							dockerArgs = append(dockerArgs, "-p", httpPort+":"+httpPort, "nats:2.12.6-alpine3.22", "-m", httpPort, "-js")
						} else {
							dockerArgs = append(dockerArgs, "nats:2.12.6-alpine3.22", "-js")
						}
						runCmd := exec.Command(dockerPath, dockerArgs...)
						_ = runCmd.Run()
					}
					time.Sleep(2 * time.Second)
					if IsPortListening(addr, 1*time.Second) {
						LogInfo(svc.Name, "Successfully auto-started NATS container on %s via Docker.", addr)
						continue
					}
				}

				LogError(svc.Name, "Please start NATS via Docker ('docker run -d --name nats-server -p 4222:4222 nats:alpine') or install nats-server. Retrying in 5s...")
				time.Sleep(5 * time.Second)
				continue
			}
		}

		// Special handling for TimescaleDB/Postgres infrastructure service:
		if svc.Name == "timescale-db" {
			checkHost := svc.IP
			if checkHost == "" {
				checkHost = "127.0.0.1"
			}
			addr := net.JoinHostPort(checkHost, svc.Port)

			if LaunchPostgresAttempt(addr) {
				LogInfo(svc.Name, "TimescaleDB/Postgres is online on %s. Attached.", addr)
				svc.Mu.Lock()
				svc.Running = true
				svc.Cmd = nil
				svc.Mu.Unlock()

				// Monitor port liveness in loop
				for {
					if shuttingDown.Load() {
						return
					}
					time.Sleep(3 * time.Second)
					if shuttingDown.Load() {
						return
					}
					if !IsPortListening(addr, 1*time.Second) {
						LogError(svc.Name, "TimescaleDB/Postgres on %s is no longer reachable! Re-entering supervision...", addr)
						svc.Mu.Lock()
						svc.Running = false
						svc.Mu.Unlock()
						break
					}
				}
				continue
			}
			time.Sleep(5 * time.Second)
			continue
		}

		// 2. Clear port just in case it is occupied by an orphaned instance
		liveIP, livePort := svc.ResolveAddr()
		if livePort != "" {
			checkHost := liveIP
			if checkHost == "" {
				checkHost = "127.0.0.1"
			}
			addr := net.JoinHostPort(checkHost, livePort)
			for {
				if !IsPortListening(addr, 100*time.Millisecond) {
					break
				}
				isFleet, err := utils.IsOccupantFleetService(livePort)
				if err != nil {
					LogError(svc.Name, "Failed to inspect port occupant: %v", err)
				}
				if isFleet {
					LogError(svc.Name, "Port %s is occupied by a fleet service! Attempting to clean up orphaned process...", livePort)
					utils.KillProcessOnPort(livePort)
					time.Sleep(500 * time.Millisecond)
				} else {
					LogError(svc.Name, "Port %s is occupied by a non-fleet service! Please free the port to proceed. Retrying in 5 seconds...", livePort)
					time.Sleep(5 * time.Second)
				}
			}
		}

		// 3. Start the subprocess
		LogInfo(svc.Name, "Launching process...")
		cmd := exec.Command(svc.RunCmd, svc.RunArgs...)
		cmd.Dir = svc.Path
		cmd.Env = baseEnv

		// Set process group attributes cross-platform to allow clean child process tree termination
		utils.SetSysProcAttrGroup(cmd)

		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			LogError(svc.Name, "Failed to create stdout pipe: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}

		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			LogError(svc.Name, "Failed to create stderr pipe: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}

		if err := cmd.Start(); err != nil {
			LogError(svc.Name, "Failed to start process: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}
		launchTime := time.Now()

		RegisterCmd(cmd)
		if oldCmd := svc.ActiveCmd.Swap(cmd); oldCmd != nil && oldCmd != cmd && oldCmd.Process != nil {
			LogInfo(svc.Name, "Replacing older process instance (PID %d) with newly started PID %d...", oldCmd.Process.Pid, cmd.Process.Pid)
			utils.KillProcessGroup(oldCmd)
		}
		svc.Mu.Lock()
		svc.Cmd = cmd
		svc.Running = true
		svc.Mu.Unlock()

		LogInfo(svc.Name, "Process started with PID %d", cmd.Process.Pid)

		// Pipe outputs in goroutines with WaitGroup to prevent truncated crash logs [WD-02]
		var pipeWg sync.WaitGroup
		pipeWg.Add(2)
		go func() {
			defer pipeWg.Done()
			PipeOutput(svc.Name, svc.LogColor, stdoutPipe)
		}()
		go func() {
			defer pipeWg.Done()
			PipeOutput(svc.Name, svc.LogColor, stderrPipe)
		}()

		// Block until process exits
		err = cmd.Wait()
		pipeWg.Wait()
		UnregisterCmd(cmd)
		svc.ActiveCmd.CompareAndSwap(cmd, nil)

		if shuttingDown.Load() {
			svc.Mu.Lock()
			if svc.Cmd == cmd {
				svc.Running = false
				svc.Cmd = nil
			}
			svc.Mu.Unlock()
			return
		}

		svc.Mu.Lock()
		if svc.Cmd == cmd {
			svc.Running = false
			svc.Cmd = nil
		}
		wasPaused := svc.Paused
		maxCrashes := svc.MaxCrashes
		if maxCrashes <= 0 {
			maxCrashes = 3
		}
		crashWindow := svc.CrashWindow
		if crashWindow <= 0 {
			crashWindow = 30 * time.Second
		}
		restartDelay := svc.RestartDelay
		if restartDelay <= 0 {
			restartDelay = 3 * time.Second
		}
		maxBackoff := svc.MaxBackoff
		if maxBackoff <= 0 {
			maxBackoff = 60 * time.Second
		}

		if wasPaused {
			svc.Mu.Unlock()
			LogInfo(svc.Name, "Process exited while supervision is paused. Auto-restart suspended.")
			continue
		}

		// Sustained healthy execution resets accumulated crash-loop state
		if time.Since(launchTime) >= crashWindow {
			svc.ResetCrashLoopLocked()
		}

		// Evaluate crash loop circuit breaker
		now := time.Now()
		svc.CrashTimes = append(svc.CrashTimes, now)

		// Prune crashes older than the sliding window
		cutoff := now.Add(-crashWindow)
		var recentCrashes []time.Time
		for _, t := range svc.CrashTimes {
			if t.After(cutoff) {
				recentCrashes = append(recentCrashes, t)
			}
		}
		svc.CrashTimes = recentCrashes
		crashCount := len(recentCrashes)

		var tripped bool
		var firstTrip bool
		var nextProbeDelay time.Duration
		if svc.InCrashLoop || crashCount >= maxCrashes {
			firstTrip = !svc.InCrashLoop
			if firstTrip {
				svc.HalfOpenAttempts = 0
			} else {
				svc.HalfOpenAttempts++
			}
			nextProbeDelay = ComputeHalfOpenDelay(restartDelay, maxBackoff, svc.HalfOpenAttempts)
			svc.Paused = true
			svc.InCrashLoop = true
			svc.HalfOpenProbeAt = now.Add(nextProbeDelay)
			tripped = true
		}
		expBackoffDelay := ComputeRestartBackoff(restartDelay, maxBackoff, crashCount)
		svc.Mu.Unlock()

		if tripped {
			if firstTrip {
				LogError(svc.Name, "🚨 CRASH LOOP DETECTED: Process exited (%v) - %d crashes in %v (threshold: %d)! Circuit breaker tripped to PAUSED (half-open recovery probe in %v).", err, crashCount, crashWindow, maxCrashes, nextProbeDelay)
				if Logger != nil {
					Logger.Critical("Supervisor: Service '%s' tripped circuit breaker (%d crashes in %v). Half-open probe scheduled in %v.", svc.Name, crashCount, crashWindow, nextProbeDelay)
				}
				if OnCircuitBreakerTripped != nil {
					go OnCircuitBreakerTripped(svc, crashCount, crashWindow)
				}
			} else {
				LogError(svc.Name, "Half-open recovery probe failed (%v). Scheduling next probe in %v.", err, nextProbeDelay)
			}
			continue
		}

		LogError(svc.Name, "Process exited: %v (crash %d/%d in %v). Restarting in %v...", err, crashCount, maxCrashes, crashWindow, expBackoffDelay)
		time.Sleep(expBackoffDelay)
	}
}
