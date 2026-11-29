//go:build !windows

package utils

// =============================================================================
// ESSENTIAL PROCESS:
// Unix-specific process group management and signal dispatching for clean process
// tree termination.
//
// DATA FLOW:
// 1. Sets pgid on spawned child processes.
// 2. Transmits SIGKILL to the negative process group ID to terminate sub-trees.
//
// KEY PARAMETERS:
// - cmd: OS exec.Cmd handle representing target child process.
// =============================================================================

import (
	"os/exec"
	"syscall"
	"time"
)

// -----------------------------------------------------------------------------

// SetSysProcAttrGroup sets the process group attributes for Unix-like systems
func SetSysProcAttrGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// KillProcessGroup terminates a process and all of its subprocesses (process group),
// attempting graceful SIGTERM first before sending SIGKILL [WD-04].
func KillProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	KillProcessGroupByID(cmd.Process.Pid)
}

// KillProcessGroupByID terminates a process group using its PID, polling up to 2s after SIGTERM before SIGKILL.
func KillProcessGroupByID(pid int) {
	if pid <= 0 {
		return
	}
	pgid, err := syscall.Getpgid(pid)
	if err == nil && pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		for i := 0; i < 20; i++ {
			time.Sleep(100 * time.Millisecond)
			if err := syscall.Kill(-pgid, 0); err != nil {
				return
			}
		}
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
