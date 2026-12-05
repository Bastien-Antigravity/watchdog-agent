package interfaces

// =============================================================================
// ESSENTIAL PROCESS:
// Defines abstract persistence and incident dispatch contracts for the autonomous
// fleet error log shipper subsystem.
//
// DATA FLOW:
// 1. LogShipper persists parsed error batches via BatchInserter.
// 2. LogShipper emits throttled fleet alerts via IncidentPublisher.
//
// KEY PARAMETERS:
// - BatchInserter: Transactional database batch persistence interface.
// - IncidentPublisher: Non-blocking incident event publisher interface.
// =============================================================================

import (
	"context"

	"github.com/Bastien-Antigravity/watchdog-agent/src/models"
)

// -----------------------------------------------------------------------------

// BatchInserter abstracts transactional batch persistence for production DBClient and fault-injection tests.
type BatchInserter interface {
	InsertBatch(ctx context.Context, entries []*models.ParsedErrorLog) error
	Close() error
}

// -----------------------------------------------------------------------------

// IncidentPublisher defines the contract for dispatching fleet error incidents.
type IncidentPublisher interface {
	PublishIncident(ctx context.Context, inc *models.IncidentEvent) error
}
