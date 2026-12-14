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
func openDirectory(path string) error { return openBrowser(path) }
func pickFolder(a *App) (string, error) {
	return "", errors.New("\u8bf7\u624b\u52a8\u7c98\u8d34\u76ee\u5f55\u8def\u5f84")
}
func showDropWindow(a *App) error {
	return errors.New("Windows \u539f\u751f\u62d6\u62fd\u7a97\u53e3\u4ec5\u9002\u7528\u4e8e Windows")
}
