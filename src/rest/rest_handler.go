package rest

// =============================================================================
// ESSENTIAL PROCESS:
// HTTP REST management API and OpenMFE micro-frontend host for watchdog-agent.
// Serves live node telemetry, system health status, process restart endpoints,
// and embedded OpenMFE frontend script assets.
//
// DATA FLOW:
// 1. Receives incoming HTTP requests on port 9095.
// 2. Dispatches GET /api/v1/status, /api/v1/contracts, and /static/mfe.js.
// 3. Dispatches POST /api/v1/watchdog/{restart,restart_all,pause,resume} and /api/v1/postgres/start.
// 4. Returns JSON responses with CORS headers and status codes.
//
// KEY PARAMETERS:
// - control: core.WatchdogController interface for state inspection and restarts.
// - logger: Unified Logger interface for request and audit logging.
// =============================================================================

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/interfaces"
	"github.com/Bastien-Antigravity/watchdog-agent/src/models"
	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

//go:embed mfe.js
var mfeJS string

// -----------------------------------------------------------------------------

// RESTHandler handles HTTP management requests for watchdog
type RESTHandler struct {
	logger    unilog_interfaces.Logger
	control   interfaces.WatchdogController
	appConfig *toolbox_config.AppConfig
	apiToken  atomic.Pointer[string]
}

// NewRESTHandler creates a new RESTHandler instance
func NewRESTHandler(control interfaces.WatchdogController, logger unilog_interfaces.Logger) *RESTHandler {
	return &RESTHandler{
		logger:  logger,
		control: control,
	}
}

// SetAPIToken sets the expected bearer token for protected management REST endpoints.
func (h *RESTHandler) SetAPIToken(token string) {
	trimmed := strings.TrimSpace(token)
	h.apiToken.Store(&trimmed)
}

func (h *RESTHandler) refreshSecurityFromAppConfig(cfg *toolbox_config.AppConfig) {
	rawToken := ""
	if cfg != nil {
		rawToken = strings.TrimSpace(cfg.GetLocalString("watchdog_agent.api_token"))
		if rawToken == "" {
			rawToken = strings.TrimSpace(cfg.GetLocalString("api_token"))
		}
	}
	if rawToken == "" {
		rawToken = strings.TrimSpace(os.Getenv("BASTIEN_M2M_TOKEN"))
	}
	if strings.HasPrefix(rawToken, "${") {
		rawToken = ""
	}
	if rawToken != "" && cfg != nil {
		dec, err := cfg.DecryptSecret(rawToken)
		if err != nil {
			if h.logger != nil {
				h.logger.Error("RESTHandler: Failed to decrypt watchdog_agent api_token: %v", err)
			}
			return
		}
		rawToken = strings.TrimSpace(dec)
	}
	h.SetAPIToken(rawToken)
}

// SetAppConfig attaches the ecosystem AppConfig for live endpoint resolution in /api/v1/contracts
// and dynamic management REST bearer token enforcement.
func (h *RESTHandler) SetAppConfig(cfg *toolbox_config.AppConfig) {
	h.appConfig = cfg
	h.refreshSecurityFromAppConfig(cfg)
	if cfg != nil && cfg.Config != nil {
		cfg.OnLiveConfUpdate(func(_ map[string]interface{}) {
			h.refreshSecurityFromAppConfig(cfg)
		})
	}
}

// RegisterRoutes registers the REST routes to the provided mux
func (h *RESTHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/status", h.handleStatus)
	mux.HandleFunc("/api/v1/contracts", h.handleContracts)
	mux.HandleFunc("/api/v1/watchdog/restart", h.handleRestartService)
	mux.HandleFunc("/api/v1/watchdog/restart_all", h.handleRestartAll)
	mux.HandleFunc("/api/v1/watchdog/pause", h.handlePauseService)
	mux.HandleFunc("/api/v1/watchdog/resume", h.handleResumeService)
	mux.HandleFunc("/api/v1/postgres/start", h.handleStartPostgres)

	// Serve embedded static files (OpenMFE Web Component bundles) with cache-busting headers
	mfeHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		_, _ = w.Write([]byte(mfeJS))
	}
	mux.HandleFunc("/static/js/mfe-loader.js", mfeHandler)
	mux.HandleFunc("/static/mfe.js", mfeHandler)
}

func (h *RESTHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	statusInfo, err := h.control.GetStatus(r.Context())
	if err != nil {
		h.sendJSON(w, models.WatchdogStatusInfo{
			Healthy:   false,
			Status:    "Error",
			Timestamp: time.Now().UTC().Unix(),
		})
		return
	}

	h.sendJSON(w, statusInfo)
}

type httpRestartRequest struct {
	Name string `json:"name"`
}

type httpControlResponse struct {
	Success      bool   `json:"success"`
	Message      string `json:"message"`
	Timestamp    int64  `json:"timestamp"`
	TimestampUTC string `json:"timestamp_utc"`
}

func newWatchdogControlResponse(success bool, message string) httpControlResponse {
	now := time.Now().UTC()
	return httpControlResponse{
		Success:      success,
		Message:      message,
		Timestamp:    now.Unix(),
		TimestampUTC: now.Format(time.RFC3339),
	}
}

func (h *RESTHandler) handleRestartService(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req httpRestartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	err := h.control.RestartService(r.Context(), req.Name)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		h.sendJSON(w, newWatchdogControlResponse(false, fmt.Sprintf("Failed to restart service: %v", err)))
		return
	}

	h.sendJSON(w, newWatchdogControlResponse(true, fmt.Sprintf("Service '%s' restart triggered successfully", req.Name)))
}

func (h *RESTHandler) handleRestartAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	err := h.control.RestartAll(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		h.sendJSON(w, newWatchdogControlResponse(false, fmt.Sprintf("Failed to restart all services: %v", err)))
		return
	}

	h.sendJSON(w, newWatchdogControlResponse(true, "Restart all services triggered successfully"))
}

func (h *RESTHandler) handlePauseService(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req httpRestartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	err := h.control.PauseService(r.Context(), req.Name)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		h.sendJSON(w, newWatchdogControlResponse(false, fmt.Sprintf("Failed to pause service: %v", err)))
		return
	}

	h.sendJSON(w, newWatchdogControlResponse(true, fmt.Sprintf("Supervision for service '%s' paused successfully", req.Name)))
}

func (h *RESTHandler) handleResumeService(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req httpRestartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	err := h.control.ResumeService(r.Context(), req.Name)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		h.sendJSON(w, newWatchdogControlResponse(false, fmt.Sprintf("Failed to resume service: %v", err)))
		return
	}

	h.sendJSON(w, newWatchdogControlResponse(true, fmt.Sprintf("Supervision for service '%s' resumed successfully", req.Name)))
}

func (h *RESTHandler) sendJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

func isPublicWatchdogRoute(path string) bool {
	return strings.HasPrefix(path, "/static/") || path == "/api/v1/status" || path == "/api/v1/contracts"
}

func extractWatchdogRequestToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey
	}
	return ""
}

// Handler returns HTTP multiplexer wrapped in CORS and optional Bearer/mTLS auth guard
func (h *RESTHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if !isPublicWatchdogRoute(r.URL.Path) {
			if tokPtr := h.apiToken.Load(); tokPtr != nil && *tokPtr != "" {
				hasMTLS := r.TLS != nil && len(r.TLS.PeerCertificates) > 0
				provided := extractWatchdogRequestToken(r)
				if !hasMTLS && subtle.ConstantTimeCompare([]byte(provided), []byte(*tokPtr)) != 1 {
					w.Header().Set("WWW-Authenticate", "Bearer")
					w.WriteHeader(http.StatusUnauthorized)
					h.sendJSON(w, newWatchdogControlResponse(false, "Unauthorized: valid bearer token or mTLS client certificate required"))
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (h *RESTHandler) handleStartPostgres(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	statusInfo, err := h.control.GetStatus(r.Context())
	if err != nil || statusInfo.PostgresAddr == "" {
		h.sendJSON(w, newWatchdogControlResponse(false, "Postgres address not resolved from capability configurations"))
		return
	}

	go supervisor.LaunchPostgresAttempt(statusInfo.PostgresAddr)

	h.sendJSON(w, newWatchdogControlResponse(true, "Postgres launch process triggered in background"))
}
