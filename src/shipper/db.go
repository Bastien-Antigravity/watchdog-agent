package shipper

// =============================================================================
// ESSENTIAL PROCESS:
// TimescaleDB / PostgreSQL error sink management for watchdog-agent. Resolves
// validated connection credentials from AppConfig capabilities, verifies schema
// "watchdog_agent".fleet_error_logs, and commits idempotent batch inserts.
//
// DATA FLOW:
// 1. Validates AppConfig capabilities (timescale_db + watchdog_agent/rag_engine db_name).
// 2. Decrypts ENC(...) credentials at cold startup without silent fallback values.
// 3. Opens pooled sql.DB connection and ensures schema/hypertable DDL availability.
// 4. Executes transactional ON CONFLICT DO NOTHING batch inserts keyed by event_hash.
//
// KEY PARAMETERS:
// - DBConfig: Validated PostgreSQL connection parameters resolved from AppConfig.
// - FleetErrorLogsSchemaSQL: Authoritative DDL for watchdog_agent.fleet_error_logs.
// =============================================================================

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"

	_ "github.com/lib/pq"
)

// -----------------------------------------------------------------------------

func parseFlexInt(raw json.RawMessage) (int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, nil
	}
	var num int
	if err := json.Unmarshal(raw, &num); err == nil {
		return num, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, nil
		}
		parsed, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("invalid integer value %q: %w", s, err)
		}
		return parsed, nil
	}
	return 0, fmt.Errorf("unsupported integer JSON value %s", trimmed)
}

// -----------------------------------------------------------------------------

// DBClient manages the TimescaleDB connection pool and idempotent batch writes.
type DBClient struct {
	db *sql.DB
}

const defaultStatementTimeoutMs = 15000

// DBConfig encapsulates validated PostgreSQL connection parameters.
type DBConfig struct {
	Host               string
	Port               int
	User               string
	Password           string
	DBName             string
	SSLMode            string
	SSLRootCert        string
	SSLCertFile        string
	SSLKeyFile         string
	StatementTimeoutMs int
}

// TimescaleDBCap mirrors the validated capabilities.timescale_db YAML structure.
type TimescaleDBCap struct {
	IP                 string      `json:"ip"`
	Port               string      `json:"port"`
	User               string      `json:"user"`
	Password           string      `json:"password"`
	DBName             string      `json:"db_name"`
	SSLCert            interface{} `json:"ssl_cert"`
	SSLMode            string      `json:"ssl_mode"`
	SSLModeCompact     string      `json:"sslmode"`
	SSLRootCert        string      `json:"ssl_root_cert"`
	SSLCertFile        string      `json:"ssl_cert_file"`
	SSLKeyFile         string      `json:"ssl_key_file"`
	StatementTimeoutMs int         `json:"statement_timeout_ms"`
}

// UnmarshalJSON decodes TimescaleDBCap accepting both integer and YAML-expanded string timeouts.
func (c *TimescaleDBCap) UnmarshalJSON(data []byte) error {
	var raw struct {
		IP                 string          `json:"ip"`
		Port               string          `json:"port"`
		User               string          `json:"user"`
		Password           string          `json:"password"`
		DBName             string          `json:"db_name"`
		SSLCert            interface{}     `json:"ssl_cert"`
		SSLMode            string          `json:"ssl_mode"`
		SSLModeCompact     string          `json:"sslmode"`
		SSLRootCert        string          `json:"ssl_root_cert"`
		SSLCertFile        string          `json:"ssl_cert_file"`
		SSLKeyFile         string          `json:"ssl_key_file"`
		StatementTimeoutMs json.RawMessage `json:"statement_timeout_ms"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	timeoutMs, err := parseFlexInt(raw.StatementTimeoutMs)
	if err != nil {
		return fmt.Errorf("invalid timescale_db.statement_timeout_ms: %w", err)
	}
	c.IP = raw.IP
	c.Port = raw.Port
	c.User = raw.User
	c.Password = raw.Password
	c.DBName = raw.DBName
	c.SSLCert = raw.SSLCert
	c.SSLMode = raw.SSLMode
	c.SSLModeCompact = raw.SSLModeCompact
	c.SSLRootCert = raw.SSLRootCert
	c.SSLCertFile = raw.SSLCertFile
	c.SSLKeyFile = raw.SSLKeyFile
	c.StatementTimeoutMs = timeoutMs
	return nil
}

// WatchdogTLSConfig captures optional mTLS certificate paths under watchdog_agent.tls.
type WatchdogTLSConfig struct {
	CAFile   string `json:"ca_file"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// WatchdogErrorDBCap captures optional watchdog_agent error log settings in AppConfig.
type WatchdogErrorDBCap struct {
	DBName             string            `json:"db_name"`
	BrainID            string            `json:"brain_id"`
	User               string            `json:"user"`
	Password           string            `json:"password"`
	SSLMode            string            `json:"ssl_mode"`
	SSLModeCompact     string            `json:"sslmode"`
	StatementTimeoutMs int               `json:"statement_timeout_ms"`
	TLS                WatchdogTLSConfig `json:"tls"`
}

// UnmarshalJSON decodes WatchdogErrorDBCap accepting both integer and YAML-expanded string timeouts.
func (c *WatchdogErrorDBCap) UnmarshalJSON(data []byte) error {
	var raw struct {
		DBName             string            `json:"db_name"`
		BrainID            string            `json:"brain_id"`
		User               string            `json:"user"`
		Password           string            `json:"password"`
		SSLMode            string            `json:"ssl_mode"`
		SSLModeCompact     string            `json:"sslmode"`
		StatementTimeoutMs json.RawMessage   `json:"statement_timeout_ms"`
		TLS                WatchdogTLSConfig `json:"tls"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	timeoutMs, err := parseFlexInt(raw.StatementTimeoutMs)
	if err != nil {
		return fmt.Errorf("invalid watchdog_agent.statement_timeout_ms: %w", err)
	}
	c.DBName = raw.DBName
	c.BrainID = raw.BrainID
	c.User = raw.User
	c.Password = raw.Password
	c.SSLMode = raw.SSLMode
	c.SSLModeCompact = raw.SSLModeCompact
	c.StatementTimeoutMs = timeoutMs
	c.TLS = raw.TLS
	return nil
}

// -----------------------------------------------------------------------------

// ResolveBrainID determines the active brain namespace using the canonical precedence
// documented in Multi-Brain Partitioning Standard: AppConfig -> env -> obsidian-brain.
func ResolveBrainID(appConfig *toolbox_config.AppConfig) string {
	var wdCap WatchdogErrorDBCap
	if err := appConfig.GetCapability("watchdog_agent", &wdCap); err == nil && wdCap.BrainID != "" {
		return wdCap.BrainID
	}
	var saCap struct {
		TargetBrainID string `json:"target_brain_id"`
	}
	if err := appConfig.GetCapability("squad_agent", &saCap); err == nil && saCap.TargetBrainID != "" {
		return saCap.TargetBrainID
	}
	if envBrain := os.Getenv("TARGET_BRAIN_ID"); envBrain != "" {
		return envBrain
	}
	if envBrain := os.Getenv("BRAIN_ID"); envBrain != "" {
		return envBrain
	}
	return "obsidian-brain"
}

// ResolveDBConfigWithAppConfig resolves DB parameters from validated AppConfig
// targeting Option B (base ecosystem 'obsidiandb') and fails fast on missing values.
func ResolveDBConfigWithAppConfig(appConfig *toolbox_config.AppConfig) (DBConfig, error) {
	var tsCap TimescaleDBCap
	if err := appConfig.GetCapability("timescale_db", &tsCap); err != nil {
		return DBConfig{}, fmt.Errorf("failed to resolve timescale_db capability: %w", err)
	}
	port, err := strconv.Atoi(tsCap.Port)
	if err != nil {
		return DBConfig{}, fmt.Errorf("invalid timescale_db port %q: %w", tsCap.Port, err)
	}
	var wdCap WatchdogErrorDBCap
	_ = appConfig.GetCapability("watchdog_agent", &wdCap)

	user := tsCap.User
	if wdCap.User != "" {
		user = wdCap.User
	}
	if localUser := appConfig.GetLocalString("watchdog_agent.db_user"); localUser != "" {
		user = localUser
	}

	rawPassword := tsCap.Password
	if wdCap.Password != "" {
		rawPassword = wdCap.Password
	}
	if localPwd := appConfig.GetLocalString("watchdog_agent.db_password"); localPwd != "" {
		rawPassword = localPwd
	}
	password, err := appConfig.DecryptSecret(rawPassword)
	if err != nil {
		return DBConfig{}, fmt.Errorf("failed to decrypt timescale_db password: %w", err)
	}

	sslMode := "disable"
	if tsCap.SSLCert == true || tsCap.SSLCert == "true" {
		sslMode = "require"
	}
	if tsCap.SSLModeCompact != "" {
		sslMode = tsCap.SSLModeCompact
	}
	if tsCap.SSLMode != "" {
		sslMode = tsCap.SSLMode
	}
	if wdCap.SSLModeCompact != "" {
		sslMode = wdCap.SSLModeCompact
	}
	if wdCap.SSLMode != "" {
		sslMode = wdCap.SSLMode
	}
	if localSSL := appConfig.GetLocalString("watchdog_agent.sslmode"); localSSL != "" {
		sslMode = localSSL
	}

	localTLS := appConfig.GetLocalTLSConfig("watchdog_agent")
	sslRootCert := tsCap.SSLRootCert
	sslCertFile := tsCap.SSLCertFile
	sslKeyFile := tsCap.SSLKeyFile
	if sslMode != "disable" {
		if sslRootCert == "" {
			if wdCap.TLS.CAFile != "" {
				sslRootCert = wdCap.TLS.CAFile
			} else if localTLS.CAFile != "" {
				sslRootCert = localTLS.CAFile
			}
		}
		if sslCertFile == "" {
			if wdCap.TLS.CertFile != "" {
				sslCertFile = wdCap.TLS.CertFile
			} else if localTLS.CertFile != "" {
				sslCertFile = localTLS.CertFile
			}
		}
		if sslKeyFile == "" {
			if wdCap.TLS.KeyFile != "" {
				sslKeyFile = wdCap.TLS.KeyFile
			} else if localTLS.KeyFile != "" {
				sslKeyFile = localTLS.KeyFile
			}
		}
	}

	stmtTimeoutMs := defaultStatementTimeoutMs
	if tsCap.StatementTimeoutMs > 0 {
		stmtTimeoutMs = tsCap.StatementTimeoutMs
	}
	if wdCap.StatementTimeoutMs > 0 {
		stmtTimeoutMs = wdCap.StatementTimeoutMs
	}

	dbName, err := resolveErrorDBName(appConfig)
	if err != nil {
		return DBConfig{}, err
	}

	return DBConfig{
		Host:               tsCap.IP,
		Port:               port,
		User:               user,
		Password:           password,
		DBName:             dbName,
		SSLMode:            sslMode,
		SSLRootCert:        sslRootCert,
		SSLCertFile:        sslCertFile,
		SSLKeyFile:         sslKeyFile,
		StatementTimeoutMs: stmtTimeoutMs,
	}, nil
}

func resolveErrorDBName(appConfig *toolbox_config.AppConfig) (string, error) {
	var wdCap WatchdogErrorDBCap
	if err := appConfig.GetCapability("watchdog_agent", &wdCap); err == nil && wdCap.DBName != "" {
		return wdCap.DBName, nil
	}
	var ragCap struct {
		DBName string `json:"db_name"`
	}
	if err := appConfig.GetCapability("rag_engine", &ragCap); err == nil && ragCap.DBName != "" {
		return ragCap.DBName, nil
	}
	return "", fmt.Errorf("missing base database name in capability 'watchdog_agent.db_name' or 'rag_engine.db_name'")
}

// -----------------------------------------------------------------------------

// DSN returns the formatted PostgreSQL connection URI with connect_timeout, statement_timeout, and optional mTLS parameters.
func (c DBConfig) DSN() string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   fmt.Sprintf("%s:%d", c.Host, c.Port),
		Path:   "/" + c.DBName,
	}
	sslMode := c.SSLMode
	if sslMode == "" {
		sslMode = "disable"
	}
	stmtTimeout := c.StatementTimeoutMs
	if stmtTimeout <= 0 {
		stmtTimeout = defaultStatementTimeoutMs
	}
	q := u.Query()
	q.Set("sslmode", sslMode)
	q.Set("connect_timeout", "5")
	q.Set("options", fmt.Sprintf("-c statement_timeout=%d", stmtTimeout))
	if sslMode != "disable" {
		if c.SSLRootCert != "" {
			q.Set("sslrootcert", c.SSLRootCert)
		}
		if c.SSLCertFile != "" {
			q.Set("sslcert", c.SSLCertFile)
		}
		if c.SSLKeyFile != "" {
			q.Set("sslkey", c.SSLKeyFile)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// NewDBClient establishes a connection pool to the configured base database.
func NewDBClient(cfg DBConfig) (*DBClient, error) {
	db, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres connection: %w", err)
	}

	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(15 * time.Minute)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pingCancel()

	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping postgresql (%s:%d/%s): %w", cfg.Host, cfg.Port, cfg.DBName, err)
	}

	client := &DBClient{db: db}
	schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer schemaCancel()
	if err := client.EnsureSchema(schemaCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to verify/create watchdog_agent schema: %w", err)
	}

	return client, nil
}

// -----------------------------------------------------------------------------

// FleetErrorLogsSchemaSQL defines the canonical Option B DDL inside obsidiandb schema 'watchdog_agent'.
const FleetErrorLogsSchemaSQL = `CREATE SCHEMA IF NOT EXISTS watchdog_agent;

CREATE TABLE IF NOT EXISTS watchdog_agent.fleet_error_logs (
	timestamp     TIMESTAMPTZ NOT NULL,
	brain_id      VARCHAR(64) NOT NULL,
	hostname      VARCHAR(64) NOT NULL,
	service_name  VARCHAR(64) NOT NULL,
	logger_name   VARCHAR(64) NOT NULL,
	level         SMALLINT NOT NULL,
	level_str     VARCHAR(16) NOT NULL,
	filename      VARCHAR(256),
	function_name VARCHAR(128),
	line_number   VARCHAR(16),
	message       TEXT NOT NULL,
	stack_trace   TEXT,
	event_hash    CHAR(64) NOT NULL,
	created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE (timestamp, event_hash)
);

DO $$ BEGIN
	IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb') THEN
		PERFORM create_hypertable('watchdog_agent.fleet_error_logs', 'timestamp', chunk_time_interval => INTERVAL '1 day', if_not_exists => TRUE);
		BEGIN
			ALTER TABLE watchdog_agent.fleet_error_logs SET (
				timescaledb.compress,
				timescaledb.compress_segmentby = 'brain_id, service_name',
				timescaledb.compress_orderby = 'timestamp DESC, event_hash'
			);
			PERFORM add_compression_policy('watchdog_agent.fleet_error_logs', INTERVAL '7 days', if_not_exists => TRUE);
		EXCEPTION WHEN OTHERS THEN
			NULL;
		END;
		PERFORM add_retention_policy('watchdog_agent.fleet_error_logs', INTERVAL '30 days', if_not_exists => TRUE);
	END IF;
	IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'db_browser_reader') THEN
		GRANT USAGE ON SCHEMA watchdog_agent TO db_browser_reader;
		GRANT SELECT ON watchdog_agent.fleet_error_logs TO db_browser_reader;
	END IF;
EXCEPTION WHEN OTHERS THEN
	NULL;
END $$;

CREATE INDEX IF NOT EXISTS idx_fleet_error_brain_svc_time ON watchdog_agent.fleet_error_logs (brain_id, service_name, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_fleet_error_level_time ON watchdog_agent.fleet_error_logs (level, timestamp DESC);`

// EnsureSchema verifies that watchdog_agent.fleet_error_logs already exists (allowing
// least-privilege watchdog_shipper connections without DDL grants) and runs DDL only when missing.
func (c *DBClient) EnsureSchema(ctx context.Context) error {
	var existing sql.NullString
	if err := c.db.QueryRowContext(ctx, "SELECT to_regclass('watchdog_agent.fleet_error_logs')").Scan(&existing); err == nil && existing.Valid && existing.String != "" {
		return nil
	}
	_, err := c.db.ExecContext(ctx, FleetErrorLogsSchemaSQL)
	return err
}

// InsertBatch idempotently inserts parsed error logs inside an atomic bounded transaction.
func (c *DBClient) InsertBatch(ctx context.Context, entries []*ParsedErrorLog) error {
	if len(entries) == 0 {
		return nil
	}

	txCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	tx, err := c.db.BeginTx(txCtx, nil)
	if err != nil {
		return fmt.Errorf("begin tx failed: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(txCtx, `
		INSERT INTO watchdog_agent.fleet_error_logs (
			timestamp, brain_id, hostname, service_name, logger_name, level,
			level_str, filename, function_name, line_number, message, stack_trace, event_hash
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (timestamp, event_hash) DO NOTHING
	`)
	if err != nil {
		return fmt.Errorf("prepare stmt failed: %w", err)
	}
	defer stmt.Close()

	for _, e := range entries {
		_, err := stmt.ExecContext(
			txCtx,
			e.Timestamp,
			e.BrainID,
			e.Hostname,
			e.ServiceName,
			e.LoggerName,
			e.Level,
			e.LevelStr,
			e.Filename,
			e.FunctionName,
			e.LineNumber,
			e.Message,
			e.StackTrace,
			e.EventHash,
		)
		if err != nil {
			return fmt.Errorf("exec stmt failed for %s:%s: %w", e.ServiceName, e.Message, err)
		}
	}

	return tx.Commit()
}

// Close closes the underlying database pool.
func (c *DBClient) Close() error {
	if c.db != nil {
		return c.db.Close()
	}
	return nil
}
