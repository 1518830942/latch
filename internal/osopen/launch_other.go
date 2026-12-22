//go:build !windows

package osopen

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/egoist/mygo"
)

const maxMacLaunchWait = 4 * time.Second

// launchAppNativeBackground launches an application off the UI main thread on macOS
// (avoiding AppKit main-thread stalls during LaunchServices / Gatekeeper checks while
// waiting up to 4s for /usr/bin/open activation handoff), and preserves MyGo's native
// Wayland activation token + systemd transient scope on Linux.
func launchAppNativeBackground(goos string, shell shellAdapter, id, name, path string) error {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return fmt.Errorf("%w: 应用路径为空", ErrInvalidPath)
	}

	if goos == "darwin" {
		if IsVirtualAppPath(trimmedPath) {
			return fmt.Errorf("%w: 当前系统不支持虚拟应用路径", ErrInvalidPath)
		}
		clean, info, err := cleanAndStatDiskPath(goos, trimmedPath)
		if err != nil {
			return err
		}
		if strings.HasSuffix(strings.ToLower(clean), ".app") {
			ctx, cancel := context.WithTimeout(context.Background(), maxMacLaunchWait)
			defer cancel()
			cmd := exec.CommandContext(ctx, "open", "-a", clean)
			if err := cmd.Run(); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return nil
				}
				return fmt.Errorf("无法打开应用: %w", err)
			}
			return nil
		}
		if info.IsDir() {
			return fmt.Errorf("%w: 无法直接启动普通目录", ErrInvalidPath)
		}
		return defaultRunner(CommandSpec{Name: clean})
	}

	if shell != nil && shell.IsReady() {
		return shell.LaunchApp(mygo.InstalledApp{
			ID:   id,
			Name: name,
			Path: trimmedPath,
		})
	}
	return LaunchApp(id, name, trimmedPath)
}
