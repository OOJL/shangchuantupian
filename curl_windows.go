//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

// Use the Windows system directory rather than searching the working directory
// or a potentially untrusted PATH for curl.exe.
func systemCurl() (string, error) {
	p := syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW")
	buf := make([]uint16, 32768)
	n, _, _ := p.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || n >= uintptr(len(buf)) {
		return "", errors.New("无法读取 Windows 系统目录")
	}
	path := filepath.Join(syscall.UTF16ToString(buf), "curl.exe")
	if info, e := os.Stat(path); e != nil || !info.Mode().IsRegular() {
		return "", errors.New("未找到 Windows 系统 curl.exe；请更新 Windows，或手动选择旧版 Go 引擎")
	}
	return path, nil
}
func hideCurlWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
