package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"picsqueeze/internal/codec"
)

//go:embed assets/*
var embeddedAssets embed.FS

func newToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		// randomID has a time-based fallback; combine values so startup still works.
		return randomID() + randomID() + randomID()
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func tokenMatches(r *http.Request, token string) bool {
	supplied := r.Header.Get("X-PicSqueeze-Token")
	if supplied == "" {
		supplied = r.URL.Query().Get("t")
	}
	return len(supplied) == len(token) && subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) == 1
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func newHTTPHandler(app *App, token string) http.Handler {
	assetFS, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(assetFS))
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if !tokenMatches(r, token) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		index, err := fs.ReadFile(assetFS, "index.html")
		if err != nil {
			http.Error(w, "UI missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	})
	mux.Handle("/assets/", http.StripPrefix("/assets/", fileServer))

	mux.HandleFunc("/api/preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !tokenMatches(r, token) {
			http.NotFound(w, r)
			return
		}
		path, format, err := app.previewFile(r.URL.Query().Get("id"), r.URL.Query().Get("kind"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if format == codec.FormatHEIC {
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				http.NotFound(w, r)
				return
			}
			jpegBytes, convErr := codec.DecodeHEICPreview(data, 2560, 90)
			if convErr != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, convErr.Error())
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Disposition", "inline")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegBytes)))
			_, _ = w.Write(jpegBytes)
			return
		}
		f, err := os.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		contentType := "image/jpeg"
		if format == codec.FormatPNG {
			contentType = "image/png"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", "inline")
		http.ServeContent(w, r, filepath.Base(path), info.ModTime(), f)
	})

	mux.HandleFunc("/api/live-preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !tokenMatches(r, token) {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodDelete {
			seq := app.liveSeq.Load()
			app.releaseLiveResourcesIfSeq(seq)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		q := r.URL.Query()
		id := q.Get("id")
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "无效的图片编号")
			return
		}
		quality, err := strconv.Atoi(q.Get("q"))
		if err != nil || quality < minJPEGQuality || quality > maxJPEGQuality {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("JPEG 质量需在 %d-%d 之间", minJPEGQuality, maxJPEGQuality))
			return
		}
		pngMode := q.Get("pngMode")
		level, ok := pngLevel(pngMode)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "PNG 压缩模式无效")
			return
		}
		pngToJpeg := q.Get("pngToJpeg") == "1" || q.Get("pngToJpeg") == "true"

		res, err := app.livePreview(r.Context(), id, codec.Options{
			JPEGQuality:  quality,
			PNGLevel:     level,
			HardwareJPEG: true,
			PNGToJPEG:    pngToJpeg,
		}, pngMode)
		if err != nil {
			switch {
			case errors.Is(err, context.Canceled):
				return
			case errors.Is(err, errBusy):
				writeJSONError(w, http.StatusConflict, err.Error())
			case errors.Is(err, errLiveNotFound):
				http.NotFound(w, r)
			default:
				writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
			}
			return
		}

		contentType := "image/jpeg"
		if res.format == codec.FormatPNG {
			contentType = "image/png"
		}
		kept := "0"
		if res.keptOriginal {
			kept = "1"
		}
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Content-Disposition", "inline")
		h.Set("Content-Length", strconv.Itoa(len(res.data)))
		h.Set("X-Preview-Size", strconv.Itoa(len(res.data)))
		h.Set("X-Preview-Orig-Size", strconv.FormatInt(res.origSize, 10))
		h.Set("X-Preview-Format", string(res.format))
		h.Set("X-Preview-Source-Format", string(res.sourceFormat))
		h.Set("X-Preview-Width", strconv.Itoa(res.width))
		h.Set("X-Preview-Height", strconv.Itoa(res.height))
		h.Set("X-Preview-Kept-Original", kept)
		h.Set("X-Preview-Elapsed-Ms", fmt.Sprintf("%.1f", res.elapsedMs))
		_, _ = w.Write(res.data)
	})

	mux.HandleFunc("/api/thumb", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !tokenMatches(r, token) {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		version, _ := strconv.ParseInt(q.Get("v"), 10, 64)
		thumb, err := app.thumbnail(q.Get("id"), q.Get("kind"), version)
		if err != nil {
			http.Error(w, "thumbnail unavailable", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(thumb)
	})

	mux.HandleFunc("/api/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !tokenMatches(r, token) {
			http.NotFound(w, r)
			return
		}
		app.handleUpload(w, r)
	})
	return withSecurityHeaders(mux)
}

func startLocalServer(app *App, token string) (*http.Server, string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	server := &http.Server{
		Handler:           newHTTPHandler(app, token),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		_ = server.Serve(listener)
	}()
	pageURL := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", listener.Addr().(*net.TCPAddr).Port, url.QueryEscape(token))
	return server, pageURL, nil
}

var errLiveNotFound = errors.New("task not found")

const maxLivePreviewCacheBytes = 32 << 20

// livePreview compresses a single task image purely in memory so users can
// inspect real quality and predicted output size before running a batch.
// Lock order is strictly liveMu -> mu.
func (a *App) livePreview(ctx context.Context, id string, opts codec.Options, pngMode string) (*livePreviewResult, error) {
	if ctx.Err() != nil {
		return nil, context.Canceled
	}
	a.liveSeq.Add(1)
	a.liveMu.Lock()
	defer a.liveMu.Unlock()
	if ctx.Err() != nil {
		return nil, context.Canceled
	}

	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return nil, errBusy
	}
	t, ok := a.byID[id]
	if !ok {
		a.mu.Unlock()
		return nil, errLiveNotFound
	}
	src, format, memBudget := t.SourcePath, t.Format, a.memBudget
	a.mu.Unlock()

	pngToJpegFlag := "0"
	if opts.PNGToJPEG {
		pngToJpegFlag = "1"
	}
	cacheKey := fmt.Sprintf("%s|%s|%d|%s|%s", id, src, opts.JPEGQuality, pngMode, pngToJpegFlag)
	if a.liveCacheResult != nil && a.liveCacheKey == cacheKey {
		return a.liveCacheResult, nil
	}

	if a.liveWorker == nil {
		w, err := codec.NewWorker()
		if err != nil {
			return nil, fmt.Errorf("初始化编解码器失败: %w", err)
		}
		a.liveWorker = w
	}
	started := time.Now()
	data, err := os.ReadFile(src)
	if err != nil {
		return nil, fmt.Errorf("读取原图失败: %w", err)
	}
	if ctx.Err() != nil {
		return nil, context.Canceled
	}
	info, err := a.liveWorker.Probe(data)
	if err != nil {
		return nil, friendlyCodecError(err)
	}
	defer a.liveWorker.ClearProbe()
	if weight := info.EstimatedMemory(len(data)); weight > memBudget {
		return nil, fmt.Errorf("图片过大：处理约需 %.0f MB 内存，超过当前安全上限", float64(weight)/(1<<20))
	}
	if ctx.Err() != nil {
		return nil, context.Canceled
	}
	res, err := a.liveWorker.CompressWithInfo(data, format, opts, info)
	if err != nil {
		return nil, friendlyCodecError(err)
	}
	outData, keptOriginal := codec.SmallestOriginal(data, res.Data)
	outFormat := res.Format
	if keptOriginal {
		outFormat = format
	}
	out := &livePreviewResult{
		data:         outData,
		format:       outFormat,
		sourceFormat: format,
		origSize:     int64(len(data)),
		width:        res.Width,
		height:       res.Height,
		keptOriginal: keptOriginal,
		elapsedMs:    float64(time.Since(started).Microseconds()) / 1000,
	}
	if len(outData) <= maxLivePreviewCacheBytes {
		a.liveCacheKey = cacheKey
		a.liveCacheResult = out
	} else {
		a.liveCacheKey = ""
		a.liveCacheResult = nil
	}
	return out, nil
}

// previewFile resolves only task-owned source or output paths. No path comes
// directly from the request.
func (a *App) previewFile(id, kind string) (string, codec.Format, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.byID[id]
	if !ok {
		return "", "", errors.New("task not found")
	}
	if kind == "out" {
		if t.Status != "done" || t.OutputPath == "" {
			return "", "", errors.New("output not ready")
		}
		outFmt := t.OutputFormat
		if outFmt == "" {
			outFmt = t.Format
		}
		return t.OutputPath, outFmt, nil
	}
	if kind != "orig" {
		return "", "", errors.New("unknown preview kind")
	}
	return t.SourcePath, t.Format, nil
}

func (a *App) thumbnail(id, kind string, version int64) ([]byte, error) {
	if kind != "orig" && kind != "out" {
		return nil, errors.New("unknown thumbnail kind")
	}
	key := "orig|" + id
	if kind == "out" {
		key = "out|" + id + "|" + strconv.FormatInt(version, 10)
	}
	a.mu.Lock()
	busy := a.busy
	a.mu.Unlock()
	a.thumbMu.Lock()
	if cached, ok := a.thumbCacheGetLocked(key); ok {
		a.thumbMu.Unlock()
		return cached, nil
	}
	if call, ok := a.thumbInflight[key]; ok {
		a.thumbMu.Unlock()
		<-call.done
		return call.result, call.err
	}
	if busy {
		// Thumbnail decoding is for display only; never let it steal CPU/memory
		// from an active compression batch. The queue retries after completion.
		a.thumbMu.Unlock()
		return nil, errors.New("compression in progress")
	}
	call := &thumbCall{done: make(chan struct{})}
	a.thumbInflight[key] = call
	a.thumbMu.Unlock()

	completed := false
	defer func() {
		if !completed {
			a.thumbMu.Lock()
			call.err = errors.New("缩略图生成异常中止")
			delete(a.thumbInflight, key)
			a.thumbMu.Unlock()
			close(call.done)
		}
	}()

	a.thumbSem <- struct{}{}
	thumb, err := func() ([]byte, error) {
		defer func() { <-a.thumbSem }()
		// Requests queued behind these two slots may have been accepted before
		// the batch started. Re-check now so they yield immediately instead of
		// decoding while compression needs the CPU.
		a.mu.Lock()
		busyNow := a.busy
		a.mu.Unlock()
		if busyNow {
			return nil, errors.New("compression in progress")
		}
		path, _, pathErr := a.previewFile(id, kind)
		if pathErr != nil {
			return nil, pathErr
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, readErr
		}
		return codec.MakeThumb(data, 176)
	}()

	a.mu.Lock()
	cacheable := false
	if err == nil {
		if t, ok := a.byID[id]; ok {
			if kind == "orig" {
				cacheable = true
			} else if kind == "out" && t.Status == "done" && t.OutputPath != "" && t.Version == version {
				cacheable = true
			}
		}
	}
	a.thumbMu.Lock()
	if cacheable {
		a.thumbCachePutLocked(key, thumb)
	}
	call.result, call.err = thumb, err
	delete(a.thumbInflight, key)
	completed = true
	a.thumbMu.Unlock()
	a.mu.Unlock()
	close(call.done)
	return thumb, err
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	name, format, err := cleanUploadName(r.URL.Query().Get("name"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	relDir, err := sanitizeRelDir(r.URL.Query().Get("rel"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "文件夹名称无效")
		return
	}
	if r.ContentLength > maxUploadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("单个拖入文件不能超过 %d MB", maxUploadBytes>>20))
		return
	}
	a.mu.Lock()
	busy := a.busy
	if busy || len(a.tasks) >= maxTasks {
		a.mu.Unlock()
		if busy {
			writeJSONError(w, http.StatusConflict, errBusy.Error())
		} else {
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("最多支持 %d 张图片，请先移除一些再添加", maxTasks))
		}
		return
	}
	inbox := a.inboxDir
	a.mu.Unlock()
	if inbox == "" {
		writeJSONError(w, http.StatusInternalServerError, "无法准备临时文件夹")
		return
	}

	tmp, err := os.CreateTemp(inbox, "upload-*.tmp")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "无法保存拖入的图片")
		return
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	limited := io.LimitReader(r.Body, maxUploadBytes+1)
	n, copyErr := io.Copy(tmp, limited)
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		cleanup()
		writeJSONError(w, http.StatusBadRequest, "读取上传文件失败")
		return
	}
	if n > maxUploadBytes {
		cleanup()
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("单个拖入文件不能超过 %d MB", maxUploadBytes>>20))
		return
	}
	if n == 0 {
		cleanup()
		writeJSONError(w, http.StatusBadRequest, "文件为空")
		return
	}
	actual, _, validateErr := validateUploadedTemp(tmpName)
	if validateErr != nil || actual != format {
		cleanup()
		writeJSONError(w, http.StatusBadRequest, "文件扩展名与实际格式不符，或不是有效的 JPG/PNG 图片")
		return
	}

	view, addErr := a.addUploadedTask(name, relDir, tmpName, format)
	if addErr != nil {
		cleanup()
		if errors.Is(addErr, errBusy) {
			writeJSONError(w, http.StatusConflict, addErr.Error())
		} else if strings.Contains(addErr.Error(), "最多支持") {
			writeJSONError(w, http.StatusConflict, addErr.Error())
		} else {
			writeJSONError(w, http.StatusInternalServerError, addErr.Error())
		}
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(view)
}

func validateUploadedTemp(path string) (codec.Format, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var header [64]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return "", 0, err
	}
	format, err := codec.DetectFormat(header[:n])
	if err != nil {
		return "", 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	return format, info.Size(), nil
}
