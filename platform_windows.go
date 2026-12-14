//go:build windows

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

func openBrowser(url string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start()
}
func openDirectory(path string) error { return exec.Command("explorer.exe", path).Start() }

var user32 = syscall.NewLazyDLL("user32.dll")
var shell32 = syscall.NewLazyDLL("shell32.dll")
var kernel32 = syscall.NewLazyDLL("kernel32.dll")
var ole32 = syscall.NewLazyDLL("ole32.dll")
var gdi32 = syscall.NewLazyDLL("gdi32.dll")
var pDefWindowProc = user32.NewProc("DefWindowProcW")
var pShowWindow = user32.NewProc("ShowWindow")
var pForeground = user32.NewProc("SetForegroundWindow")
var pPostMessage = user32.NewProc("PostMessageW")
var pSetWindowText = user32.NewProc("SetWindowTextW")
var pDragQueryFile = shell32.NewProc("DragQueryFileW")
var pDragFinish = shell32.NewProc("DragFinish")

const (
	wmPick      = 0x8001
	wmShow      = 0x8002
	wmDropFiles = 0x0233
	wmClose     = 0x0010
	wmPaint     = 0x000F
	swShow      = 5
	swHide      = 0
)

type winRect struct{ Left, Top, Right, Bottom int32 }
type winPoint struct{ X, Y int32 }
type winMsg struct {
	Hwnd           uintptr
	Message        uint32
	WParam, LParam uintptr
	Time           uint32
	Pt             winPoint
	Private        uint32
}
type winClass struct {
	Style                                          uint32
	Proc                                           uintptr
	ClsExtra, WndExtra                             int32
	Instance, Icon, Cursor, Background, Menu, Name uintptr
}
type winPaint struct {
	DC                 uintptr
	Erase              int32
	Rect               winRect
	Restore, IncUpdate int32
	Reserved           [32]byte
}
type pickResult struct {
	path string
	err  error
}

var native struct {
	mu   sync.Mutex
	hwnd uintptr
	app  *App
}
var pickMu sync.Mutex
var pickRequests = make(chan chan pickResult, 1)
var importing atomic.Bool

func utf16Ptr(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }
func setTitle(hwnd uintptr, s string) {
	p := utf16Ptr(s)
	pSetWindowText.Call(hwnd, uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(p)
}

// Single native window, owned by a locked Windows GUI thread. Closing hides it.
// It accepts Explorer's CF_HDROP paths, not file contents.
func showDropWindow(a *App) error {
	native.mu.Lock()
	defer native.mu.Unlock()
	if native.hwnd == 0 {
		native.app = a
		ready := make(chan struct {
			hwnd uintptr
			err  error
		}, 1)
		go dropLoop(ready)
		r := <-ready
		if r.err != nil {
			return r.err
		}
		native.hwnd = r.hwnd
	}
	if ok, _, e := pPostMessage.Call(native.hwnd, wmShow, 0, 0); ok == 0 {
		return fmt.Errorf("无法显示拖拽窗口：%v", e)
	}
	return nil
}
func dropLoop(ready chan struct {
	hwnd uintptr
	err  error
}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	instance, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
	className := utf16Ptr("CatboxBatchManagerDrop32")
	title := utf16Ptr("Catbox 图片拖拽导入")
	wc := winClass{Proc: syscall.NewCallback(dropProc), Instance: instance, Cursor: cursor, Background: 6, Name: uintptr(unsafe.Pointer(className))}
	atom, _, e := user32.NewProc("RegisterClassW").Call(uintptr(unsafe.Pointer(&wc)))
	if atom == 0 {
		ready <- struct {
			hwnd uintptr
			err  error
		}{0, fmt.Errorf("无法注册拖拽窗口：%v", e)}
		return
	}
	// WS_EX_TOPMOST | WS_EX_TOOLWINDOW | WS_EX_ACCEPTFILES; caption + close button.
	hwnd, _, e := user32.NewProc("CreateWindowExW").Call(0x98, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)), 0x00CA0000, 0x80000000, 0x80000000, 440, 175, 0, 0, instance, 0)
	runtime.KeepAlive(className)
	runtime.KeepAlive(title)
	if hwnd == 0 {
		ready <- struct {
			hwnd uintptr
			err  error
		}{0, fmt.Errorf("无法创建拖拽窗口：%v", e)}
		return
	}
	shell32.NewProc("DragAcceptFiles").Call(hwnd, 1)
	ready <- struct {
		hwnd uintptr
		err  error
	}{hwnd, nil}
	var msg winMsg
	for {
		r, _, _ := user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		user32.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&msg)))
		user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&msg)))
	}
}
func dropProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmShow:
		pShowWindow.Call(hwnd, swShow)
		pForeground.Call(hwnd)
		return 0
	case wmClose:
		pShowWindow.Call(hwnd, swHide)
		return 0
	case wmPaint:
		var ps winPaint
		var r winRect
		dc, _, _ := user32.NewProc("BeginPaint").Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		user32.NewProc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&r)))
		r.Left += 14
		r.Right -= 14
		r.Top += 18
		r.Bottom -= 8
		font, _, _ := gdi32.NewProc("GetStockObject").Call(17)
		old, _, _ := gdi32.NewProc("SelectObject").Call(dc, font)
		gdi32.NewProc("SetBkMode").Call(dc, 1)
		label := utf16Ptr("把图片或整个文件夹拖到这里\n支持多选、递归分类，无需复制原文件\n导入后在浏览器中检查分类并开始上传")
		user32.NewProc("DrawTextW").Call(dc, uintptr(unsafe.Pointer(label)), ^uintptr(0), uintptr(unsafe.Pointer(&r)), 0x11)
		if old != 0 {
			gdi32.NewProc("SelectObject").Call(dc, old)
		}
		user32.NewProc("EndPaint").Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		runtime.KeepAlive(label)
		return 0
	case wmPick:
		select {
		case ch := <-pickRequests:
			pShowWindow.Call(hwnd, swShow)
			pForeground.Call(hwnd)
			path, err := nativeFolderDialog(hwnd)
			ch <- pickResult{path, err}
		default:
		}
		return 0
	case wmDropFiles:
		paths := getDropPaths(wparam)
		if !importing.CompareAndSwap(false, true) {
			return 0
		}
		setTitle(hwnd, "Catbox - 正在读取图片目录...")
		go func() {
			defer importing.Store(false)
			a := native.app
			if err := a.importPaths(paths); err != nil {
				a.mu.Lock()
				a.message = "拖拽导入失败：" + err.Error()
				a.mu.Unlock()
				setTitle(hwnd, "Catbox - 导入失败，请查看浏览器提示")
			} else {
				setTitle(hwnd, "Catbox - 导入成功，可继续拖入")
			}
		}()
		return 0
	}
	r, _, _ := pDefWindowProc.Call(hwnd, msg, wparam, lparam)
	return r
}
func getDropPaths(handle uintptr) []string {
	defer pDragFinish.Call(handle)
	count, _, _ := pDragQueryFile.Call(handle, 0xFFFFFFFF, 0, 0)
	paths := make([]string, 0, count)
	for i := uintptr(0); i < count; i++ {
		n, _, _ := pDragQueryFile.Call(handle, i, 0, 0)
		if n == 0 || n > 32767 {
			continue
		}
		buf := make([]uint16, n+1)
		got, _, _ := pDragQueryFile.Call(handle, i, uintptr(unsafe.Pointer(&buf[0])), n+1)
		if got > 0 {
			paths = append(paths, syscall.UTF16ToString(buf))
		}
	}
	return paths
}
func pickFolder(a *App) (string, error) {
	pickMu.Lock()
	defer pickMu.Unlock()
	if err := showDropWindow(a); err != nil {
		return "", err
	}
	native.mu.Lock()
	hwnd := native.hwnd
	native.mu.Unlock()
	ch := make(chan pickResult, 1)
	pickRequests <- ch
	if ok, _, e := pPostMessage.Call(hwnd, wmPick, 0, 0); ok == 0 {
		<-pickRequests
		return "", fmt.Errorf("无法打开目录选择器：%v", e)
	}
	r := <-ch
	return r.path, r.err
}

// IFileOpenDialog with FOS_PICKFOLDERS: native modern Windows dialog.
// No PowerShell, no .NET, no shell script, and an owned topmost window.
//
//go:uintptrescapes
func comCall(object uintptr, index int, args ...uintptr) uintptr {
	vtable := *(*uintptr)(unsafe.Pointer(object))
	f := *(*uintptr)(unsafe.Pointer(vtable + uintptr(index)*unsafe.Sizeof(uintptr(0))))
	all := append([]uintptr{object}, args...)
	r, _, _ := syscall.SyscallN(f, all...)
	return r
}
func failed(hr uintptr) bool { return int32(hr) < 0 }
func nativeFolderDialog(owner uintptr) (string, error) {
	hr, _, _ := ole32.NewProc("CoInitializeEx").Call(0, 6)
	if failed(hr) {
		return "", fmt.Errorf("Windows 目录选择器初始化失败 (0x%08X)", uint32(hr))
	}
	defer ole32.NewProc("CoUninitialize").Call()
	clsid := syscall.GUID{Data1: 0xDC1C5A9C, Data2: 0xE88A, Data3: 0x4DDE, Data4: [8]byte{0xA5, 0xA1, 0x60, 0xF8, 0x2A, 0x20, 0xAE, 0xF7}}
	iid := syscall.GUID{Data1: 0xD57C7288, Data2: 0xD4AD, Data3: 0x4768, Data4: [8]byte{0xBE, 0x02, 0x9D, 0x96, 0x95, 0x32, 0xD9, 0x60}}
	var dlg uintptr
	hr, _, _ = ole32.NewProc("CoCreateInstance").Call(uintptr(unsafe.Pointer(&clsid)), 0, 1, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&dlg)))
	if failed(hr) || dlg == 0 {
		return "", fmt.Errorf("无法创建 Windows 目录选择器 (0x%08X)，也可拖拽或粘贴路径", uint32(hr))
	}
	defer comCall(dlg, 2)
	var flags uint32
	if hr = comCall(dlg, 10, uintptr(unsafe.Pointer(&flags))); failed(hr) {
		return "", errors.New("读取目录选择器设置失败")
	}
	if hr = comCall(dlg, 9, uintptr(flags|0x20|0x40|0x800)); failed(hr) {
		return "", errors.New("设置目录选择器失败")
	}
	title := utf16Ptr("选择角色图片总文件夹")
	comCall(dlg, 17, uintptr(unsafe.Pointer(title)))
	runtime.KeepAlive(title)
	if hr = comCall(dlg, 3, owner); uint32(hr) == 0x800704C7 {
		return "", nil
	} else if failed(hr) {
		return "", fmt.Errorf("打开目录选择器失败 (0x%08X)", uint32(hr))
	}
	var item uintptr
	if hr = comCall(dlg, 20, uintptr(unsafe.Pointer(&item))); failed(hr) || item == 0 {
		return "", errors.New("读取所选文件夹失败")
	}
	defer comCall(item, 2)
	var name *uint16
	if hr = comCall(item, 5, 0x80058000, uintptr(unsafe.Pointer(&name))); failed(hr) || name == nil {
		return "", errors.New("读取文件夹路径失败")
	}
	defer ole32.NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(name)))
	var chars []uint16
	for i := uintptr(0); i < 32768; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(name), i*2))
		if c == 0 {
			break
		}
		chars = append(chars, c)
	}
	return syscall.UTF16ToString(chars), nil
}
