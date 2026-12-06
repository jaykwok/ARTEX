//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func containCommand(cmd *exec.Cmd) (func(), error) {
	return func() { killCommand(cmd) }, nil
}

func killCommand(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func shellCommand(command string) (string, []string) {
	return "bash", []string{"-c", command}
}
