package shipper

// =============================================================================
// ESSENTIAL PROCESS:
// Autonomous fleet log tailer and shipper. Continuously monitors local log files
// across native host paths or container volume mounts, parses operational failures,
// guarantees idempotent at-least-once insertion into obsidiandb, and dispatches
// throttled incident events to Squad Agent over NATS.
//
// DATA FLOW:
// 1. Discovers active microservice log files (*.log) on native host or Docker volumes.
// 2. Compares file sizes and OS inodes against checkpointed state (.shipper_offsets.json).
// 3. Tails complete newline-delimited lines up to MaxBatchSize per pass.
// 4. Persists parsed errors atomically into watchdog_agent.fleet_error_logs.
// 5. Commits byte offsets + prunes stale files strictly after transaction commit.
// 6. Emits deduplicated IncidentEvent alerts to Squad Agent via Notifier.
//
// KEY PARAMETERS:
// - MaxBatchSize: Maximum error entries per transaction pass (default: 500).
// - BrainID: Multi-tenant brain identifier stamped onto every persisted log row.
// =============================================================================

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/interfaces"

	toolbox_conn "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/conn_manager"
	toolbox_connectivity "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/connectivity"
	toolbox_logger "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/logger"
)

// -----------------------------------------------------------------------------

const defaultMaxBatchSize = 500

// BatchInserter aliases interfaces.BatchInserter for shipper package callers.
type BatchInserter = interfaces.BatchInserter

// Config configures the LogShipper engine.
type Config struct {
	RootDir        string
	ScanDir        string
	CheckpointPath string
	PollInterval   time.Duration
	MaxBatchSize   int
	BrainID        string
	DBConfig       DBConfig
	DBDialer       func(DBConfig) (BatchInserter, error)
	Notifier       IncidentPublisher
	Logger         toolbox_logger.Logger
}

// LogShipper coordinates multi-file tailing, checkpointing, and database syncing.
type LogShipper struct {
	cfg            Config
	cm             *CheckpointManager
	db             BatchInserter
	dialDB         func(DBConfig) (BatchInserter, error)
	throttler      *IncidentThrottler
	reconnStrategy *toolbox_conn.NetworkManager
	logger         toolbox_logger.Logger
	running        atomic.Bool
	mu             sync.Mutex
	reconnNextTry  time.Time
	reconnAttempt  int
	cachedFiles    []string
	lastDiscovery  time.Time
	cancel         context.CancelFunc
	wg             sync.WaitGroup
}

// -----------------------------------------------------------------------------

// NewLogShipper initializes the shipper with persistent cursor state.
func NewLogShipper(cfg Config) (*LogShipper, error) {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 1 * time.Second
	}
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = defaultMaxBatchSize
	}
	if cfg.BrainID == "" {
		cfg.BrainID = "obsidian-brain"
	}
	if cfg.ScanDir == "" && (toolbox_connectivity.NewResolver().IsDockerEnv() || DirExists("/var/log/fleet")) {
		cfg.ScanDir = "/var/log/fleet"
	}
	if cfg.CheckpointPath == "" {
		cfg.CheckpointPath = filepath.Join(cfg.RootDir, ".shipper_offsets.json")
	}

	cm, err := NewCheckpointManager(cfg.CheckpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to init checkpoint manager: %w", err)
	}

	dialer := cfg.DBDialer
	if dialer == nil {
		dialer = func(c DBConfig) (BatchInserter, error) {
			return NewDBClient(c)
		}
	}

	shipper := &LogShipper{
		cfg:            cfg,
		cm:             cm,
		dialDB:         dialer,
		throttler:      NewIncidentThrottler(60 * time.Second),
		reconnStrategy: toolbox_conn.NewCriticalStrategy(cfg.Logger),
		logger:         cfg.Logger,
	}

	// Non-fatal initial DB/schema check: offline DB or pending schema freezes cursors until recovery.
	if dbClient, err := dialer(cfg.DBConfig); err == nil {
		shipper.db = dbClient
		shipper.logger.Info("Database schema verified: watchdog_agent.fleet_error_logs ready")
	} else {
		shipper.logger.Warning("Initial shipper DB/schema check deferred (%v); file offsets remain frozen until recovery", err)
	}

	return shipper, nil
}

func getFileInode(fi os.FileInfo) uint64 {
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok {
		return stat.Ino
	}
	return 0
}

// DirExists reports whether path exists and is a directory.
func DirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// ScanDir returns the resolved external log scan directory (empty if scanning workspace RootDir).
func (s *LogShipper) ScanDir() string {
	return s.cfg.ScanDir
}

// DiscoverFiles finds all *.log files in Docker volumes or native workspace trees.
// Results are cached for 15 seconds to eliminate continuous filesystem traversal overhead.
func (s *LogShipper) DiscoverFiles() ([]string, error) {
	if len(s.cachedFiles) > 0 && time.Since(s.lastDiscovery) < 15*time.Second {
		return s.cachedFiles, nil
	}

	var candidates []string

	if s.cfg.ScanDir != "" && DirExists(s.cfg.ScanDir) {
		err := filepath.WalkDir(s.cfg.ScanDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".log") {
				candidates = append(candidates, path)
			}
			return nil
		})
		if err == nil {
			s.cachedFiles = candidates
			s.lastDiscovery = time.Now()
		}
		return candidates, err
	}

	if s.cfg.RootDir != "" {
		err := filepath.WalkDir(s.cfg.RootDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "target" || name == "node_modules" || name == "vendor" ||
					name == ".venv" || name == "venv" || name == "__pycache__" || name == ".pytest_cache" ||
					name == ".rag_cache" || name == "data" || name == ".idea" || name == ".vscode" ||
					name == ".cargo" || name == "build" || name == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".log") {
				normalized := filepath.ToSlash(path)
				if strings.Contains(normalized, "/logs/") || strings.Contains(normalized, "/bin/logs/") {
					candidates = append(candidates, path)
				}
			}
			return nil
		})
		if err == nil {
			s.cachedFiles = candidates
			s.lastDiscovery = time.Now()
		}
		return candidates, err
	}

	return candidates, nil
}

// -----------------------------------------------------------------------------

type pendingOffset struct {
	offset int64
	inode  uint64
}

func (s *LogShipper) ensureConnected() error {
	if s.db != nil {
		return nil
	}
	if !s.reconnNextTry.IsZero() && time.Now().Before(s.reconnNextTry) {
		return fmt.Errorf("database connection unavailable (retrying after %s)", time.Until(s.reconnNextTry).Round(time.Millisecond))
	}
	dbClient, err := s.dialDB(s.cfg.DBConfig)
	if err != nil {
		delay := s.reconnStrategy.GetNextDelay(s.reconnAttempt)
		s.reconnAttempt++
		s.reconnNextTry = time.Now().Add(delay)
		return fmt.Errorf("database connection unavailable (retrying in %s): %w", delay, err)
	}
	s.db = dbClient
	s.reconnAttempt = 0
	s.reconnNextTry = time.Time{}
	s.logger.Info("Database schema verified: watchdog_agent.fleet_error_logs ready")
	return nil
}

func isAggregatedMainLog(filePath string) bool {
	base := filepath.Base(filePath)
	return base == "_main.log" || strings.HasPrefix(base, "_main.")
}

func isOwnLogServerEntry(entry *ParsedErrorLog) bool {
	return entry.ServiceName == "log_server" || entry.ServiceName == "log-server" ||
		entry.LoggerName == "log_server" || entry.LoggerName == "log-server"
}

// tailSingleFile reads complete newline-terminated lines from lastOffset up to maxRemaining errors.
func (s *LogShipper) tailSingleFile(filePath string, maxRemaining int) ([]*ParsedErrorLog, *pendingOffset, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		if os.IsPermission(err) {
			s.logger.Warning("Skipping unreadable log file %s (permission denied): %v", filePath, err)
		}
		return nil, nil, false
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, nil, false
	}

	currentSize := fi.Size()
	currentInode := getFileInode(fi)
	lastOffset, lastInode := s.cm.GetOffset(filePath)

	if currentSize < lastOffset || (currentInode != 0 && lastInode != 0 && currentInode != lastInode) {
		lastOffset = 0
	}
	if currentSize <= lastOffset {
		return nil, nil, false
	}

	if _, err := f.Seek(lastOffset, io.SeekStart); err != nil {
		return nil, nil, false
	}

	reader := bufio.NewReader(f)
	readOffset := lastOffset
	isMainAggLog := isAggregatedMainLog(filePath)
	var batch []*ParsedErrorLog
	hitLimit := false

	for {
		line, readErr := reader.ReadString('\n')
		// Skip incomplete trailing line lacking '\n' so mid-write flushes are not dropped.
		if !strings.HasSuffix(line, "\n") {
			break
		}

		lineOffset := readOffset
		readOffset += int64(len(line))

		if parsed, ok := ParseLogLine(line); ok {
			// Aggregated _main.log duplicates forwarded client streams already tailed per service; retain only log-server's own errors.
			if isMainAggLog && !isOwnLogServerEntry(parsed) {
				if readErr != nil {
					break
				}
				continue
			}
			parsed.BrainID = s.cfg.BrainID
			parsed.EventHash = ComputeEventHash(s.cfg.BrainID, filePath, lineOffset, parsed)
			batch = append(batch, parsed)
			if len(batch) >= maxRemaining {
				hitLimit = true
				break
			}
		}

		if readErr != nil {
			break
		}
	}

	if readOffset == lastOffset {
		return nil, nil, hitLimit
	}
	return batch, &pendingOffset{offset: readOffset, inode: currentInode}, hitLimit
}

// ScanAndShip executes one bounded synchronization pass across monitored log files.
func (s *LogShipper) ScanAndShip(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureConnected(); err != nil {
		return 0, err
	}

	files, err := s.DiscoverFiles()
	if err != nil {
		return 0, err
	}

	existingSet := make(map[string]bool, len(files))
	for _, f := range files {
		existingSet[f] = true
	}

	var totalBatch []*ParsedErrorLog
	fileNewOffsets := make(map[string]*pendingOffset)
	hitLimit := false

	for _, filePath := range files {
		remaining := s.cfg.MaxBatchSize - len(totalBatch)
		if remaining <= 0 {
			hitLimit = true
			break
		}
		entries, nextOff, fileHitLimit := s.tailSingleFile(filePath, remaining)
		if len(entries) > 0 {
			totalBatch = append(totalBatch, entries...)
		}
		if nextOff != nil {
			fileNewOffsets[filePath] = nextOff
		}
		if fileHitLimit {
			hitLimit = true
			break
		}
	}

	if len(totalBatch) > 0 {
		if err := s.db.InsertBatch(ctx, totalBatch); err != nil {
			_ = s.db.Close()
			s.db = nil
			return 0, fmt.Errorf("failed to flush error batch to db: %w", err)
		}
	}

	changed := len(fileNewOffsets) > 0
	for path, state := range fileNewOffsets {
		s.cm.SetOffset(path, state.offset, state.inode)
	}
	if !hitLimit && s.cm.PruneMissingFiles(existingSet) {
		changed = true
	}
	if changed {
		if saveErr := s.cm.Save(); saveErr != nil && s.logger != nil {
			s.logger.Warning("LogShipper : Failed to persist checkpoint offsets: %v", saveErr)
		}
	}

	// Best-effort non-blocking Squad Agent notification after durable DB commit.
	if len(totalBatch) > 0 && s.cfg.Notifier != nil && s.throttler != nil {
		for _, errEntry := range totalBatch {
			if should, count := s.throttler.ShouldDispatch(errEntry); should {
				inc := BuildIncidentEvent(errEntry, count)
				_ = s.cfg.Notifier.PublishIncident(ctx, inc)
			}
		}
	}

	return len(totalBatch), nil
}

// Start launches the continuous log shipper background loop.
func (s *LogShipper) Start(ctx context.Context) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		ticker := time.NewTicker(s.cfg.PollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-runCtx.Done():
				s.running.Store(false)
				if s.db != nil {
					_ = s.db.Close()
				}
				return
			case <-ticker.C:
				for {
					shipped, err := s.ScanAndShip(runCtx)
					if err != nil || shipped < s.cfg.MaxBatchSize {
						break
					}
					select {
					case <-runCtx.Done():
						s.running.Store(false)
						if s.db != nil {
							_ = s.db.Close()
						}
						return
					default:
					}
				}
			}
		}
	}()
}

// Stop cancels the background shipper loop and waits for in-flight DB transactions and cleanup to complete.
func (s *LogShipper) Stop() error {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	return nil
}
