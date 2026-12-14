//go:build windows

package main

import (
	"errors"
	"strings"
	"syscall"
	"unsafe"
)

// Read the current user's manual Internet Settings without executing shell code.
// PAC/WPAD is reported but deliberately not interpreted by this client.
func readSystemProxy() (systemProxy, error) {
	var key syscall.Handle
	p, _ := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Internet Settings`)
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, p, 0, syscall.KEY_QUERY_VALUE, &key); err != nil {
		return systemProxy{}, errors.New("\u65e0\u6cd5\u8bfb\u53d6 Windows \u7cfb\u7edf\u4ee3\u7406\uff0c\u8bf7\u624b\u52a8\u9009\u62e9\u7f51\u7edc\u6a21\u5f0f")
	}
	defer syscall.RegCloseKey(key)
	getString := func(name string) string {
		n, _ := syscall.UTF16PtrFromString(name)
		var typ, size uint32
		if syscall.RegQueryValueEx(key, n, nil, &typ, nil, &size) != nil || size == 0 || size > 65536 || (typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ) {
			return ""
		}
		b := make([]uint16, (size+1)/2)
		if syscall.RegQueryValueEx(key, n, nil, &typ, (*byte)(unsafe.Pointer(&b[0])), &size) != nil {
			return ""
		}
		return syscall.UTF16ToString(b)
	}
	getDWORD := func(name string) uint32 {
		n, _ := syscall.UTF16PtrFromString(name)
		var typ, v uint32
		size := uint32(4)
		if syscall.RegQueryValueEx(key, n, nil, &typ, (*byte)(unsafe.Pointer(&v)), &size) != nil || typ != syscall.REG_DWORD {
			return 0
		}
		return v
	}
	return systemProxy{enabled: getDWORD("ProxyEnable") != 0, server: getString("ProxyServer"), bypass: getString("ProxyOverride"), automatic: strings.TrimSpace(getString("AutoConfigURL")) != "" || getDWORD("AutoDetect") != 0}, nil
}
