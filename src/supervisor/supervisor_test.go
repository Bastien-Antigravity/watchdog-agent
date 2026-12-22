package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Unit tests for watchdog-agent supervisor hardening: capped exponential restart
// backoff, half-open crash-loop recovery, bounded PipeOutput line framing,
// HTTP readiness checks, and manual pause isolation.
//
// DATA FLOW:
// 1. Verifies ComputeRestartBackoff and ComputeHalfOpenDelay progression and caps.
// 2. Feeds oversized single lines into pipeOutputToWriter to prove truncation bounds.
// 3. Tests IsServiceReady HTTP 200 vs 503 readiness routing.
// 4. Launches temporary shell scripts in MonitorAndSupervise to test crash-loop ->
//    half-open self-recovery and manual Pause isolation.
//
// KEY PARAMETERS:
// - None (Standalone Zone 1 test suite).
// =============================================================================

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"
)

// -----------------------------------------------------------------------------

func TestComputeRestartBackoff_And_HalfOpenDelay(t *testing.T) {
	base := 1 * time.Second
	maxB := 10 * time.Second

	if got := ComputeRestartBackoff(base, maxB, 1); got != 1*time.Second {
		t.Fatalf("crash 1: expected 1s, got %v", got)
	}
	if got := ComputeRestartBackoff(base, maxB, 2); got != 2*time.Second {
		t.Fatalf("crash 2: expected 2s, got %v", got)
	}
	if got := ComputeRestartBackoff(base, maxB, 3); got != 4*time.Second {
		t.Fatalf("crash 3: expected 4s, got %v", got)
	}
	if got := ComputeRestartBackoff(base, maxB, 5); got != maxB {
		t.Fatalf("crash 5: expected capped %v, got %v", maxB, got)
	}

	if got := ComputeHalfOpenDelay(1*time.Second, 20*time.Second, 0); got != 4*time.Second {
		t.Fatalf("half-open attempt 0: expected 4s, got %v", got)
	}
	if got := ComputeHalfOpenDelay(1*time.Second, 20*time.Second, 1); got != 8*time.Second {
		t.Fatalf("half-open attempt 1: expected 8s, got %v", got)
	}
	if got := ComputeHalfOpenDelay(1*time.Second, 20*time.Second, 4); got != 20*time.Second {
		t.Fatalf("half-open attempt 4: expected capped 20s, got %v", got)
	}
}

// -----------------------------------------------------------------------------

func TestPipeOutput_BoundsOversizedSingleLine(t *testing.T) {
	oversized := strings.Repeat("A", 500)
	input := oversized + "\nnormal-line\n"

	var out bytes.Buffer
	pipeOutputToWriter(&out, "demo", "", strings.NewReader(input), 64)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 bounded output lines, got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "...[truncated]") {
		t.Fatalf("expected truncated marker on oversized first line, got %q", lines[0])
	}
	if len(lines[0]) >= 120 {
		t.Fatalf("expected first line capped near 64 bytes, got len=%d", len(lines[0]))
	}
	if !strings.Contains(lines[1], "[demo]") || !strings.Contains(lines[1], "normal-line") {
		t.Fatalf("expected second normal line intact after truncation, got %q", lines[1])
	}
}

// -----------------------------------------------------------------------------

func TestIsServiceReady_HTTPHealthCheck(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"healthy":true}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"healthy":false}`))
	}))
	defer srv.Close()

	svc := &Service{
		Name:      "config-server",
		HealthURL: srv.URL + "/api/v1/status",
	}

	if !IsServiceReady(svc, 500*time.Millisecond) {
		t.Fatal("expected HTTP 200 health endpoint to report service ready")
	}

	healthy.Store(false)
	if IsServiceReady(svc, 500*time.Millisecond) {
		t.Fatal("expected HTTP 503 health endpoint to report service not ready")
	}

	// Dual readiness: if primary TCP port is configured but NOT listening yet, HTTP 200 alone must NOT mark ready
	healthy.Store(true)
	svcWithClosedTCP := &Service{
		Name:      "config-server",
		IP:        "127.0.0.1",
		Port:      "65534",
		HealthURL: srv.URL + "/api/v1/status",
	}
	if IsServiceReady(svcWithClosedTCP, 100*time.Millisecond) {
		t.Fatal("expected service with closed primary TCP port to report NOT ready even if REST HealthURL returns 200")
	}
}

// -----------------------------------------------------------------------------

func TestShutdownTiers_ReverseTopologicalOrder(t *testing.T) {
	svcs := []*Service{
		{Name: "log-server", Deps: nil},
		{Name: "nats-server", Deps: nil},
		{Name: "timescale-db", Deps: nil},
		{Name: "config-server", Deps: []string{"log-server"}},
		{Name: "tele-remote", Deps: []string{"log-server", "config-server"}},
		{Name: "squad-agent", Deps: []string{"log-server", "config-server", "nats-server", "timescale-db"}},
		{Name: "notif-server", Deps: []string{"log-server", "config-server", "tele-remote"}},
	}

	tiers := ShutdownTiers(svcs)
	if len(tiers) != 4 {
		t.Fatalf("expected 4 reverse shutdown tiers, got %d", len(tiers))
	}
	if len(tiers[0]) != 1 || tiers[0][0].Name != "notif-server" {
		t.Fatalf("expected leaf tier[0] to be [notif-server], got %+v", tiers[0])
	}
	if len(tiers[2]) != 1 || tiers[2][0].Name != "config-server" {
		t.Fatalf("expected tier[2] to be [config-server], got %+v", tiers[2])
	}
	rootNames := make(map[string]bool)
	for _, s := range tiers[3] {
		rootNames[s.Name] = true
	}
	if !rootNames["log-server"] || !rootNames["nats-server"] || !rootNames["timescale-db"] {
		t.Fatalf("expected root tier[3] to contain log-server, nats-server, timescale-db; got %v", rootNames)
	}
}

// -----------------------------------------------------------------------------

func TestMonitorAndSupervise_HalfOpenSelfRecoveryAndManualPauseIsolation(t *testing.T) {
	oldServices := Services
	shuttingDown.Store(false)
	t.Cleanup(func() {
		shuttingDown.Store(false)
		Services = oldServices
		OnCircuitBreakerTripped = nil
	})

	tmpDir := t.TempDir()
	healFlag := filepath.Join(tmpDir, "healthy.flag")
	aliveFlag := filepath.Join(tmpDir, "recovered_alive.flag")
	scriptPath := filepath.Join(tmpDir, "flaky.sh")

	script := "#!/bin/sh\n" +
		"if [ -f \"" + healFlag + "\" ]; then\n" +
		"  touch \"" + aliveFlag + "\"\n" +
		"  sleep 5\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write test script: %v", err)
	}

	var cbTrips atomic.Int32
	OnCircuitBreakerTripped = func(s *Service, crashCount int, window time.Duration) {
		cbTrips.Add(1)
	}

	svc := &Service{
		Name:         "halfopen-test-svc",
		Path:         tmpDir,
		RunCmd:       "/bin/sh",
		RunArgs:      []string{scriptPath},
		MaxCrashes:   2,
		CrashWindow:  2 * time.Second,
		RestartDelay: 20 * time.Millisecond,
		MaxBackoff:   120 * time.Millisecond,
	}
	Services = []*Service{svc}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		MonitorAndSupervise(svc, os.Environ(), nil)
	}()

	// 1. Wait for circuit breaker to trip into CrashLoopBackoff (Paused=true, InCrashLoop=true, HalfOpenProbeAt set)
	deadline := time.Now().Add(3 * time.Second)
	trippedObserved := false
	for time.Now().Before(deadline) {
		svc.Mu.Lock()
		inLoop := svc.InCrashLoop && svc.Paused && !svc.HalfOpenProbeAt.IsZero()
		svc.Mu.Unlock()
		if inLoop {
			trippedObserved = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !trippedObserved {
		shuttingDown.Store(true)
		wg.Wait()
		t.Fatal("expected service to enter InCrashLoop with scheduled HalfOpenProbeAt")
	}

	// 2. Fix underlying condition and verify half-open recovery probe launches and keeps running
	if err := os.WriteFile(healFlag, []byte("ok"), 0o644); err != nil {
		t.Fatalf("failed to create healFlag: %v", err)
	}

	recDeadline := time.Now().Add(3 * time.Second)
	recovered := false
	for time.Now().Before(recDeadline) {
		if _, err := os.Stat(aliveFlag); err == nil {
			svc.Mu.Lock()
			isRunning := svc.Running && !svc.Paused
			svc.Mu.Unlock()
			if isRunning {
				recovered = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !recovered {
		shuttingDown.Store(true)
		if cmd := svc.ActiveCmd.Swap(nil); cmd != nil && cmd.Process != nil {
			utils.KillProcessGroup(cmd)
		}
		wg.Wait()
		t.Fatal("expected half-open probe to automatically recover service once healthy")
	}

	// 3. Manual Pause must clear HalfOpen state and NEVER auto-resume
	svc.Mu.Lock()
	svc.Paused = true
	svc.ResetCrashLoopLocked()
	activeCmd := svc.ActiveCmd.Swap(nil)
	svc.Mu.Unlock()
	if activeCmd != nil && activeCmd.Process != nil {
		utils.KillProcessGroup(activeCmd)
	}

	time.Sleep(300 * time.Millisecond)
	svc.Mu.Lock()
	stillPaused := svc.Paused && !svc.Running && !svc.InCrashLoop
	svc.Mu.Unlock()
	if !stillPaused {
		shuttingDown.Store(true)
		wg.Wait()
		t.Fatal("expected manually paused service to stay stopped and isolated from half-open probes")
	}

	shuttingDown.Store(true)
	if cmd := svc.ActiveCmd.Swap(nil); cmd != nil && cmd.Process != nil {
		utils.KillProcessGroup(cmd)
	}
	wg.Wait()

	if cbTrips.Load() != 1 {
		t.Fatalf("expected OnCircuitBreakerTripped to fire once on initial trip, got %d", cbTrips.Load())
	}
}

// -----------------------------------------------------------------------------

func TestDetectServiceDrift_BinaryMtimeAndGitHead(t *testing.T) {
	// 1. Standard .git directory + compiled binary drift
	repoDir := t.TempDir()
	binDir := filepath.Join(repoDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	binPath := filepath.Join(binDir, "demo-service")
	if err := os.WriteFile(binPath, []byte("v1"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	refsDir := filepath.Join(repoDir, ".git", "refs", "heads")
	if err := os.MkdirAll(refsDir, 0o755); err != nil {
		t.Fatalf("mkdir git refs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs/heads/develop\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	shaV1 := "1111111111112222222222223333333333334444"
	if err := os.WriteFile(filepath.Join(refsDir, "develop"), []byte(shaV1+"\n"), 0o644); err != nil {
		t.Fatalf("write develop ref: %v", err)
	}

	svc := &Service{
		Name:   "demo-service",
		Path:   repoDir,
		RunCmd: "./bin/demo-service",
	}
	CaptureLaunchSnapshotLocked(svc)

	if svc.LaunchArtifactPath != binPath {
		t.Fatalf("expected resolved artifact %q, got %q", binPath, svc.LaunchArtifactPath)
	}
	if svc.LaunchGitHead != "111111111111" {
		t.Fatalf("expected launch git head 111111111111, got %q", svc.LaunchGitHead)
	}

	stale, head, reason := DetectServiceDrift(svc.Path, svc.LaunchArtifactPath, svc.LaunchArtifactMtime, svc.LaunchGitHead)
	if stale || head != "111111111111" || reason != "" {
		t.Fatalf("expected clean state, got stale=%v head=%q reason=%q", stale, head, reason)
	}

	// Simulate binary rebuild (forward mtime bump)
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(binPath, future, future); err != nil {
		t.Fatalf("chtimes binary: %v", err)
	}
	stale, _, reason = DetectServiceDrift(svc.Path, svc.LaunchArtifactPath, svc.LaunchArtifactMtime, svc.LaunchGitHead)
	if !stale || !strings.Contains(reason, "rebuilt") {
		t.Fatalf("expected binary rebuild drift, got stale=%v reason=%q", stale, reason)
	}

	// Simulate git HEAD advancing on develop
	shaV2 := "aaaaaaaaaaaabbbbbbbbbbbbccccccccccccdddd"
	if err := os.WriteFile(filepath.Join(refsDir, "develop"), []byte(shaV2+"\n"), 0o644); err != nil {
		t.Fatalf("update develop ref: %v", err)
	}
	stale, head, reason = DetectServiceDrift(svc.Path, svc.LaunchArtifactPath, svc.LaunchArtifactMtime, svc.LaunchGitHead)
	if !stale || head != "aaaaaaaaaaaa" || !strings.Contains(reason, "111111111111 -> aaaaaaaaaaaa") {
		t.Fatalf("expected combined git+binary drift, got stale=%v head=%q reason=%q", stale, head, reason)
	}

	// 2. Submodule .git pointer file (gitdir: ...) + Python venv entrypoint
	parentDir := t.TempDir()
	subRepo := filepath.Join(parentDir, "09-RAG-Engine")
	subGitStore := filepath.Join(parentDir, "modules", "09-RAG-Engine")
	if err := os.MkdirAll(filepath.Join(subGitStore, "refs", "heads"), 0o755); err != nil {
		t.Fatalf("mkdir submodule gitdir: %v", err)
	}
	if err := os.MkdirAll(subRepo, 0o755); err != nil {
		t.Fatalf("mkdir subRepo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subRepo, ".git"), []byte("gitdir: ../modules/09-RAG-Engine\n"), 0o644); err != nil {
		t.Fatalf("write submodule .git pointer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subGitStore, "HEAD"), []byte("ref: refs/heads/develop\n"), 0o644); err != nil {
		t.Fatalf("write submodule HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subGitStore, "refs", "heads", "develop"), []byte(shaV1+"\n"), 0o644); err != nil {
		t.Fatalf("write submodule ref: %v", err)
	}
	pyMain := filepath.Join(subRepo, "main.py")
	if err := os.WriteFile(pyMain, []byte("print('v1')\n"), 0o644); err != nil {
		t.Fatalf("write main.py: %v", err)
	}

	pySvc := &Service{
		Name:    "rag-engine",
		Path:    subRepo,
		RunCmd:  ".venv/bin/python",
		RunArgs: []string{"-u", "main.py"},
	}
	CaptureLaunchSnapshotLocked(pySvc)
	if pySvc.LaunchArtifactPath != pyMain {
		t.Fatalf("expected python entrypoint %q, got %q", pyMain, pySvc.LaunchArtifactPath)
	}
	if pySvc.LaunchGitHead != "111111111111" {
		t.Fatalf("expected submodule launch head 111111111111, got %q", pySvc.LaunchGitHead)
	}

	if err := os.WriteFile(filepath.Join(subGitStore, "refs", "heads", "develop"), []byte(shaV2+"\n"), 0o644); err != nil {
		t.Fatalf("update submodule ref: %v", err)
	}
	stale, head, reason = DetectServiceDrift(pySvc.Path, pySvc.LaunchArtifactPath, pySvc.LaunchArtifactMtime, pySvc.LaunchGitHead)
	if !stale || head != "aaaaaaaaaaaa" || !strings.Contains(reason, "git HEAD moved") {
		t.Fatalf("expected submodule git HEAD drift, got stale=%v head=%q reason=%q", stale, head, reason)
	}
}
