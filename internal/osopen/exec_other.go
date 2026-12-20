//go:build !windows

package osopen

import "os/exec"

func configureCmd(_ *exec.Cmd, _ CommandSpec) {}
