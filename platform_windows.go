//go:build windows

package main

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
)

func openBrowser(url string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start()
}
func openDirectory(path string) error { return exec.Command("explorer.exe", path).Start() }
func pickFolder() (string, error) {
	script := `[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false); Add-Type -AssemblyName System.Windows.Forms; $d=New-Object System.Windows.Forms.FolderBrowserDialog; $d.Description='Select image root folder'; $d.ShowNewFolderButton=$false; if($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK){ [Console]::Write($d.SelectedPath) }; $d.Dispose()`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	b, e := cmd.Output()
	if e != nil {
		return "", errors.New("文件夹选择器不可用，请手动粘贴目录路径")
	}
	return strings.TrimSpace(string(b)), nil
}
