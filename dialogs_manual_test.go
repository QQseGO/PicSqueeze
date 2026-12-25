package main

import (
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var testDialogEnumCallback = windows.NewCallback(func(hwnd, _ uintptr) uintptr {
	user32 := syscall.NewLazyDLL("user32.dll")
	var pid uint32
	pidProc := user32.NewProc("GetWindowThreadProcessId")
	visibleProc := user32.NewProc("IsWindowVisible")
	pidProc.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	visible, _, _ := visibleProc.Call(hwnd)
	if pid == uint32(os.Getpid()) && visible != 0 && hwnd != testDialogExcluded {
		testDialogFound = hwnd
		return 0
	}
	return 1
})

var (
	testDialogFound    uintptr
	testDialogExcluded uintptr
)

// findOwnedDialog returns the first visible top-level window owned by this test
// process, skipping the console window when it belongs to the same process.
func findOwnedDialog() uintptr {
	testDialogFound = 0
	enumProc := syscall.NewLazyDLL("user32.dll").NewProc("EnumWindows")
	enumProc.Call(testDialogEnumCallback, 0)
	return testDialogFound
}

// TestNativeDialogsOpenAndCancel exercises the Win32 dialog structs without
// needing a human. It opens each dialog, finds our process's modal window, and
// asks it to close. Gated because it briefly shows real dialogs and needs an
// interactive Windows desktop.
func TestNativeDialogsOpenAndCancel(t *testing.T) {
	if os.Getenv("PICSQUEEZE_DIALOG_TEST") != "1" {
		t.Skip("set PICSQUEEZE_DIALOG_TEST=1 on an interactive desktop to run")
	}
	user32 := syscall.NewLazyDLL("user32.dll")
	postMessage := user32.NewProc("PostMessageW")
	// Do not close a console window if the test runner attached one to us.
	if hwnd, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow").Call(); hwnd != 0 {
		var pid uint32
		user32.NewProc("GetWindowThreadProcessId").Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == uint32(os.Getpid()) {
			testDialogExcluded = hwnd
		}
	}
	const wmClose = 0x0010

	closer := func(done chan<- struct{}) {
		defer close(done)
		for i := 0; i < 240; i++ {
			if hwnd := findOwnedDialog(); hwnd != 0 {
				time.Sleep(180 * time.Millisecond)
				postMessage.Call(hwnd, wmClose, 0, 0)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	t.Run("files", func(t *testing.T) {
		done := make(chan struct{})
		go closer(done)
		paths, err := pickImageFiles(testDialogExcluded, picturesDir())
		if err != nil {
			t.Fatalf("pickImageFiles returned error: %v", err)
		}
		if len(paths) != 0 {
			t.Fatalf("cancelled dialog returned paths: %v", paths)
		}
		<-done
	})

	t.Run("folder", func(t *testing.T) {
		done := make(chan struct{})
		go closer(done)
		path, err := pickFolder(testDialogExcluded, "PicSqueeze 文件夹对话框测试")
		if err != nil {
			t.Fatalf("pickFolder returned error: %v", err)
		}
		if path != "" {
			t.Fatalf("cancelled dialog returned path: %q", path)
		}
		<-done
	})
}
