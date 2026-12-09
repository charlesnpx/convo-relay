//go:build windows

package provider

import (
	"errors"
	"os/exec"
)

func setCommandProcessGroup(_ *exec.Cmd) {}

func commandProcessGroup(_ *exec.Cmd) int {
	return 0
}

// ProcessGroupAlive is unsupported on Windows.
func ProcessGroupAlive(_ int) (bool, error) {
	return false, errors.New("process group inspection is unsupported on windows")
}
