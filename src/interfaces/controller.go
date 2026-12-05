package interfaces

// =============================================================================
// ESSENTIAL PROCESS:
// Defines the core WatchdogController contract implemented by src/core and
// consumed by REST, OpenMFE, and Telegram control adapters.
//
// DATA FLOW:
// 1. Transport adapters invoke status queries and lifecycle commands through this contract.
// 2. Concrete controller coordinates supervisor state without exposing transport details.
//
// KEY PARAMETERS:
// - WatchdogController: Abstract interface for status inspection and process control.
// =============================================================================

import (
	"context"

	"github.com/Bastien-Antigravity/watchdog-agent/src/models"
)

// -----------------------------------------------------------------------------

// WatchdogController defines status and control interfaces for watchdog-agent.
type WatchdogController interface {
	GetStatus(ctx context.Context) (models.WatchdogStatusInfo, error)
	RestartService(ctx context.Context, name string) error
	RestartAll(ctx context.Context) error
	PauseService(ctx context.Context, name string) error
	ResumeService(ctx context.Context, name string) error
}
