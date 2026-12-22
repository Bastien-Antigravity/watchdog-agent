package core

// =============================================================================
// ESSENTIAL PROCESS:
// Concrete implementation of interfaces.WatchdogController. Aggregates live
// process tree statuses, evaluates database/RAG connection liveness concurrently,
// and triggers graceful or forced child process group restarts.
//
// DATA FLOW:
// 1. Queries supervisor.Services and probes downstream database/RAG ports in parallel.
// 2. Returns unified models.WatchdogStatusInfo telemetry struct.
// 3. Receives service restart/pause/resume commands and updates supervisor state.
//
// KEY PARAMETERS:
// - postgresAddr: Target address used to verify PostgreSQL connectivity.
// - ragMcpAddr: Target address used to verify RAG Engine MCP connectivity.
// - version: Canonical service version passed from AppConfig.GetVersion().
// =============================================================================

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/interfaces"
	"github.com/Bastien-Antigravity/watchdog-agent/src/models"
	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"
	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"
)

// -----------------------------------------------------------------------------

// Re-export core contracts and models for convenience of external callers.
type WatchdogController = interfaces.WatchdogController
type WatchdogStatusInfo = models.WatchdogStatusInfo
type ServiceStatus = models.ServiceStatus

// Ensure Controller implements interfaces.WatchdogController.
var _ interfaces.WatchdogController = (*Controller)(nil)

// -----------------------------------------------------------------------------

// Controller implements interfaces.WatchdogController.
type Controller struct {
	startTime    time.Time
	postgresAddr string
	ragMcpAddr   string
	version      string
}

// -----------------------------------------------------------------------------

// NewController creates a new Controller instance.
func NewController(postgresAddr, ragMcpAddr string, version ...string) *Controller {
	ver := ""
	if len(version) > 0 {
		ver = version[0]
	}
	return &Controller{
		startTime:    time.Now(),
		postgresAddr: postgresAddr,
		ragMcpAddr:   ragMcpAddr,
		version:      ver,
	}
}

// -----------------------------------------------------------------------------

// GetStatus retrieves the status metadata of all supervised services.
func (c *Controller) GetStatus(ctx context.Context) (models.WatchdogStatusInfo, error) {
	statuses := make([]models.ServiceStatus, 0, len(supervisor.Services)+1)
	for _, svc := range supervisor.Services {
		svc.Mu.Lock()
		pid := 0
		if svc.Running && svc.Cmd != nil && svc.Cmd.Process != nil {
			pid = svc.Cmd.Process.Pid
		}
		running := svc.Running
		paused := svc.Paused
		inCrashLoop := svc.InCrashLoop
		crashCount := len(svc.CrashTimes)
		deps := svc.Deps
		svcName := svc.Name
		svcPath := svc.Path
		startedAt := svc.StartedAt
		launchArtifactPath := svc.LaunchArtifactPath
		launchArtifactMtime := svc.LaunchArtifactMtime
		launchGitHead := svc.LaunchGitHead
		svc.Mu.Unlock()

		var startedAtStr string
		if !startedAt.IsZero() {
			startedAtStr = startedAt.UTC().Format(time.RFC3339)
		}

		gitHead := launchGitHead
		staleCode := false
		staleReason := ""
		if running {
			var currentHead string
			staleCode, currentHead, staleReason = supervisor.DetectServiceDrift(
				svcPath,
				launchArtifactPath,
				launchArtifactMtime,
				launchGitHead,
			)
			if currentHead != "" {
				gitHead = currentHead
			}
		}

		statuses = append(statuses, models.ServiceStatus{
			Name:        svcName,
			Running:     running,
			Paused:      paused,
			InCrashLoop: inCrashLoop,
			CrashCount:  crashCount,
			PID:         pid,
			Deps:        deps,
			StartedAt:   startedAtStr,
			GitHead:     gitHead,
			StaleCode:   staleCode,
			StaleReason: staleReason,
		})
	}

	var pgConnected, mcpConnected bool
	var probeWg sync.WaitGroup
	probeWg.Add(2)
	go func() {
		defer probeWg.Done()
		if c.postgresAddr != "" {
			pgConnected = supervisor.IsPortListening(c.postgresAddr, 500*time.Millisecond)
		}
	}()
	go func() {
		defer probeWg.Done()
		if c.ragMcpAddr != "" {
			mcpConnected = supervisor.IsPortListening(c.ragMcpAddr, 500*time.Millisecond)
		}
	}()
	probeWg.Wait()

	statuses = append(statuses, models.ServiceStatus{
		Name:        "rag-mcp",
		Running:     mcpConnected,
		Paused:      false,
		InCrashLoop: false,
		PID:         0,
		Deps:        []string{},
	})

	now := time.Now().UTC()
	return models.WatchdogStatusInfo{
		Healthy:           true,
		Status:            "Running",
		Version:           c.version,
		Timestamp:         now.Unix(),
		TimestampUTC:      now.Format(time.RFC3339),
		UptimeSeconds:     int64(time.Since(c.startTime).Seconds()),
		Services:          statuses,
		PostgresConnected: pgConnected,
		PostgresAddr:      c.postgresAddr,
		RAGMCPConnected:   mcpConnected,
		RAGMCPAddr:        c.ragMcpAddr,
	}, nil
}

// -----------------------------------------------------------------------------

// RestartService clears pause/crash-loop flags and terminates any active process group so it restarts cleanly.
func (c *Controller) RestartService(ctx context.Context, name string) error {
	targetName := name
	if name == "rag-mcp" {
		targetName = "rag-engine"
	}

	svc := supervisor.FindServiceByName(targetName)
	if svc == nil {
		return fmt.Errorf("service not found: %s", name)
	}

	svc.Mu.Lock()
	svc.Paused = false
	svc.ResetCrashLoopLocked()
	activeCmd := svc.ActiveCmd.Swap(nil)
	if activeCmd == nil && svc.Running && svc.Cmd != nil {
		activeCmd = svc.Cmd
	}
	svc.Mu.Unlock()

	if activeCmd != nil && activeCmd.Process != nil {
		supervisor.LogInfo("watchdog", "Request to restart service '%s' (terminating process group PID %d)...", svc.Name, activeCmd.Process.Pid)
		utils.KillProcessGroup(activeCmd)
	} else {
		supervisor.LogInfo("watchdog", "Request to restart service '%s' (cleared pause/crash-loop state; supervisor will relaunch).", svc.Name)
	}

	return nil
}

// -----------------------------------------------------------------------------

// RestartAll unpauses and restarts all managed services in parallel.
func (c *Controller) RestartAll(ctx context.Context) error {
	supervisor.LogInfo("watchdog", "Request to restart all managed services...")
	supervisor.RestartAllServices()
	return nil
}

// -----------------------------------------------------------------------------

// PauseService suspends auto-restart supervision for a service and terminates any running process.
func (c *Controller) PauseService(ctx context.Context, name string) error {
	targetName := name
	if name == "rag-mcp" {
		targetName = "rag-engine"
	}

	svc := supervisor.FindServiceByName(targetName)
	if svc == nil {
		return fmt.Errorf("service not found: %s", name)
	}

	svc.Mu.Lock()
	svc.Paused = true
	svc.ResetCrashLoopLocked()
	supervisor.LogInfo("watchdog", "Supervision for service '%s' paused by operator.", svc.Name)
	activeCmd := svc.ActiveCmd.Swap(nil)
	if activeCmd == nil && svc.Running && svc.Cmd != nil {
		activeCmd = svc.Cmd
	}
	svc.Mu.Unlock()

	if activeCmd != nil && activeCmd.Process != nil {
		supervisor.LogInfo("watchdog", "Terminating active process group for paused service '%s' (PID %d)...", svc.Name, activeCmd.Process.Pid)
		utils.KillProcessGroup(activeCmd)
	}

	return nil
}

// -----------------------------------------------------------------------------

// ResumeService re-enables supervision for a service, clears crash history, and allows supervisor to relaunch.
func (c *Controller) ResumeService(ctx context.Context, name string) error {
	targetName := name
	if name == "rag-mcp" {
		targetName = "rag-engine"
	}

	svc := supervisor.FindServiceByName(targetName)
	if svc == nil {
		return fmt.Errorf("service not found: %s", name)
	}

	svc.Mu.Lock()
	defer svc.Mu.Unlock()

	svc.Paused = false
	svc.ResetCrashLoopLocked()
	supervisor.LogInfo("watchdog", "Supervision for service '%s' resumed by operator.", svc.Name)

	return nil
}
