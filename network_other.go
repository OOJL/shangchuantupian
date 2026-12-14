//go:build !windows

package main

func readSystemProxy() (systemProxy, error) { return systemProxy{}, nil }
