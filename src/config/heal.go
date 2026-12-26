package config

// cli:allow-print

// =============================================================================
// ESSENTIAL PROCESS:
// Automated configuration symlink self-healing subsystem. Audits, verifies,
// and repairs top-level ecosystem standalone.yaml symlinks pointing to the
// authoritative native.yaml template without creating missing directories.
//
// DATA FLOW:
// 1. Accepts workspace root directory path.
// 2. Evaluates canonical relative symlink targets across top-level repository roots.
// 3. Skips absent optional directories, detects missing/redirected links, and repairs them.
// 4. Returns error if healing encounters filesystem permission or path failures.
//
// KEY PARAMETERS:
// - rootDir: Absolute filesystem path to the workspace root directory.
// =============================================================================

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// -----------------------------------------------------------------------------

// SymlinkTarget pairs a workspace-relative link location with its expected relative target.
type SymlinkTarget struct {
	Path   string
	Target string
}

// -----------------------------------------------------------------------------

func healLog(logFn func(string, ...interface{}), format string, args ...interface{}) {
	if logFn != nil {
		logFn(format, args...)
		return
	}
	fmt.Printf("[watchdog] "+format+"\n", args...)
}

// -----------------------------------------------------------------------------

// HealSymlinks heals ecosystem configuration symlinks pointing to the central native.yaml.
func HealSymlinks(rootDir string, logFns ...func(string, ...interface{})) error {
	var logFn func(string, ...interface{})
	if len(logFns) > 0 {
		logFn = logFns[0]
	}

	healLog(logFn, "Healing/verifying ecosystem configuration symlinks...")

	baseConfigPath := "docker-deployment/modes/local/config/native.yaml"
	if _, err := os.Stat(filepath.Join(rootDir, baseConfigPath)); os.IsNotExist(err) {
		baseConfigPath = "modes/local/config/native.yaml"
	}

	targets := []SymlinkTarget{
		{"standalone.yaml", baseConfigPath},
		{"config-server/standalone.yaml", "../" + baseConfigPath},
		{"distributed-config/standalone.yaml", "../" + baseConfigPath},
		{"flexible-logger/standalone.yaml", "../" + baseConfigPath},
		{"log-server/standalone.yaml", "../" + baseConfigPath},
		{"microservice-toolbox/standalone.yaml", "../" + baseConfigPath},
		{"notif-server/standalone.yaml", "../" + baseConfigPath},
		{"obsidian-brain/standalone.yaml", "../" + baseConfigPath},
		{"obsidian-brain/08-Squad-Agent/standalone.yaml", "../../" + baseConfigPath},
		{"obsidian-brain/09-RAG-Engine/standalone.yaml", "../../" + baseConfigPath},
		{"safe-socket/standalone.yaml", "../" + baseConfigPath},
		{"sandbox-testing/standalone.yaml", "../" + baseConfigPath},
		{"tele-remote/standalone.yaml", "../" + baseConfigPath},
		{"universal-logger/standalone.yaml", "../" + baseConfigPath},
		{"watchdog-agent/standalone.yaml", "../" + baseConfigPath},
		{"watchdog-agent/cmd/watchdog-agent/standalone.yaml", "../../../" + baseConfigPath},
		{"web-interface/standalone.yaml", "../" + baseConfigPath},
		{"docker-deployment/modes/local/inventory.json", "../../../obsidian-brain/05-Fleet-Operation/00-Repo-Control/inventory.json"},
		{"docker-deployment/modes/docker/inventory.json", "../../../obsidian-brain/05-Fleet-Operation/00-Repo-Control/inventory.json"},
		{"docker-deployment/modes/production/inventory.json", "../../../obsidian-brain/05-Fleet-Operation/00-Repo-Control/inventory.json"},
	}
	if _, err := os.Stat(filepath.Join(rootDir, "docker-deployment", "fleet.sh")); err == nil {
		targets = append(targets, SymlinkTarget{"fleet.sh", "docker-deployment/fleet.sh"})
	}

	for _, t := range targets {
		absPath := filepath.Join(rootDir, t.Path)

		if fi, err := os.Stat(filepath.Dir(absPath)); err != nil || !fi.IsDir() {
			continue
		}

		lInfo, err := os.Lstat(absPath)
		if err != nil {
			if os.IsNotExist(err) {
				healLog(logFn, "Creating config link: %s -> %s", t.Path, t.Target)
				if err := safeLinkOrCopy(t.Target, absPath, rootDir); err != nil {
					return fmt.Errorf("failed to link/copy config %s: %w", absPath, err)
				}
				continue
			}
			return fmt.Errorf("failed to stat path %s: %w", absPath, err)
		}

		if lInfo.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(absPath)
			if err != nil {
				return fmt.Errorf("failed to read link %s: %w", absPath, err)
			}
			if linkTarget == t.Target {
				continue
			}
			healLog(logFn, "Correcting config link target for %s (pointing to %s, should be %s)", t.Path, linkTarget, t.Target)
			if err := os.Remove(absPath); err != nil {
				return fmt.Errorf("failed to remove incorrect symlink %s: %w", absPath, err)
			}
			if err := safeLinkOrCopy(t.Target, absPath, rootDir); err != nil {
				return fmt.Errorf("failed to recreate link/copy %s: %w", absPath, err)
			}
		} else {
			if lInfo.Size() > 0 {
				continue
			}
			healLog(logFn, "Updating config file at %s", t.Path)
			if err := os.RemoveAll(absPath); err != nil {
				return fmt.Errorf("failed to remove regular file %s: %w", absPath, err)
			}
			if err := safeLinkOrCopy(t.Target, absPath, rootDir); err != nil {
				return fmt.Errorf("failed to create link/copy %s: %w", absPath, err)
			}
		}
	}
	healLog(logFn, "Ecosystem configuration symlinks healed successfully.")
	return nil
}

// -----------------------------------------------------------------------------

func safeLinkOrCopy(targetRel, destAbs, rootDir string) error {
	if err := os.Symlink(targetRel, destAbs); err == nil {
		return nil
	}
	sourceAbs := filepath.Join(filepath.Dir(destAbs), targetRel)
	data, err := os.ReadFile(sourceAbs)
	if err != nil {
		if strings.HasSuffix(destAbs, ".yaml") || strings.HasSuffix(destAbs, ".yml") {
			sourceAbs = filepath.Join(rootDir, "docker-deployment", "modes", "local", "config", "native.yaml")
			data, err = os.ReadFile(sourceAbs)
			if err != nil {
				sourceAbs = filepath.Join(rootDir, "modes", "local", "config", "native.yaml")
				data, err = os.ReadFile(sourceAbs)
				if err != nil {
					return fmt.Errorf("failed to read source config for copy fallback: %w", err)
				}
			}
		} else {
			return fmt.Errorf("failed to read source file %s: %w", sourceAbs, err)
		}
	}
	mode := os.FileMode(0644)
	if strings.HasSuffix(destAbs, ".sh") {
		mode = 0755
	}
	return os.WriteFile(destAbs, data, mode)
}
