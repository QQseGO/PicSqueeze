package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"picsqueeze/internal/codec"
)

type startRequest struct {
	Quality   int    `json:"quality"`
	PNGMode   string `json:"pngMode"`
	PNGToJPEG bool   `json:"pngToJpeg"`
}

// Start launches a batch. If every task already has a result, Start
// re-compresses the whole list; otherwise it processes only tasks that are not
// done. Output names are always fresh, so a previous result is never replaced.
func (a *App) Start(req startRequest) error {
	level, ok := pngLevel(req.PNGMode)
	if !ok {
		return errors.New("PNG 压缩模式无效")
	}
	if req.Quality < minJPEGQuality || req.Quality > maxJPEGQuality {
		return fmt.Errorf("JPEG 质量需在 %d-%d 之间，收到 %d", minJPEGQuality, maxJPEGQuality, req.Quality)
	}
	// PNG stays lossless unless PNGToJPEG is enabled for opaque photo-like PNGs.
	// JPEG tries a free NVJPEG/oneVPL slot and falls back to TurboJPEG.
	opts := codec.Options{
		JPEGQuality:  req.Quality,
		PNGLevel:     level,
		HardwareJPEG: true,
		PNGToJPEG:    req.PNGToJPEG,
	}

	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return errBusy
	}
	if len(a.tasks) == 0 {
		a.mu.Unlock()
		return errors.New("请先添加 JPG 或 PNG 图片")
	}
	outputDir := a.outputDir
	if outputDir == "" {
		a.mu.Unlock()
		return errors.New("请先选择输出文件夹")
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("无法创建输出文件夹: %w", err)
	}
	if info, err := os.Stat(outputDir); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("无法访问输出文件夹: %w", err)
	} else if !info.IsDir() {
		a.mu.Unlock()
		return errors.New("输出位置不是文件夹")
	}

	allDone := true
	for _, t := range a.tasks {
		if t.Status != "done" {
			allDone = false
			break
		}
	}
	selected := make([]*Task, 0, len(a.tasks))
	for _, t := range a.tasks {
		if !allDone && t.Status == "done" {
			continue
		}
		t.Status = "queued"
		t.Stage = "等待压缩"
		t.Error = ""
		t.ElapsedMs = 0
		t.CompletedRun = 0
		if allDone {
			// The previous output file stays on disk, but this task will point at
			// its new output when the run finishes. Clear stale result metadata.
			t.OutputPath = ""
			t.OutputFormat = ""
			t.OutputSize = 0
			t.Width = 0
			t.Height = 0
			t.KeptOriginal = false
			t.Version++
		}
		selected = append(selected, t)
	}
	if len(selected) == 0 {
		a.mu.Unlock()
		return errors.New("没有需要压缩的图片")
	}

	a.settings.Quality = req.Quality
	a.settings.PNGMode = req.PNGMode
	a.settings.PNGToJPEG = req.PNGToJPEG
	settings := a.settings
	a.runID++
	a.runTotal = len(selected)
	a.runFinished = 0
	for _, t := range selected {
		t.CurrentRun = a.runID
	}
	a.finishedRunID = 0
	a.busy = true
	a.cancelRequested = false
	a.runCancelled = false
	a.runStarted = time.Now()
	a.runEnded = time.Time{}
	a.runDoneInput = 0
	a.reserved = make(map[string]string)
	a.nextSuffix = make(map[string]int)
	a.createdDirs = map[string]bool{strings.ToLower(filepath.Clean(outputDir)): true}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.mu.Unlock()

	_ = saveSettings(a.settingsPath, settings)
	a.clearOutputThumbCache()
	a.releaseLiveResources()
	go a.run(ctx, cancel, selected, opts)
	return nil
}

func (a *App) run(ctx context.Context, cancel context.CancelFunc, selected []*Task, opts codec.Options) {
	defer cancel()
	gate := newMemGate(ctx, a.memBudget)
	jobs := make(chan *Task)
	workers := a.workers
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := codec.NewWorker()
			if err != nil {
				for task := range jobs {
					a.markFailed(task, fmt.Errorf("初始化编解码器失败: %w", err), time.Now())
				}
				return
			}
			defer w.Close()
			for task := range jobs {
				a.processOne(ctx, w, gate, task, opts)
			}
		}()
	}
	for _, t := range selected {
		jobs <- t
	}
	close(jobs)
	wg.Wait()
	a.finishRun()
}

func (a *App) finishRun() {
	a.mu.Lock()
	a.runEnded = time.Now()
	for _, t := range a.tasks {
		if t.Status != "queued" && t.Status != "running" {
			continue
		}
		if a.runCancelled {
			t.Status = "cancelled"
			t.Stage = ""
			t.Error = ""
		} else {
			t.Status = "error"
			t.Stage = ""
			t.Error = "任务意外中止，请重试"
		}
		t.Version++
		a.countRunCompletionLocked(t)
	}
	a.busy = false
	a.cancelRequested = false
	a.cancel = nil
	a.reserved = nil
	a.nextSuffix = nil
	a.createdDirs = nil
	a.finishedRunID = a.runID
	a.mu.Unlock()
	codec.ReleaseGPUScratch()
}

// countRunCompletionLocked advances the current run's progress exactly once
// per selected task, regardless of how that task ended.
func (a *App) countRunCompletionLocked(t *Task) {
	if t.CurrentRun != a.runID || t.CountedRun == a.runID {
		return
	}
	t.CountedRun = a.runID
	if a.runFinished < a.runTotal {
		a.runFinished++
	}
}

// Cancel stops pending work. Tasks already encoding are allowed to finish and
// save their valid output; queued tasks become "cancelled".
func (a *App) Cancel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.busy || a.cancelRequested {
		return
	}
	a.cancelRequested = true
	a.runCancelled = true
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *App) setStage(t *Task, runID int64, stage string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runID != runID || a.byID[t.ID] != t || t.Status != "running" {
		return
	}
	t.Stage = stage
}

func (a *App) processOne(ctx context.Context, w *codec.Worker, gate *memGate, t *Task, opts codec.Options) {
	if ctx.Err() != nil {
		a.markCancelled(t)
		return
	}
	a.mu.Lock()
	src, format, size, runID := t.SourcePath, t.Format, t.Size, a.runID
	t.Status = "running"
	t.Stage = "读取原图"
	t.Error = ""
	a.mu.Unlock()
	started := time.Now()

	data, err := os.ReadFile(src)
	if err != nil {
		a.markFailed(t, fmt.Errorf("读取原图失败: %w", err), started)
		return
	}
	if ctx.Err() != nil {
		a.markCancelled(t)
		return
	}
	a.setStage(t, runID, "解码并压缩")
	info, err := w.Probe(data)
	if err != nil {
		a.markFailed(t, friendlyCodecError(err), started)
		return
	}
	defer w.ClearProbe()
	if ctx.Err() != nil {
		a.markCancelled(t)
		return
	}
	weight := info.EstimatedMemory(len(data))
	if weight > gate.capacity {
		a.markFailed(t, fmt.Errorf("图片过大：处理约需 %.0f MB 内存，超过当前安全上限；请在内存更充足的电脑上处理", float64(weight)/(1<<20)), started)
		return
	}
	if !gate.Acquire(ctx, weight) {
		a.markCancelled(t)
		return
	}
	defer gate.Release(weight)

	// Once a task holds a memory slot it is committed to finishing. This makes
	// cancel deterministic: in-flight files complete and queued files do not.
	res, err := w.CompressWithInfo(data, format, opts, info)
	if err != nil {
		a.markFailed(t, friendlyCodecError(err), started)
		return
	}
	outData, keptOriginal := codec.SmallestOriginal(data, res.Data)
	outFormat := res.Format
	if keptOriginal {
		outFormat = format
	}
	outputPath, err := a.writeOutput(t, outFormat, outData, runID)
	if err != nil {
		a.markFailed(t, err, started)
		return
	}
	elapsedMs := float64(time.Since(started).Microseconds()) / 1000

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runID != runID || a.byID[t.ID] != t {
		return
	}
	t.Status = "done"
	t.Stage = ""
	t.Error = ""
	t.OutputPath = outputPath
	t.OutputFormat = outFormat
	t.OutputSize = int64(len(outData))
	t.Width = res.Width
	t.Height = res.Height
	t.KeptOriginal = keptOriginal
	t.ElapsedMs = elapsedMs
	t.Version++
	t.CompletedRun = runID
	a.countRunCompletionLocked(t)
	a.runDoneInput += size
}

func friendlyCodecError(err error) error {
	switch {
	case errors.Is(err, codec.ErrAnimatedPNG):
		return errors.New("APNG 动图不受支持，文件未改动")
	case errors.Is(err, codec.ErrUnsupported):
		return errors.New("不是有效的 JPG 或 PNG 图片")
	case errors.Is(err, codec.ErrTooLarge):
		return err
	default:
		return fmt.Errorf("压缩失败: %w", err)
	}
}

func (a *App) markFailed(t *Task, err error, started time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byID[t.ID] != t {
		return
	}
	t.Status = "error"
	t.Stage = ""
	t.Error = err.Error()
	t.OutputPath = ""
	t.OutputFormat = ""
	t.OutputSize = 0
	t.Width = 0
	t.Height = 0
	t.KeptOriginal = false
	t.ElapsedMs = float64(time.Since(started).Microseconds()) / 1000
	t.Version++
	a.countRunCompletionLocked(t)
}

func (a *App) markCancelled(t *Task) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byID[t.ID] != t {
		return
	}
	if t.Status == "done" || t.Status == "error" {
		return
	}
	t.Status = "cancelled"
	t.Stage = ""
	t.Error = ""
	t.OutputPath = ""
	t.OutputFormat = ""
	t.OutputSize = 0
	t.Width = 0
	t.Height = 0
	t.KeptOriginal = false
	t.Version++
	a.countRunCompletionLocked(t)
}

// reserveOutput claims a fresh, non-existing destination name without holding
// App.mu across filesystem calls. Per-run sequence hints keep colliding names
// and re-runs O(1) amortized instead of re-scanning from _1 on every file.
// Existing files are never overwritten, including the input file itself or
// outputs from an earlier run.
func (a *App) reserveOutput(t *Task, format codec.Format) (string, error) {
	ext := ".jpg"
	if format == codec.FormatPNG {
		ext = ".png"
	} else if format == codec.FormatHEIC {
		ext = ".heic"
	}
	base := strings.TrimSuffix(t.Name, filepath.Ext(t.Name))
	if base == "" {
		base = "image"
	}

	a.mu.Lock()
	dir := filepath.Join(a.outputDir, filepath.FromSlash(t.RelDir))
	dirKey := strings.ToLower(filepath.Clean(dir))
	seqKey := dirKey + "\x00" + strings.ToLower(base) + "\x00" + ext
	a.mu.Unlock()

	for {
		a.mu.Lock()
		if a.reserved == nil {
			a.reserved = make(map[string]string)
		}
		if a.nextSuffix == nil {
			a.nextSuffix = make(map[string]int)
		}
		n := a.nextSuffix[seqKey]
		if n < 1 {
			n = 1
		}
		var path, key string
		for ; n <= 100000; n++ {
			name := base + ext
			if n > 1 {
				name = fmt.Sprintf("%s_%d%s", base, n, ext)
			}
			cand := filepath.Join(dir, name)
			candKey := strings.ToLower(filepath.Clean(cand))
			if _, used := a.reserved[candKey]; used {
				continue
			}
			path, key = cand, candKey
			a.nextSuffix[seqKey] = n + 1
			a.reserved[key] = t.ID
			break
		}
		a.mu.Unlock()

		if path == "" {
			return "", errors.New("同名文件过多")
		}
		_, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return path, nil
		}
		a.mu.Lock()
		if a.reserved[key] == t.ID {
			delete(a.reserved, key)
		}
		a.mu.Unlock()
		if err != nil {
			return "", err
		}
	}
}

func (a *App) ensureDir(dir string) error {
	key := strings.ToLower(filepath.Clean(dir))
	a.mu.Lock()
	if a.createdDirs != nil && a.createdDirs[key] {
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	a.mu.Lock()
	if a.createdDirs != nil {
		a.createdDirs[key] = true
	}
	a.mu.Unlock()
	return nil
}

// writeOutput writes one fresh result. A name chosen by reserveOutput can be
// claimed by another PicSqueeze instance before this process renames its temp
// file. MoveFile without REPLACE_EXISTING makes that collision detectable
// instead of silently overwriting the other instance's output; on a collision
// we claim the next fresh name and retry.
func (a *App) writeOutput(t *Task, format codec.Format, data []byte, runID int64) (string, error) {
	for attempt := 0; attempt < 1000; attempt++ {
		path, err := a.reserveOutput(t, format)
		if err != nil {
			return "", fmt.Errorf("无法确定输出文件名: %w", err)
		}
		a.setStage(t, runID, "写入文件")
		if err := a.ensureDir(filepath.Dir(path)); err != nil {
			a.releaseReserved(path, t.ID)
			return "", fmt.Errorf("写入输出文件失败: %w", err)
		}
		err = writeFileAtomic(path, data)
		if err == nil {
			return path, nil
		}
		a.releaseReserved(path, t.ID)
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("写入输出文件失败: %w", err)
		}
	}
	return "", errors.New("写入输出文件失败: 同名文件过多")
}

func (a *App) releaseReserved(path, taskID string) {
	key := strings.ToLower(filepath.Clean(path))
	a.mu.Lock()
	if a.reserved != nil && a.reserved[key] == taskID {
		delete(a.reserved, key)
	}
	a.mu.Unlock()
}

// writeFileAtomic writes data to a sibling temp file and moves it into place.
// The destination must not exist: os.Rename replaces an existing file on
// Windows, so the final step uses MoveFile, which fails instead. The temp file
// is fully written before the move, so no partial destination is left behind.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".picsqueeze-*.tmp")
	if os.IsNotExist(err) {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return mkErr
		}
		tmp, err = os.CreateTemp(dir, ".picsqueeze-*.tmp")
	}
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	written, err := tmp.Write(data)
	if err != nil {
		cleanup()
		return err
	}
	if written != len(data) {
		cleanup()
		return io.ErrShortWrite
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	from, fromErr := windows.UTF16PtrFromString(tmpName)
	to, toErr := windows.UTF16PtrFromString(path)
	if fromErr != nil || toErr != nil {
		_ = os.Remove(tmpName)
		if fromErr != nil {
			return fromErr
		}
		return toErr
	}
	if err := windows.MoveFile(from, to); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// memGate is a cancellable weighted semaphore implemented with a broadcast
// channel. Waiters never miss a wakeup because checking state and capturing the
// notification channel happen under the same lock.
type memGate struct {
	mu       sync.Mutex
	capacity int64
	used     int64
	changed  chan struct{}
}

func newMemGate(ctx context.Context, capacity int64) *memGate {
	if capacity < 1 {
		capacity = 1
	}
	return &memGate{capacity: capacity, changed: make(chan struct{})}
}

func (g *memGate) Acquire(ctx context.Context, weight int64) bool {
	if weight < 1 {
		weight = 1
	}
	for {
		g.mu.Lock()
		if ctx.Err() != nil {
			g.mu.Unlock()
			return false
		}
		if g.used+weight <= g.capacity {
			g.used += weight
			g.mu.Unlock()
			return true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (g *memGate) Release(weight int64) {
	if weight < 1 {
		weight = 1
	}
	g.mu.Lock()
	g.used -= weight
	if g.used < 0 {
		g.used = 0
	}
	close(g.changed)
	g.changed = make(chan struct{})
	g.mu.Unlock()
}
