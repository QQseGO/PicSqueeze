package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	webview "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"

	"picsqueeze/internal/codec"
)

func main() {
	// Declare per-monitor DPI awareness before any window is created so the
	// WebView2 UI is crisp at Windows 11's common 125-200% scaling levels.
	dpiAware := syscall.NewLazyDLL("user32.dll").NewProc("SetProcessDPIAware")
	_, _, _ = dpiAware.Call()

	if err := codec.Init(); err != nil {
		nativeMessageBox("PicSqueeze 无法启动", "无法加载图像编解码组件：\n\n"+err.Error(), true)
		return
	}
	version, err := webviewloader.GetInstalledVersion()
	if err != nil || version == "" {
		nativeMessageBox(
			"PicSqueeze 需要 Microsoft Edge WebView2 Runtime",
			"Windows 11 通常已自带 WebView2 Runtime。\n\n请安装或修复 Microsoft Edge WebView2 Runtime 后重新打开 PicSqueeze。\n\nhttps://developer.microsoft.com/microsoft-edge/webview2/",
			true,
		)
		return
	}

	app := NewApp()
	defer app.Close()
	token := newToken()
	server, pageURL, err := startLocalServer(app, token)
	if err != nil {
		nativeMessageBox("PicSqueeze 无法启动", "无法启动本地界面服务：\n\n"+err.Error(), true)
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()

	webviewData := filepath.Join(app.dataDir, "WebView2")
	if err := os.MkdirAll(webviewData, 0o700); err != nil {
		nativeMessageBox("PicSqueeze 无法启动", "无法创建界面数据文件夹：\n\n"+err.Error(), true)
		return
	}
	w := webview.NewWithOptions(webview.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  webviewData,
		WindowOptions: webview.WindowOptions{
			Title:  "PicSqueeze 瞬压",
			Width:  1380,
			Height: 900,
			Center: true,
		},
	})
	if w == nil {
		nativeMessageBox("PicSqueeze 无法启动", "无法创建 WebView2 窗口。\n请确认 Microsoft Edge WebView2 Runtime 已正确安装。", true)
		return
	}
	defer w.Destroy()
	app.setOwner(uintptr(w.Window()))

	// Bindings must be installed before navigation so the page sees them as soon
	// as its scripts run. All three calls are thin wrappers around App methods.
	for _, binding := range []struct {
		name string
		fn   any
	}{
		{"psBootstrap", app.Bootstrap},
		{"psState", app.State},
		{"psInvoke", app.Invoke},
	} {
		if err := w.Bind(binding.name, binding.fn); err != nil {
			nativeMessageBox("PicSqueeze 无法启动", fmt.Sprintf("无法初始化界面操作 %s：\n\n%v", binding.name, err), true)
			return
		}
	}
	w.SetSize(1040, 700, webview.HintMin)
	w.Navigate(pageURL)
	w.Run()
}
