//go:build !windows

package provider

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
)

func setCommandProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func commandProcessGroup(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return 0
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil || pgid <= 0 {
		return cmd.Process.Pid
	}
	return pgid
}

// ProcessGroupAlive reports whether any process remains in the given process
// group. ESRCH means the group is empty; EPERM means a live member exists.
func ProcessGroupAlive(pgid int) (bool, error) {
	if pgid <= 0 {
		return false, fmt.Errorf("invalid process group id %d", pgid)
	}
	err := syscall.Kill(-pgid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return false, err
}
