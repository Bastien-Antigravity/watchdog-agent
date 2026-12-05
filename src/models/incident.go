package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines structured error log and real-time fleet incident data transfer
// models shared across shipper parsing, TimescaleDB persistence, and NATS dispatch.
//
// DATA FLOW:
// 1. Shipper parser produces ParsedErrorLog entries from microservice log files.
// 2. Incident builder produces IncidentEvent payloads for Squad Agent triage.
//
// KEY PARAMETERS:
// - ParsedErrorLog: Canonical ERROR/CRITICAL log row persisted to TimescaleDB.
// - IncidentEvent: Deduplicated fleet incident published over NATS.
// =============================================================================

import (
	"time"
)

// -----------------------------------------------------------------------------

// ParsedErrorLog represents a structured error event ready for TimescaleDB storage.
type ParsedErrorLog struct {
	Timestamp    time.Time `json:"timestamp"`
	BrainID      string    `json:"brain_id"`
	Hostname     string    `json:"hostname"`
	ServiceName  string    `json:"service_name"`
	LoggerName   string    `json:"logger_name"`
	Level        int       `json:"level"`     // 10 = ERROR, 11 = CRITICAL
	LevelStr     string    `json:"level_str"` // "ERROR", "CRITICAL"
	Filename     string    `json:"filename"`
	FunctionName string    `json:"function_name"`
	LineNumber   string    `json:"line_number"`
	Message      string    `json:"message"`
	StackTrace   string    `json:"stack_trace,omitempty"`
	EventHash    string    `json:"event_hash"`
}

// -----------------------------------------------------------------------------

// IncidentEvent represents a real-time actionable error payload sent to the Squad Agent.
type IncidentEvent struct {
	IncidentID      string    `json:"incident_id"`
	BrainID         string    `json:"brain_id"`
	EventHash       string    `json:"event_hash"`
	Timestamp       time.Time `json:"timestamp"`
	ServiceName     string    `json:"service_name"`
	Hostname        string    `json:"hostname"`
	Level           int       `json:"level"`
	LevelStr        string    `json:"level_str"`
	Filename        string    `json:"filename"`
	FunctionName    string    `json:"function_name"`
	LineNumber      string    `json:"line_number"`
	Message         string    `json:"message"`
	StackTrace      string    `json:"stack_trace,omitempty"`
	OccurrenceCount int       `json:"occurrence_count"`
	SuggestedAction string    `json:"suggested_action,omitempty"`
}
