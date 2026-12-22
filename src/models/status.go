package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines telemetry status data structures for watchdog-agent process supervision
// and overall node health reporting.
//
// DATA FLOW:
// 1. Populated by core.Controller from live supervisor state and port probes.
// 2. Serialized by HTTP REST, OpenMFE, and Telegram adapters.
//
// KEY PARAMETERS:
// - ServiceStatus: Per-service runtime supervision and crash-loop telemetry.
// - WatchdogStatusInfo: Node-level health, uptime, and downstream dependency status.
// =============================================================================

// -----------------------------------------------------------------------------

// ServiceStatus represents the current status of a managed process.
type ServiceStatus struct {
	Name        string   `json:"name"`
	Running     bool     `json:"running"`
	Paused      bool     `json:"paused"`
	InCrashLoop bool     `json:"in_crash_loop,omitempty"`
	CrashCount  int      `json:"crash_count,omitempty"`
	PID         int      `json:"pid,omitempty"`
	Deps        []string `json:"deps"`
	StartedAt   string   `json:"started_at,omitempty"`
	GitHead     string   `json:"git_head,omitempty"`
	StaleCode   bool     `json:"stale_code"`
	StaleReason string   `json:"stale_reason,omitempty"`
}

// -----------------------------------------------------------------------------

// WatchdogStatusInfo represents the overall watchdog telemetry snapshot.
type WatchdogStatusInfo struct {
	Healthy           bool            `json:"healthy"`
	Status            string          `json:"status"`
	Version           string          `json:"version"`
	Timestamp         int64           `json:"timestamp"`
	TimestampUTC      string          `json:"timestamp_utc"`
	UptimeSeconds     int64           `json:"uptime_seconds"`
	Services          []ServiceStatus `json:"services"`
	PostgresConnected bool            `json:"postgres_connected"`
	PostgresAddr      string          `json:"postgres_addr"`
	RAGMCPConnected   bool            `json:"rag_mcp_connected"`
	RAGMCPAddr        string          `json:"rag_mcp_addr"`
}
