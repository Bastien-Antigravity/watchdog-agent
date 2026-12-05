package main

// cli:allow-print

// =============================================================================
// ESSENTIAL PROCESS:
// Bastien-Antigravity Watchdog Agent main entry point. Parses CLI operational
// flags, heals configuration symlinks, initializes Unified Ecosystem Bootstrapper,
// and delegates daemon execution to core.RunDaemon.
//
// DATA FLOW:
// 1. Parses runtime flags and resolves RuntimeOptions.
// 2. Resolves workspace root and heals standalone.yaml symlinks before AppConfig load.
// 3. Bootstraps AppConfig and UniLog via microservice-toolbox.
// 4. Hands off lifecycle, supervision, NATS, REST, and shipper orchestration to core.RunDaemon.
//
// KEY PARAMETERS:
// - profile: Configuration profile to load (default: standalone).
// - build: Boolean flag to trigger compilation of out-of-date binaries on startup.
// =============================================================================

import (
	"flag"
	"fmt"
	"os"

	watchdog_config "github.com/Bastien-Antigravity/watchdog-agent/src/config"
	"github.com/Bastien-Antigravity/watchdog-agent/src/core"
	"github.com/Bastien-Antigravity/watchdog-agent/src/utils"

	toolbox_bootstrap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/bootstrap"
)

// -----------------------------------------------------------------------------

func main() {
	profileFlag := flag.String("profile", "standalone", "Configuration profile to load (e.g. standalone, production)")
	buildFlag := flag.Bool("build", true, "Automatically build binaries on startup")
	modeFlag := flag.String("mode", "", "Operational mode: 'all' (default), 'supervisor', 'shipper', 'telemetry'")
	superviseFlag := flag.Bool("supervise", true, "Enable process supervision and auto-restart (default false in Docker)")
	shipperFlag := flag.Bool("shipper", true, "Enable autonomous error log shipper")
	restFlag := flag.Bool("rest", true, "Enable HTTP REST API and OpenMFE dashboard")
	flag.Parse()

	opts := watchdog_config.ResolveRuntimeOptions(
		*modeFlag,
		*superviseFlag,
		*shipperFlag,
		*restFlag,
		*buildFlag,
		*profileFlag,
	)

	rootDir, err := utils.FindWorkspaceRoot()
	if err != nil {
		if !opts.Supervise || opts.IsDocker {
			rootDir, _ = os.Getwd()
		} else {
			fmt.Fprintf(os.Stderr, "[watchdog] Failed to find workspace root: %v\n", err)
			os.Exit(1)
		}
	}

	if opts.Supervise && !opts.IsDocker {
		if err := watchdog_config.HealSymlinks(rootDir); err != nil {
			fmt.Fprintf(os.Stderr, "[watchdog] Failed to heal ecosystem config symlinks: %v\n", err)
			os.Exit(1)
		}
	}

	cfg, appLogger := toolbox_bootstrap.BootstrapService("watchdog-agent")
	defer appLogger.Close()

	core.RunDaemon(cfg, appLogger, opts, rootDir)
}
