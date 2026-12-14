//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"runtime"
)

func openBrowser(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
func openDirectory(path string) error   { return openBrowser(path) }
func pickFolder(a *App) (string, error) { return "", errors.New("请手动粘贴目录路径") }

func showDropWindow(a *App) error {
	return errors.New("Windows 原生拖拽窗口仅适用于 Windows；请粘贴目录路径")
}
