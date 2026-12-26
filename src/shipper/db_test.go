package shipper

import (
	"os"
	"strings"
	"testing"

	distributed_config "github.com/Bastien-Antigravity/distributed-config"
	dcore "github.com/Bastien-Antigravity/distributed-config/src/core"
	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
)

func makeTestAppConfig(caps map[string]interface{}) *toolbox_config.AppConfig {
	return &toolbox_config.AppConfig{
		Config: &distributed_config.Config{
			Config: dcore.NewConfigWithCapabilities(caps),
		},
	}
}

func TestResolveDBConfigWithAppConfig_SuccessAndPriority(t *testing.T) {
	cfg := makeTestAppConfig(map[string]interface{}{
		"timescale_db": map[string]interface{}{
			"ip":       "10.0.0.5",
			"port":     "5433",
			"user":     "custom_user",
			"password": "secret_pass",
			"db_name":  "maindb",
			"ssl_cert": "true",
		},
		"rag_engine": map[string]interface{}{
			"db_name": "obsidiandb",
		},
		"watchdog_agent": map[string]interface{}{
			"db_name": "obsidiandb",
		},
	})

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("expected valid config to succeed, got error: %v", err)
	}
	if dbCfg.Host != "10.0.0.5" || dbCfg.Port != 5433 || dbCfg.User != "custom_user" || dbCfg.Password != "secret_pass" {
		t.Errorf("unexpected resolved connection params: %+v", dbCfg)
	}
	if dbCfg.DBName != "obsidiandb" {
		t.Errorf("expected base ecosystem db obsidiandb (not maindb), got %s", dbCfg.DBName)
	}
	if dbCfg.SSLMode != "require" {
		t.Errorf("expected sslmode require when ssl_cert=true, got %s", dbCfg.SSLMode)
	}
}

func TestResolveDBConfigWithAppConfig_FallbackToRagEngineDBName(t *testing.T) {
	cfg := makeTestAppConfig(map[string]interface{}{
		"timescale_db": map[string]interface{}{
			"ip":       "127.0.0.1",
			"port":     "5432",
			"user":     "dbuser",
			"password": "pw",
			"db_name":  "maindb",
			"ssl_cert": false, // Native boolean from YAML parser
		},
		"rag_engine": map[string]interface{}{
			"db_name": "obsidiandb",
		},
	})

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dbCfg.DBName != "obsidiandb" || dbCfg.SSLMode != "disable" {
		t.Errorf("unexpected dbCfg: %+v", dbCfg)
	}
}

func TestResolveDBConfigWithAppConfig_BooleanSSLCertTrue(t *testing.T) {
	cfg := makeTestAppConfig(map[string]interface{}{
		"timescale_db": map[string]interface{}{
			"ip":       "127.0.0.1",
			"port":     "5432",
			"user":     "dbuser",
			"password": "pw",
			"db_name":  "maindb",
			"ssl_cert": true, // Native boolean true
		},
		"watchdog_agent": map[string]interface{}{
			"db_name": "obsidiandb",
		},
	})

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dbCfg.SSLMode != "require" {
		t.Errorf("expected sslmode require when ssl_cert=true (bool), got %s", dbCfg.SSLMode)
	}
}

func TestResolveDBConfigWithAppConfig_FailFastValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  *toolbox_config.AppConfig
	}{
		{name: "missing timescale_db", cfg: makeTestAppConfig(map[string]interface{}{})},
		{name: "invalid port", cfg: makeTestAppConfig(map[string]interface{}{
			"timescale_db": map[string]interface{}{"ip": "127.0.0.1", "port": "not-a-port", "user": "u", "password": "p"},
			"rag_engine":   map[string]interface{}{"db_name": "obsidiandb"},
		})},
		{name: "missing base db_name", cfg: makeTestAppConfig(map[string]interface{}{
			"timescale_db": map[string]interface{}{"ip": "127.0.0.1", "port": "5432", "user": "u", "password": "p", "db_name": "maindb"},
		})},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ResolveDBConfigWithAppConfig(tc.cfg); err == nil {
				t.Fatalf("expected fail-fast error for %s, got nil", tc.name)
			}
		})
	}
}

func TestResolveBrainID_Precedence(t *testing.T) {
	_ = os.Setenv("TARGET_BRAIN_ID", "env-brain")
	defer os.Unsetenv("TARGET_BRAIN_ID")

	// 1. watchdog_agent.brain_id wins over squad_agent & env
	cfg1 := makeTestAppConfig(map[string]interface{}{
		"watchdog_agent": map[string]interface{}{"brain_id": "wd-brain"},
		"squad_agent":    map[string]interface{}{"target_brain_id": "sq-brain"},
	})
	if got := ResolveBrainID(cfg1); got != "wd-brain" {
		t.Errorf("expected wd-brain, got %s", got)
	}

	// 2. squad_agent.target_brain_id wins over env
	cfg2 := makeTestAppConfig(map[string]interface{}{
		"squad_agent": map[string]interface{}{"target_brain_id": "sq-brain"},
	})
	if got := ResolveBrainID(cfg2); got != "sq-brain" {
		t.Errorf("expected sq-brain, got %s", got)
	}

	// 3. Env wins if AppConfig has no brain setting
	cfg3 := makeTestAppConfig(map[string]interface{}{})
	if got := ResolveBrainID(cfg3); got != "env-brain" {
		t.Errorf("expected env-brain, got %s", got)
	}

	// 4. Canonical root brain fallback
	_ = os.Unsetenv("TARGET_BRAIN_ID")
	_ = os.Unsetenv("BRAIN_ID")
	if got := ResolveBrainID(cfg3); got != "obsidian-brain" {
		t.Errorf("expected obsidian-brain, got %s", got)
	}
}

func TestDBConfig_DSN(t *testing.T) {
	cfg := DBConfig{
		Host:     "127.0.0.1",
		Port:     5432,
		User:     "test_user",
		Password: "pass@word!#",
		DBName:   "obsidiandb",
		SSLMode:  "disable",
	}

	dsn := cfg.DSN()
	if !strings.HasPrefix(dsn, "postgres://test_user:") {
		t.Errorf("expected DSN to start with postgres://test_user:, got %s", dsn)
	}
	if !strings.Contains(dsn, "@127.0.0.1:5432/obsidiandb") {
		t.Errorf("expected DSN to contain host/db, got %s", dsn)
	}
	if !strings.Contains(dsn, "sslmode=disable") {
		t.Errorf("expected DSN to contain sslmode=disable, got %s", dsn)
	}
	if !strings.Contains(dsn, "connect_timeout=5") {
		t.Errorf("expected DSN to contain connect_timeout=5, got %s", dsn)
	}
	if !strings.Contains(dsn, "statement_timeout") || !strings.Contains(dsn, "15000") {
		t.Errorf("expected DSN to enforce default 15000ms statement_timeout, got %s", dsn)
	}
}

func TestDBConfig_DSN_StatementTimeoutAndMTLS(t *testing.T) {
	cfg := makeTestAppConfig(map[string]interface{}{
		"timescale_db": map[string]interface{}{
			"ip":                   "10.10.0.15",
			"port":                 "5432",
			"user":                 "shipper_mtls",
			"password":             "pw",
			"db_name":              "maindb",
			"ssl_mode":             "verify-full",
			"statement_timeout_ms": 8000,
		},
		"watchdog_agent": map[string]interface{}{
			"db_name": "obsidiandb",
			"tls": map[string]interface{}{
				"ca_file":   "/etc/bastien/tls/ca.crt",
				"cert_file": "/etc/bastien/tls/watchdog-agent.crt",
				"key_file":  "/etc/bastien/tls/watchdog-agent.key",
			},
		},
	})

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("ResolveDBConfigWithAppConfig failed: %v", err)
	}
	if dbCfg.SSLMode != "verify-full" || dbCfg.StatementTimeoutMs != 8000 {
		t.Fatalf("unexpected resolved mTLS/timeout settings: %+v", dbCfg)
	}

	dsn := dbCfg.DSN()
	for _, token := range []string{
		"sslmode=verify-full",
		"sslrootcert=%2Fetc%2Fbastien%2Ftls%2Fca.crt",
		"sslcert=%2Fetc%2Fbastien%2Ftls%2Fwatchdog-agent.crt",
		"sslkey=%2Fetc%2Fbastien%2Ftls%2Fwatchdog-agent.key",
		"statement_timeout%3D8000",
	} {
		if !strings.Contains(dsn, token) {
			t.Errorf("expected DSN to include %q, got %s", token, dsn)
		}
	}

	if !strings.Contains(FleetErrorLogsSchemaSQL, "add_compression_policy") ||
		!strings.Contains(FleetErrorLogsSchemaSQL, "add_retention_policy") {
		t.Fatal("FleetErrorLogsSchemaSQL must declare both compression and retention policies")
	}
}

func TestResolveDBConfigWithAppConfig_CompactSSLModeLocalTLSAndScopedRole(t *testing.T) {
	cfg := &toolbox_config.AppConfig{
		Config: &distributed_config.Config{
			Config: dcore.NewConfigWithCapabilities(map[string]interface{}{
				"timescale_db": map[string]interface{}{
					"ip":       "timescale-db",
					"port":     "5432",
					"user":     "dbuser",
					"password": "fallback_password",
					"db_name":  "obsidiandb",
					"sslmode":  "verify-full",
				},
				"watchdog_agent": map[string]interface{}{
					"db_name": "obsidiandb",
				},
			}),
		},
		Local: map[string]interface{}{
			"watchdog_agent": map[string]interface{}{
				"db_user":     "watchdog_shipper",
				"db_password": "shipper_password",
			},
			"tls": map[string]interface{}{
				"ca_file":   "/etc/bastien/tls/ca.crt",
				"cert_file": "/etc/bastien/tls/watchdog-agent.crt",
				"key_file":  "/etc/bastien/tls/watchdog-agent.key",
			},
		},
	}

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("ResolveDBConfigWithAppConfig failed: %v", err)
	}
	if dbCfg.User != "watchdog_shipper" || dbCfg.Password != "shipper_password" {
		t.Fatalf("expected scoped watchdog_shipper credentials, got user=%q", dbCfg.User)
	}
	if dbCfg.SSLMode != "verify-full" {
		t.Fatalf("expected compact sslmode=verify-full to be honored, got %q", dbCfg.SSLMode)
	}
	if dbCfg.SSLRootCert != "/etc/bastien/tls/ca.crt" ||
		dbCfg.SSLCertFile != "/etc/bastien/tls/watchdog-agent.crt" ||
		dbCfg.SSLKeyFile != "/etc/bastien/tls/watchdog-agent.key" {
		t.Fatalf("expected local.tls cert paths fallback, got %+v", dbCfg)
	}
}

func TestResolveDBConfigWithAppConfig_StringStatementTimeoutMs(t *testing.T) {
	cfg := makeTestAppConfig(map[string]interface{}{
		"timescale_db": map[string]interface{}{
			"ip":                   "timescale-db",
			"port":                 "5432",
			"user":                 "dbuser",
			"password":             "pw",
			"db_name":              "obsidiandb",
			"statement_timeout_ms": "7500",
		},
		"watchdog_agent": map[string]interface{}{
			"db_name":              "obsidiandb",
			"statement_timeout_ms": "5000",
		},
	})

	dbCfg, err := ResolveDBConfigWithAppConfig(cfg)
	if err != nil {
		t.Fatalf("expected string statement_timeout_ms to unmarshal cleanly, got: %v", err)
	}
	if dbCfg.StatementTimeoutMs != 5000 {
		t.Fatalf("expected StatementTimeoutMs=5000 from watchdog_agent string override, got %d", dbCfg.StatementTimeoutMs)
	}
}
