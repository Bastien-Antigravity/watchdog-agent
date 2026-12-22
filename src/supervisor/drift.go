package supervisor

// =============================================================================
// ESSENTIAL PROCESS:
// Detects stale running daemon processes by comparing launch-time binary or
// entrypoint modification timestamps and repository Git HEAD commit SHAs against
// current on-disk state using pure filesystem reads (zero subprocess spawning).
//
// DATA FLOW:
// 1. CaptureLaunchSnapshotLocked records artifact path, mtime, and Git HEAD SHA
//    immediately after cmd.Start() succeeds.
// 2. DetectServiceDrift compares current on-disk artifact mtime and Git HEAD SHA
//    against the launch snapshot during status telemetry evaluation.
//
// KEY PARAMETERS:
// - svcPath: Working directory of the supervised service repository.
// - runCmd / runArgs: Launch command and arguments used to identify the artifact.
// =============================================================================

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// -----------------------------------------------------------------------------

// ResolveServiceArtifactPath resolves the primary executable binary or Python
// entrypoint file for a supervised service so rebuild drift can be tracked.
func ResolveServiceArtifactPath(svcPath, runCmd string, runArgs []string) string {
	trimmedPath := strings.TrimSpace(svcPath)
	trimmedCmd := strings.TrimSpace(runCmd)
	if trimmedPath == "" || trimmedCmd == "" {
		return ""
	}

	baseCmd := strings.ToLower(filepath.Base(trimmedCmd))
	if strings.HasPrefix(baseCmd, "python") {
		for _, arg := range runArgs {
			trimmedArg := strings.TrimSpace(arg)
			if trimmedArg == "" || strings.HasPrefix(trimmedArg, "-") {
				continue
			}
			if strings.HasSuffix(strings.ToLower(trimmedArg), ".py") {
				candidate := trimmedArg
				if !filepath.IsAbs(candidate) {
					candidate = filepath.Join(trimmedPath, candidate)
				}
				if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
					return candidate
				}
			}
		}
		fallbackEntry := filepath.Join(trimmedPath, "main.py")
		if info, err := os.Stat(fallbackEntry); err == nil && !info.IsDir() {
			return fallbackEntry
		}
		return ""
	}

	if strings.HasPrefix(trimmedCmd, "./") || filepath.IsAbs(trimmedCmd) || strings.Contains(trimmedCmd, string(os.PathSeparator)) || strings.Contains(trimmedCmd, "/") {
		candidate := trimmedCmd
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(trimmedPath, candidate)
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}

	return ""
}

// -----------------------------------------------------------------------------

// ArtifactModTimeUnixNano returns the modification time of artifactPath in Unix
// nanoseconds, or 0 if the path is empty or unreadable.
func ArtifactModTimeUnixNano(artifactPath string) int64 {
	if strings.TrimSpace(artifactPath) == "" {
		return 0
	}
	info, err := os.Stat(artifactPath)
	if err != nil || info.IsDir() {
		return 0
	}
	return info.ModTime().UnixNano()
}

// -----------------------------------------------------------------------------

// ReadRepoGitHead resolves the abbreviated 12-character Git HEAD commit SHA for
// svcPath by reading .git metadata directly (supporting both standard .git dirs
// and submodule gitdir pointer files as well as packed-refs).
func ReadRepoGitHead(svcPath string) string {
	trimmedPath := strings.TrimSpace(svcPath)
	if trimmedPath == "" {
		return ""
	}

	gitDir := locateGitDir(trimmedPath)
	if gitDir == "" {
		return ""
	}

	headBytes, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	headContent := strings.TrimSpace(string(headBytes))
	if headContent == "" {
		return ""
	}

	if !strings.HasPrefix(headContent, "ref:") {
		return abbreviateSHA(headContent)
	}

	refName := strings.TrimSpace(strings.TrimPrefix(headContent, "ref:"))
	if refName == "" {
		return ""
	}

	if sha := readLooseGitRef(gitDir, refName); sha != "" {
		return abbreviateSHA(sha)
	}

	commonDir := resolveGitCommonDir(gitDir)
	if commonDir != "" && commonDir != gitDir {
		if sha := readLooseGitRef(commonDir, refName); sha != "" {
			return abbreviateSHA(sha)
		}
		if sha := readPackedGitRef(commonDir, refName); sha != "" {
			return abbreviateSHA(sha)
		}
	}

	if sha := readPackedGitRef(gitDir, refName); sha != "" {
		return abbreviateSHA(sha)
	}
	return ""
}

// -----------------------------------------------------------------------------

func locateGitDir(startPath string) string {
	cur := filepath.Clean(startPath)
	for depth := 0; depth < 4; depth++ {
		dotGit := filepath.Join(cur, ".git")
		if content, readErr := os.ReadFile(dotGit); readErr == nil {
			line := strings.TrimSpace(string(content))
			if strings.HasPrefix(line, "gitdir:") {
				rawTarget := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
				if rawTarget != "" {
					if !filepath.IsAbs(rawTarget) {
						rawTarget = filepath.Join(cur, rawTarget)
					}
					return filepath.Clean(rawTarget)
				}
			}
			return ""
		}
		if _, dirErr := os.ReadDir(dotGit); dirErr == nil {
			return dotGit
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

// -----------------------------------------------------------------------------

func resolveGitCommonDir(gitDir string) string {
	commonBytes, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(commonBytes))
	if raw == "" {
		return ""
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(gitDir, raw)
	}
	return filepath.Clean(raw)
}

// -----------------------------------------------------------------------------

func readLooseGitRef(gitDir, refName string) string {
	refBytes, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(refName)))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(refBytes))
}

// -----------------------------------------------------------------------------

func readPackedGitRef(gitDir, refName string) string {
	packedBytes, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(packedBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "^") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 && fields[1] == refName {
			return fields[0]
		}
	}
	return ""
}

// -----------------------------------------------------------------------------

func abbreviateSHA(sha string) string {
	cleaned := strings.TrimSpace(sha)
	if len(cleaned) > 12 {
		return cleaned[:12]
	}
	return cleaned
}

// -----------------------------------------------------------------------------

// CaptureLaunchSnapshotLocked captures the current binary/entrypoint mtime and
// repository Git HEAD SHA on svc. Caller must hold svc.Mu.
func CaptureLaunchSnapshotLocked(svc *Service) {
	artifactPath := ResolveServiceArtifactPath(svc.Path, svc.RunCmd, svc.RunArgs)
	svc.StartedAt = time.Now().UTC()
	svc.LaunchArtifactPath = artifactPath
	svc.LaunchArtifactMtime = ArtifactModTimeUnixNano(artifactPath)
	svc.LaunchGitHead = ReadRepoGitHead(svc.Path)
}

// -----------------------------------------------------------------------------

// ClearLaunchSnapshotLocked clears launch drift metadata when a process stops.
// Caller must hold svc.Mu.
func ClearLaunchSnapshotLocked(svc *Service) {
	svc.StartedAt = time.Time{}
	svc.LaunchArtifactPath = ""
	svc.LaunchArtifactMtime = 0
	svc.LaunchGitHead = ""
}

// -----------------------------------------------------------------------------

// DetectServiceDrift compares the live on-disk binary/entrypoint mtime and Git
// HEAD SHA against the process's launch-time snapshot.
func DetectServiceDrift(svcPath, launchArtifactPath string, launchArtifactMtime int64, launchGitHead string) (bool, string, string) {
	currentHead := ReadRepoGitHead(svcPath)
	var reasons []string

	if launchArtifactPath != "" && launchArtifactMtime > 0 {
		currentMtime := ArtifactModTimeUnixNano(launchArtifactPath)
		if currentMtime > launchArtifactMtime {
			reasons = append(reasons, "binary/entrypoint rebuilt since process launch")
		}
	}

	if launchGitHead != "" && currentHead != "" && currentHead != launchGitHead {
		reasons = append(reasons, "git HEAD moved ("+launchGitHead+" -> "+currentHead+")")
	}

	return len(reasons) > 0, currentHead, strings.Join(reasons, "; ")
}
