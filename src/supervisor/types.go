package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Core domain types, shared supervisor state, and ANSI terminal color definitions
// for watchdog-agent service orchestration.
//
// DATA FLOW:
// 1. Stores singleton Logger instance set during service bootstrap.
// 2. Models Service specifications including build/run commands, dependencies,
//    addresses, and runtime execution handles.
//
// KEY PARAMETERS:
// - Logger: Shared Logger instance for logging across supervisor subsystems.
// - Service: Thread-safe runtime specification for supervised processes.
// =============================================================================

import (
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_ifaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

var (
	Logger    unilog_ifaces.Logger
	AppConfig *toolbox_config.AppConfig
)

// -----------------------------------------------------------------------------

// ANSI Color codes for prefixed service logging
const (
	ColorRed          = "\033[1;31m" // Bold Red
	ColorWatchdog     = "\033[1;35m" // Bold Purple
	ColorLogServer    = "\033[1;36m" // Bold Cyan
	ColorConfigServer = "\033[1;32m" // Bold Green
	ColorNotifServer  = "\033[1;33m" // Bold Yellow
	ColorTeleRemote   = "\033[1;34m" // Bold Blue
	ColorRagEngine    = "\033[1;31m" // Bold Red
	ColorRagDashboard = "\033[1;95m" // Bold Light Purple
	ColorWebInterface = "\033[1;94m" // Bold Light Blue
	ColorSquadAgent   = "\033[1;92m" // Bold Light Green
	ColorReset        = "\033[0m"
)

// Service represents a managed service configuration.
type Service struct {
	Name                string
	CapName             string
	Path                string
	BuildCmd            string
	BuildArgs           []string
	RunCmd              string
	RunArgs             []string
	Deps                []string
	IP                  string
	Port                string
	LogColor            string
	Cmd                 *exec.Cmd
	ActiveCmd           atomic.Pointer[exec.Cmd]
	Running             bool
	Paused              bool          // when true, supervisor loop does not auto-restart process
	InCrashLoop         bool          // true if tripped by circuit breaker
	CrashTimes          []time.Time   // history of recent crash timestamps
	MaxCrashes          int           // crash threshold count (default 3)
	CrashWindow         time.Duration // window for crash counting (default 30s)
	RestartDelay        time.Duration // base delay before restarting (default 3s)
	MaxBackoff          time.Duration // upper bound for exponential & half-open backoff (default 60s)
	HalfOpenProbeAt     time.Time     // next scheduled automatic half-open recovery probe time
	HalfOpenAttempts    int           // consecutive failed half-open recovery probes
	HealthURL           string        // optional HTTP health endpoint replacing raw TCP port polling
	StartedAt           time.Time     // UTC timestamp of most recent process launch
	LaunchArtifactPath  string        // resolved executable or Python entrypoint tracked for rebuild drift
	LaunchArtifactMtime int64         // artifact modification time (UnixNano) captured at process start
	LaunchGitHead       string        // abbreviated Git HEAD SHA captured at process start
	Mu                  sync.Mutex
}

// ResetCrashLoopLocked resets circuit breaker crash history and half-open probe state.
// Caller must hold svc.Mu.
func (svc *Service) ResetCrashLoopLocked() {
	svc.InCrashLoop = false
	svc.CrashTimes = nil
	svc.HalfOpenProbeAt = time.Time{}
	svc.HalfOpenAttempts = 0
}

// ResolveAddr dynamically resolves the live IP and Port from AppConfig's atomic LiveConfig,
// falling back safely to the service's baseline IP and Port.
func (svc *Service) ResolveAddr() (string, string) {
	svc.Mu.Lock()
	baseIP, basePort := svc.IP, svc.Port
	svc.Mu.Unlock()

	if AppConfig != nil && svc.CapName != "" && svc.Name != "rag-dashboard" {
		ip, port := resolveServiceAddr(AppConfig, svc.CapName, baseIP, basePort)
		if ip != "" && port != "" {
			return ip, port
		}
	}
	return baseIP, basePort
}
