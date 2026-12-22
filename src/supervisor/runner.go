package supervisor

// cli:allow-print

// =============================================================================
// ESSENTIAL PROCESS:
// Core supervisor execution loop managing process group lifecycle, active command
// tracking, stdout/stderr bounded line piping, dependency readiness gating, and
// graceful reverse-tier teardown across all supervised ecosystem daemons.
//
// DATA FLOW:
// 1. Waits for upstream dependency readiness and clears orphaned fleet ports.
// 2. Spawns child processes in isolated process groups and pipes bounded output.
// 3. Evaluates exit crashes against circuit breaker thresholds and restarts with backoff.
// 4. Terminates active process groups in reverse dependency order on KillAll().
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
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"
)

// -----------------------------------------------------------------------------

// MaxLogLineBytes caps a single piped subprocess stdout/stderr line to bound memory.
const MaxLogLineBytes = 64 * 1024

var (
	activeCmds              []*exec.Cmd
	activeCmdsMu            sync.Mutex
	Services                []*Service
	OnCircuitBreakerTripped func(svc *Service, crashCount int, window time.Duration)
	shuttingDown            atomic.Bool
)

// -----------------------------------------------------------------------------

// LogInfo writes a formatted message with watchdog prefix to stdout/logger.
func LogInfo(svc, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if Logger != nil {
		Logger.Info("[%s] %s", svc, msg)
	} else {
		fmt.Printf("[%s] %s\n", svc, msg)
	}
}

// -----------------------------------------------------------------------------

// LogError writes a formatted error message with watchdog prefix to stderr/logger.
func LogError(svc, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if Logger != nil {
		Logger.Error("[%s] %s", svc, msg)
	} else {
		fmt.Fprintf(os.Stderr, "[%s] %s\n", svc, msg)
	}
}

// -----------------------------------------------------------------------------

// FindServiceByName retrieves a registered service pointer by name.
func FindServiceByName(name string) *Service {
	for _, s := range Services {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// -----------------------------------------------------------------------------

// RegisterCmd adds a command to the active list.
func RegisterCmd(cmd *exec.Cmd) {
	activeCmdsMu.Lock()
	defer activeCmdsMu.Unlock()
	activeCmds = append(activeCmds, cmd)
}

// -----------------------------------------------------------------------------

// UnregisterCmd removes a command from the active list.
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

// -----------------------------------------------------------------------------

// KillAll halts all supervisor restart loops and terminates supervised processes in
// reverse dependency tiers so leaf services flush shutdown logs before log-server exits.
func KillAll() {
	shuttingDown.Store(true)
	for _, svc := range Services {
		svc.Mu.Lock()
		svc.Paused = true
		svc.Mu.Unlock()
	}

	killed := make(map[*exec.Cmd]bool)
	for _, tier := range ShutdownTiers(Services) {
		var tierWg sync.WaitGroup
		for _, svc := range tier {
			cmd := svc.ActiveCmd.Swap(nil)
			svc.Mu.Lock()
			if cmd == nil {
				cmd = svc.Cmd
			}
			svc.Mu.Unlock()
			if cmd != nil && cmd.Process != nil && !killed[cmd] {
				killed[cmd] = true
				tierWg.Add(1)
				go func(c *exec.Cmd) {
					defer tierWg.Done()
					utils.KillProcessGroup(c)
				}(cmd)
			}
		}
		tierWg.Wait()
	}

	activeCmdsMu.Lock()
	cmds := make([]*exec.Cmd, len(activeCmds))
	copy(cmds, activeCmds)
	activeCmdsMu.Unlock()

	var wg sync.WaitGroup
	for _, cmd := range cmds {
		if cmd != nil && cmd.Process != nil && !killed[cmd] {
			wg.Add(1)
			go func(c *exec.Cmd) {
				defer wg.Done()
				utils.KillProcessGroup(c)
			}(cmd)
		}
	}
	wg.Wait()
}

// -----------------------------------------------------------------------------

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

// -----------------------------------------------------------------------------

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

// -----------------------------------------------------------------------------

// MonitorAndSupervise is the supervisor runner loop.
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
		if !waitForDependencies(svc) {
			return
		}

		svc.Mu.Lock()
		if svc.Paused {
			svc.Mu.Unlock()
			continue
		}
		svc.Mu.Unlock()

		if svc.Name == "nats-server" && handleNatsSupervision(svc) {
			continue
		}
		if svc.Name == "timescale-db" && handlePostgresSupervision(svc) {
			continue
		}
		if shuttingDown.Load() {
			return
		}

		// 2. Clear port just in case it is occupied by an orphaned instance
		clearServicePort(svc)

		// 3. Start and supervise the subprocess
		launchAndWait(svc, baseEnv)
	}
}

func waitForDependencies(svc *Service) bool {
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
				return false
			}
			svc.Mu.Lock()
			isPaused := svc.Paused
			svc.Mu.Unlock()
			if isPaused {
				break
			}

			if IsServiceReady(depSvc, 500*time.Millisecond) {
				if waited {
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
	return true
}

func handleNatsSupervision(svc *Service) bool {
	checkHost := svc.IP
	if checkHost == "" {
		checkHost = "127.0.0.1"
	}
	addr := net.JoinHostPort(checkHost, svc.Port)

	if IsPortListening(addr, 500*time.Millisecond) {
		LogInfo(svc.Name, "NATS server is already online on %s (managed externally or via Docker). Attached.", addr)
		svc.Mu.Lock()
		svc.Running = true
		svc.Cmd = nil
		svc.Mu.Unlock()

		for {
			if shuttingDown.Load() {
				return false
			}
			time.Sleep(3 * time.Second)
			if shuttingDown.Load() {
				return false
			}
			if !IsPortListening(addr, 1*time.Second) {
				LogError(svc.Name, "NATS server on %s is no longer reachable! Re-entering supervision...", addr)
				svc.Mu.Lock()
				svc.Running = false
				svc.Mu.Unlock()
				break
			}
		}
		return true
	}

	if svc.RunCmd == "" {
		LogError(svc.Name, "NATS server is not running on %s, and no native 'nats-server' binary was found in PATH on %s/%s.", addr, runtime.GOOS, runtime.GOARCH)
		if dockerPath, err := exec.LookPath("docker"); err == nil {
			LogInfo(svc.Name, "Attempting auto-recovery: starting NATS container via Docker...")
			startCmd := exec.Command(dockerPath, "start", "nats-server")
			if err := startCmd.Run(); err != nil {
				portMap := svc.Port + ":" + svc.Port
				dockerArgs := []string{"run", "-d", "--name", "nats-server", "-p", portMap}
				httpPort := ""
				if AppConfig != nil && AppConfig.Config != nil {
					if capMap, ok := AppConfig.LookupCapabilityMap("nats"); ok {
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
				return true
			}
		}

		LogError(svc.Name, "Please start NATS via Docker ('docker run -d --name nats-server -p 4222:4222 nats:alpine') or install nats-server. Retrying in 5s...")
		time.Sleep(5 * time.Second)
		return true
	}
	return false
}

func handlePostgresSupervision(svc *Service) bool {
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

		for {
			if shuttingDown.Load() {
				return false
			}
			time.Sleep(3 * time.Second)
			if shuttingDown.Load() {
				return false
			}
			if !IsPortListening(addr, 1*time.Second) {
				LogError(svc.Name, "TimescaleDB/Postgres on %s is no longer reachable! Re-entering supervision...", addr)
				svc.Mu.Lock()
				svc.Running = false
				svc.Mu.Unlock()
				break
			}
		}
		return true
	}
	time.Sleep(5 * time.Second)
	return true
}

func clearServicePort(svc *Service) {
	liveIP, livePort := svc.ResolveAddr()
	if livePort == "" {
		return
	}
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

func launchAndWait(svc *Service, baseEnv []string) {
	LogInfo(svc.Name, "Launching process...")
	cmd := exec.Command(svc.RunCmd, svc.RunArgs...)
	cmd.Dir = svc.Path
	cmd.Env = baseEnv

	utils.SetSysProcAttrGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		LogError(svc.Name, "Failed to create stdout pipe: %v", err)
		time.Sleep(5 * time.Second)
		return
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		LogError(svc.Name, "Failed to create stderr pipe: %v", err)
		time.Sleep(5 * time.Second)
		return
	}

	if err := cmd.Start(); err != nil {
		LogError(svc.Name, "Failed to start process: %v", err)
		time.Sleep(5 * time.Second)
		return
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
	CaptureLaunchSnapshotLocked(svc)
	svc.Mu.Unlock()

	LogInfo(svc.Name, "Process started with PID %d", cmd.Process.Pid)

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

	err = cmd.Wait()
	pipeWg.Wait()
	UnregisterCmd(cmd)
	svc.ActiveCmd.CompareAndSwap(cmd, nil)

	if shuttingDown.Load() {
		svc.Mu.Lock()
		if svc.Cmd == cmd {
			svc.Running = false
			svc.Cmd = nil
			ClearLaunchSnapshotLocked(svc)
		}
		svc.Mu.Unlock()
		return
	}

	evaluateCrashAndBackoff(svc, cmd, launchTime, err)
}

func evaluateCrashAndBackoff(svc *Service, cmd *exec.Cmd, launchTime time.Time, exitErr error) {
	svc.Mu.Lock()
	if svc.Cmd == cmd {
		svc.Running = false
		svc.Cmd = nil
		ClearLaunchSnapshotLocked(svc)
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
		return
	}

	if time.Since(launchTime) >= crashWindow {
		svc.ResetCrashLoopLocked()
	}

	now := time.Now()
	svc.CrashTimes = append(svc.CrashTimes, now)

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
			LogError(svc.Name, "🚨 CRASH LOOP DETECTED: Process exited (%v) - %d crashes in %v (threshold: %d)! Circuit breaker tripped to PAUSED (half-open recovery probe in %v).", exitErr, crashCount, crashWindow, maxCrashes, nextProbeDelay)
			if Logger != nil {
				Logger.Critical("Supervisor: Service '%s' tripped circuit breaker (%d crashes in %v). Half-open probe scheduled in %v.", svc.Name, crashCount, crashWindow, nextProbeDelay)
			}
			if OnCircuitBreakerTripped != nil {
				go OnCircuitBreakerTripped(svc, crashCount, crashWindow)
			}
		} else {
			LogError(svc.Name, "Half-open recovery probe failed (%v). Scheduling next probe in %v.", exitErr, nextProbeDelay)
		}
		return
	}

	LogError(svc.Name, "Process exited: %v (crash %d/%d in %v). Restarting in %v...", exitErr, crashCount, maxCrashes, crashWindow, expBackoffDelay)
	time.Sleep(expBackoffDelay)
}
