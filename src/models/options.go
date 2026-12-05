package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines the immutable RuntimeOptions configuration model resolved from CLI
// flags and environment variables during watchdog-agent startup.
//
// DATA FLOW:
// 1. Constructed by config.ResolveRuntimeOptions during cold boot.
// 2. Consumed by core.Daemon to enable supervision, shipper, and REST subsystems.
//
// KEY PARAMETERS:
// - Mode: Operational role ('all', 'supervisor', 'shipper', 'telemetry').
// - Supervise, Shipper, REST, Build, Profile, IsDocker: Boot capability flags.
// =============================================================================

// -----------------------------------------------------------------------------

// RuntimeOptions encapsulates all resolved feature switches and runtime modes.
type RuntimeOptions struct {
	Mode      string
	Supervise bool
	Shipper   bool
	REST      bool
	Build     bool
	Profile   string
	IsDocker  bool
}
