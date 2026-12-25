package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	comdlg32             = syscall.NewLazyDLL("comdlg32.dll")
	getOpenFileNameW     = comdlg32.NewProc("GetOpenFileNameW")
	commDlgExtendedError = comdlg32.NewProc("CommDlgExtendedError")
	shell32              = syscall.NewLazyDLL("shell32.dll")
	shBrowseForFolderW   = shell32.NewProc("SHBrowseForFolderW")
	shGetPathFromIDListW = shell32.NewProc("SHGetPathFromIDListW")
	shellExecuteW        = shell32.NewProc("ShellExecuteW")
	user32               = syscall.NewLazyDLL("user32.dll")
	messageBoxW          = user32.NewProc("MessageBoxW")
)

// openFileName is OPENFILENAMEW from commdlg.h, Windows x64 layout.
type openFileName struct {
	structSize    uint32
	owner         uintptr
	instance      uintptr
	filter        *uint16
	customFilter  *uint16
	maxCustFilter uint32
	filterIndex   uint32
	file          *uint16
	maxFile       uint32
	fileTitle     *uint16
	maxFileTitle  uint32
	initialDir    *uint16
	title         *uint16
	flags         uint32
	fileOffset    uint16
	fileExtension uint16
	defaultExt    *uint16
	custData      uintptr
	hook          uintptr
	templateName  *uint16
	pvReserved    unsafe.Pointer
	dwReserved    uint32
	flagsEx       uint32
}

const (
	ofnAllowMultiSelect = 0x00000200
	ofnExplorer         = 0x00080000
	ofnFileMustExist    = 0x00001000
	ofnPathMustExist    = 0x00000800
	ofnNoChangeDir      = 0x00000008
	ofnHideReadOnly     = 0x00000004
	ofnNoDereference    = 0x00100000
)

// pickImageFiles opens the Windows common file dialog. A nil slice and nil
// error means the user cancelled. It must be called on a thread that can run a
// modal dialog; go-webview2 invokes bindings on its WebView2 message thread.
func pickImageFiles(owner uintptr, initialDir string) ([]string, error) {
	filter := make([]uint16, 0, 160)
	for _, part := range []string{
		"图片 (*.jpg;*.jpeg;*.png;*.heic;*.heif)", "*.jpg;*.jpeg;*.png;*.heic;*.heif",
		"所有文件 (*.*)", "*.*",
	} {
		u, _ := windows.UTF16FromString(part)
		filter = append(filter, u[:len(u)-1]...) // drop this part's terminator
		filter = append(filter, 0)
	}
	filter = append(filter, 0) // terminate the filter list
	title, _ := windows.UTF16PtrFromString("选择要压缩的图片")
	var initDir *uint16
	if initialDir != "" {
		initDir, _ = windows.UTF16PtrFromString(initialDir)
	}
	const maxChars = 65536
	buf := make([]uint16, maxChars)
	ofn := openFileName{
		structSize:  uint32(unsafe.Sizeof(openFileName{})),
		owner:       owner,
		filter:      &filter[0],
		filterIndex: 1,
		file:        &buf[0],
		maxFile:     maxChars,
		initialDir:  initDir,
		title:       title,
		flags:       ofnAllowMultiSelect | ofnExplorer | ofnFileMustExist | ofnPathMustExist | ofnNoChangeDir | ofnHideReadOnly | ofnNoDereference,
		defaultExt:  nil,
	}
	r, _, _ := getOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
	if r == 0 {
		code, _, _ := commDlgExtendedError.Call()
		if code == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("文件选择框出错 (0x%X)", code)
	}
	return parseMultiSelect(buf), nil
}

func parseMultiSelect(buf []uint16) []string {
	// The buffer is a NUL-separated list ending in an empty string.
	var parts []string
	start := 0
	for i, v := range buf {
		if v != 0 {
			continue
		}
		if i > start {
			parts = append(parts, windows.UTF16ToString(buf[start:i]))
		}
		start = i + 1
		if len(parts) > 0 && i+1 < len(buf) && buf[i+1] == 0 {
			break
		}
		if i == len(buf)-1 {
			break
		}
	}
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 {
		return []string{parts[0]}
	}
	dir := parts[0]
	out := make([]string, 0, len(parts)-1)
	for _, name := range parts[1:] {
		out = append(out, dir+`\`+name)
	}
	return out
}

type browseInfoW struct {
	owner       uintptr
	root        uintptr
	displayName *uint16
	title       *uint16
	flags       uint32
	_           uint32
	callback    uintptr
	lParam      uintptr
	image       int32
	_           uint32
}

const (
	bifReturnOnlyFSDirs = 0x00000001
	bifNewDialogStyle   = 0x00000040
	bifEditBox          = 0x00000010
)

// pickFolder opens the classic resizable Windows folder chooser. A blank string
// and nil error means the user cancelled.
func pickFolder(owner uintptr, titleText string) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE)
	if hr == nil || errors.Is(hr, syscall.Errno(1)) {
		defer windows.CoUninitialize()
	}
	title, _ := windows.UTF16PtrFromString(titleText)
	display := make([]uint16, 260)
	info := browseInfoW{
		owner:       owner,
		displayName: &display[0],
		title:       title,
		flags:       bifReturnOnlyFSDirs | bifNewDialogStyle | bifEditBox,
	}
	pidl, _, _ := shBrowseForFolderW.Call(uintptr(unsafe.Pointer(&info)))
	if pidl == 0 {
		return "", nil
	}
	defer windows.CoTaskMemFree(cPointer(pidl))
	pathBuf := make([]uint16, 32768)
	ok, _, _ := shGetPathFromIDListW.Call(pidl, uintptr(unsafe.Pointer(&pathBuf[0])))
	if ok == 0 {
		return "", errors.New("无法读取所选文件夹路径")
	}
	return windows.UTF16ToString(pathBuf), nil
}

func cPointer(ptr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&ptr))
}

// openFolder opens a directory in Explorer. It creates the directory if needed.
func openFolder(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("open")
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	r, _, _ := shellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), 0, 0, 1)
	if r <= 32 {
		return fmt.Errorf("无法打开资源管理器 (错误码 %d)", r)
	}
	return nil
}

// revealFile selects one file in Explorer.
func revealFile(path string) error {
	verb, _ := windows.UTF16PtrFromString("open")
	app, _ := windows.UTF16PtrFromString("explorer.exe")
	params, err := windows.UTF16PtrFromString(`/select,"` + path + `"`)
	if err != nil {
		return err
	}
	r, _, _ := shellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(app)), uintptr(unsafe.Pointer(params)), 0, 1)
	if r <= 32 {
		return fmt.Errorf("无法打开资源管理器 (错误码 %d)", r)
	}
	return nil
}

func nativeMessageBox(title, text string, errorIcon bool) {
	titlePtr, _ := windows.UTF16PtrFromString(title)
	textPtr, _ := windows.UTF16PtrFromString(text)
	flags := uintptr(0x00000000) // MB_OK
	if errorIcon {
		flags |= 0x00000010 // MB_ICONERROR
	}
	messageBoxW.Call(0, uintptr(unsafe.Pointer(textPtr)), uintptr(unsafe.Pointer(titlePtr)), flags)
}
