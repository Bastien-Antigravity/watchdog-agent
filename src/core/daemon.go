package core

// =============================================================================
// ESSENTIAL PROCESS:
// Orchestrates watchdog-agent subsystem initialization: single-instance locking,
// child process supervision launch, NATS control-plane setup, REST/OpenMFE
// lifecycle registration, and autonomous fleet error log shipper startup.
//
// DATA FLOW:
// 1. Resolves local IPs, acquires single-instance file lock, and launches supervised DAG.
// 2. Initializes shared NATS BusClient for heartbeats and shipper incident forwarding.
// 3. Instantiates Controller, starts REST/OpenMFE server, and attaches Telegram menus.
// 4. Starts LogShipper and wires all shutdown hooks into LifecycleManager.
//
// KEY PARAMETERS:
// - cfg: Validated ecosystem AppConfig.
// - opts: Resolved RuntimeOptions governing enabled subsystems.
// =============================================================================

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/interfaces"
	"github.com/Bastien-Antigravity/watchdog-agent/src/messaging"
	"github.com/Bastien-Antigravity/watchdog-agent/src/models"
	"github.com/Bastien-Antigravity/watchdog-agent/src/rest"
	"github.com/Bastien-Antigravity/watchdog-agent/src/shipper"
	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"
	"github.com/Bastien-Antigravity/watchdog-agent/src/telegram"
	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_spec "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/spec"
	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

// RunDaemon wires and executes all configured watchdog-agent subsystems until shutdown.
func RunDaemon(cfg *toolbox_config.AppConfig, appLogger unilog_interfaces.Logger, opts models.RuntimeOptions, rootDir string) {
	supervisor.Logger = appLogger
	version := cfg.GetVersion()
	appLogger.Info("Starting Bastien-Antigravity Watchdog Agent v%s (Profile: %s, Mode: %s)...", version, opts.Profile, opts.Mode)
	appLogger.Info("Active Capabilities -> Supervise: %t, Shipper: %t, REST/Dashboard: %t", opts.Supervise, opts.Shipper, opts.REST)
	appLogger.Info("Resolved workspace root: %s", rootDir)

	cfg.OnLiveConfUpdate(func(_ map[string]interface{}) {
		toolbox_wiretap.ConfigureFromConfig("watchdog-agent", cfg)
		appLogger.Info("Watchdog Agent live configuration hot-reload applied (profile: %s)", cfg.Profile)
	})

	localIPs, err := utils.GetLocalIPs()
	if err != nil {
		appLogger.Critical("Failed to detect local IPs: %v", err)
		os.Exit(1)
	}

	lockDir := rootDir
	if opts.IsDocker || !opts.Supervise {
		lockDir = os.TempDir()
	}
	lockPath := filepath.Join(lockDir, ".watchdog-agent.lock")
	lockFile, err := utils.AcquireLock(lockPath)
	if err != nil {
		appLogger.Critical("Another instance of watchdog-agent is already running (failed to acquire lock %s). Exiting.", lockPath)
		os.Exit(1)
	}
	defer lockFile.Close()

	if opts.Supervise {
		startSupervision(cfg, appLogger, opts, rootDir, localIPs)
	} else {
		appLogger.Info("Child process supervision disabled (process lifecycle managed by Docker or external orchestrator).")
	}

	lm := toolbox_lifecycle.NewManagerWithLogger(appLogger)

	brainID := shipper.ResolveBrainID(cfg)
	var incidentNotifier interfaces.IncidentPublisher
	if opts.REST || opts.Shipper {
		busClient, busErr := messaging.NewBusClient(cfg, appLogger)
		if busErr != nil {
			appLogger.Warning("NATS Control Plane unavailable (%v); continuing offline", busErr)
		} else {
			go busClient.Start(context.Background(), opts.REST)
			lm.Register("StopNATSControlPlane", busClient.Stop)
			if opts.Shipper {
				incidentNotifier = shipper.NewNatsIncidentPublisher(busClient.Publish, busClient.SubjectPrefix(), brainID)
			}
		}
	}

	if opts.REST {
		startRESTSubsystem(cfg, appLogger, lm, version)
	}

	if opts.Shipper {
		startShipperSubsystem(cfg, appLogger, lm, opts, rootDir, brainID, incidentNotifier)
	} else {
		appLogger.Info("Autonomous Fleet Error Log Shipper disabled.")
	}

	if opts.Supervise {
		lm.Register("StopServices", func() error {
			appLogger.Info("Shutdown signal received. Terminating all managed processes...")
			supervisor.KillAll()
			return nil
		})
	}

	lm.Wait(context.Background())
}

// -----------------------------------------------------------------------------

func startSupervision(cfg *toolbox_config.AppConfig, appLogger unilog_interfaces.Logger, opts models.RuntimeOptions, rootDir string, localIPs map[string]bool) {
	defaultHost := os.Getenv("HOST_IP")
	if defaultHost == "" {
		defaultHost = cfg.Common.PublicIP
	}
	if defaultHost == "" {
		appLogger.Critical("Failed to resolve default host IP from AppConfig Common.PublicIP or HOST_IP")
		os.Exit(1)
	}

	supervisor.RegisterServices(rootDir, defaultHost, cfg)
	if err := supervisor.ValidateRegistry(); err != nil {
		appLogger.Critical("Ecosystem registry validation failed: %v", err)
		os.Exit(1)
	}

	var baseEnv []string
	for _, envVar := range os.Environ() {
		if !strings.HasPrefix(envVar, "LOGGER_PROFILE=") {
			baseEnv = append(baseEnv, envVar)
		}
	}

	for _, svc := range supervisor.Services {
		needsBuild := opts.Build
		if !needsBuild && svc.BuildCmd != "" && utils.IsLocal(svc.IP, localIPs) {
			fields := strings.Fields(svc.RunCmd)
			if len(fields) > 0 {
				binPath := fields[0]
				if !filepath.IsAbs(binPath) {
					binPath = filepath.Join(svc.WorkDir, binPath)
				}
				if _, statErr := os.Stat(binPath); os.IsNotExist(statErr) {
					appLogger.Warning("Binary missing for service '%s' (%s). Triggering automatic rebuild...", svc.Name, binPath)
					needsBuild = true
				}
			}
		}
		if needsBuild {
			if err := supervisor.BuildService(svc); err != nil {
				appLogger.Critical("Build failed for '%s': %v", svc.Name, err)
				os.Exit(1)
			}
		}
	}

	for _, svc := range supervisor.Services {
		if utils.IsLocal(svc.IP, localIPs) {
			svcEnv := make([]string, len(baseEnv))
			copy(svcEnv, baseEnv)
			go supervisor.MonitorAndSupervise(svc, svcEnv, localIPs)
		} else {
			appLogger.Info("Skipping non-local service '%s' assigned to node %s", svc.Name, svc.IP)
		}
	}
}

// -----------------------------------------------------------------------------

func startRESTSubsystem(cfg *toolbox_config.AppConfig, appLogger unilog_interfaces.Logger, lm *toolbox_lifecycle.Manager, version string) {
	postgresAddr, _ := cfg.GetListenAddr("timescale_db")

	ragMcpAddr := ""
	var ragCap struct {
		MCP struct {
			IP   string `json:"ip"`
			Port string `json:"port"`
		} `json:"mcp"`
	}
	if err := cfg.GetCapability("rag_engine", &ragCap); err == nil {
		if ragCap.MCP.IP != "" && ragCap.MCP.Port != "" {
			ragMcpAddr = net.JoinHostPort(ragCap.MCP.IP, ragCap.MCP.Port)
		}
	}

	ctrl := NewController(postgresAddr, ragMcpAddr, version)

	restAddr, err := cfg.GetRESTAddr("watchdog_agent")
	if err == nil && restAddr != "" {
		_, portStr, splitErr := net.SplitHostPort(restAddr)
		if splitErr == nil {
			var restPort int
			if _, scanErr := fmt.Sscanf(portStr, "%d", &restPort); scanErr == nil {
				restHandler := rest.NewRESTHandler(ctrl, appLogger)
				restHandler.SetAppConfig(cfg)
				restServer := &http.Server{
					Addr:         restAddr,
					Handler:      restHandler.Handler(),
					ReadTimeout:  5 * time.Second,
					WriteTimeout: 10 * time.Second,
				}
				go func() {
					appLogger.Info("Starting REST management server on %s", restAddr)
					if sErr := restServer.ListenAndServe(); sErr != nil && sErr != http.ErrServerClosed {
						appLogger.Error("REST server failed to start: %v", sErr)
					}
				}()
				lm.Register("WatchdogRESTServer", func() error {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					return restServer.Shutdown(ctx)
				})

				mfeURL := BuildMFEURL(cfg, restAddr)
				_ = toolbox_spec.PublishWithLifecycle(cfg, appLogger, lm, "watchdog_agent", toolbox_spec.ServiceSpec{
					Name:        "Watchdog Agent",
					Tag:         "watchdog-agent-mfe",
					URL:         mfeURL,
					NavTitle:    "Watchdog Agent",
					Layer:       "L1",
					Category:    "Base Fleet",
					Priority:    10,
					Icon:        "fa-shield",
					Description: "Local node supervisor, process orchestrator, health monitor, and configuration symlink healer.",
					Protocol:    "HTTP/1.1 REST",
					Framing:     fmt.Sprintf("Port %d REST", restPort),
					DocLink:     "obsidian-brain/06-Microservices/Watchdog-Agent-Hub.md",
					Contracts:   rest.BuildExchangeContracts(cfg, nil),
				})
			}
		}
	}

	telegram.SetupTelegram(cfg, ctrl, appLogger, lm)
}

// -----------------------------------------------------------------------------

func startShipperSubsystem(
	cfg *toolbox_config.AppConfig,
	appLogger unilog_interfaces.Logger,
	lm *toolbox_lifecycle.Manager,
	opts models.RuntimeOptions,
	rootDir string,
	brainID string,
	incidentNotifier interfaces.IncidentPublisher,
) {
	dbCfg, dbErr := shipper.ResolveDBConfigWithAppConfig(cfg)
	if dbErr != nil {
		appLogger.Critical("Failed to validate shipper database config at startup: %v", dbErr)
		os.Exit(1)
	}

	checkpointPath := os.Getenv("SHIPPER_CHECKPOINT_PATH")
	if checkpointPath == "" {
		if opts.IsDocker {
			checkpointPath = "/watchdog-agent/state/.shipper_offsets.json"
		} else {
			checkpointPath = filepath.Join(rootDir, ".shipper_offsets.json")
		}
	}

	shipperCfg := shipper.Config{
		RootDir:        rootDir,
		ScanDir:        os.Getenv("LOG_SCAN_DIRS"),
		CheckpointPath: checkpointPath,
		PollInterval:   1 * time.Second,
		MaxBatchSize:   500,
		BrainID:        brainID,
		DBConfig:       dbCfg,
		Notifier:       incidentNotifier,
		Logger:         appLogger,
	}
	logShipper, err := shipper.NewLogShipper(shipperCfg)
	if err != nil {
		appLogger.Critical("Failed to initialize LogShipper: %v", err)
		os.Exit(1)
	}
	appLogger.Info("Autonomous Fleet Error Log Shipper initialized (Brain: '%s', DB: '%s:%d/%s', ScanDir: '%s', Checkpoint: '%s')",
		brainID, dbCfg.Host, dbCfg.Port, dbCfg.DBName, logShipper.ScanDir(), checkpointPath)
	logShipper.Start(context.Background())
	lm.Register("StopLogShipper", logShipper.Stop)
}

// -----------------------------------------------------------------------------

// BuildMFEURL resolves the browser-reachable OpenMFE script URL for watchdog-agent.
func BuildMFEURL(cfg *toolbox_config.AppConfig, restAddr string) string {
	return toolbox_spec.ResolveMFEURL(cfg, fmt.Sprintf("http://%s/static/mfe.js", restAddr))
}
