//go:build !windows

package main

import (
	"os/exec"
)

func systemCurl() (string, error)  { return exec.LookPath("curl") }
func hideCurlWindow(cmd *exec.Cmd) {}
