//go:build windows

package osopen

import (
	"os/exec"
	"syscall"
)

func configureCmd(cmd *exec.Cmd, spec CommandSpec) {
	if spec.RawCmdLine != "" {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine: spec.RawCmdLine,
		}
	}
}
