//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

// PrepareCommand places cmd into its own process group so descendants can be reaped together.
func PrepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// ContainCommand returns a cleanup that kills cmd's entire process group.
func ContainCommand(cmd *exec.Cmd) (func(), error) {
	return func() { KillCommand(cmd) }, nil
}

// KillCommand sends SIGKILL to cmd's entire process group.
func KillCommand(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func shellCommand(command string) (string, []string) {
	return "bash", []string{"-c", command}
}
