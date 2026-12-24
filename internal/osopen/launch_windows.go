//go:build windows

package osopen

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	coinitApartmentThreaded = 0x2
	seeMaskNoCloseProcess   = 0x00000040
	seeMaskNoAsync          = 0x00000100
	seeMaskFlagNoUI         = 0x00000400
	swShowNormal            = 1
	maxWinLaunchIdleWaitMs  = 2500
)

var (
	modOle32             = syscall.NewLazyDLL("ole32.dll")
	modShell32           = syscall.NewLazyDLL("shell32.dll")
	modUser32            = syscall.NewLazyDLL("user32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procShellExecuteExW  = modShell32.NewProc("ShellExecuteExW")
	procWaitForInputIdle = modUser32.NewProc("WaitForInputIdle")
)

type shellExecuteInfoW struct {
	cbSize         uint32
	fMask          uint32
	hwnd           uintptr
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       uintptr
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      uintptr
	dwHotKey       uint32
	hIconOrMonitor uintptr
	hProcess       syscall.Handle
}

// launchAppNativeBackground starts a Windows desktop, Start-Menu shortcut, or packaged
// shell:AppsFolder application on a dedicated STA COM background thread so ShellExecute
// and antivirus/DDE activation never freeze the UI main thread, then waits (up to 2.5s)
// for a newly spawned GUI process to enter input-ready state.
func launchAppNativeBackground(goos string, _ shellAdapter, _, _, path string) error {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return fmt.Errorf("%w: 应用路径为空", ErrInvalidPath)
	}
	if strings.ContainsRune(trimmedPath, '"') {
		return fmt.Errorf("%w: 路径包含非法引号字符", ErrInvalidPath)
	}

	target := trimmedPath
	if !IsVirtualAppPath(trimmedPath) {
		clean, info, err := cleanAndStatDiskPath(goos, trimmedPath)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("%w: 无法直接启动普通目录", ErrInvalidPath)
		}
		target = toWindowsPath(clean)
	}

	filePtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// S_OK (0) and S_FALSE (1) both require a balanced CoUninitialize call on this OS thread.
	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if hr == 0 || hr == 1 {
		defer procCoUninitialize.Call()
	}

	var sei shellExecuteInfoW
	sei.cbSize = uint32(unsafe.Sizeof(sei))
	sei.fMask = seeMaskNoCloseProcess | seeMaskNoAsync | seeMaskFlagNoUI
	sei.lpFile = filePtr
	sei.nShow = swShowNormal

	var dirPtr *uint16
	if !IsVirtualAppPath(trimmedPath) && strings.HasSuffix(strings.ToLower(target), ".exe") {
		if workDir := filepath.Dir(target); workDir != "" && workDir != "." {
			if p, dErr := syscall.UTF16PtrFromString(workDir); dErr == nil {
				dirPtr = p
				sei.lpDirectory = dirPtr
			}
		}
	}

	ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	runtime.KeepAlive(filePtr)
	runtime.KeepAlive(dirPtr)
	if ok == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("无法打开应用: %w", callErr)
		}
		return fmt.Errorf("%w: 无法启动 %s", ErrInvalidPath, target)
	}

	if sei.hProcess != 0 {
		defer syscall.CloseHandle(sei.hProcess)
		_, _, _ = procWaitForInputIdle.Call(uintptr(sei.hProcess), maxWinLaunchIdleWaitMs)
	}
	return nil
}
