package main

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"picsqueeze/internal/codec"
)

const (
	maxTasks           = 2000
	maxUploadBytes     = int64(1 << 30) // 1 GiB per dropped file
	maxThumbCacheBytes = int64(32 << 20)
	appVersion         = "1.1.0"
)

var errBusy = errors.New("正在压缩图片，请稍候或先取消")

// Task is the private state for one queued image. All mutable fields are
// guarded by App.mu.
type Task struct {
	ID         string
	Name       string
	SourcePath string
	SourceKey  string
	Format     codec.Format
	RelDir     string
	Size       int64
	Uploaded   bool

	Status       string
	Stage        string
	Error        string
	OutputPath   string
	OutputFormat codec.Format
	Width        int
	Height       int
	OutputSize   int64
	KeptOriginal bool
	ElapsedMs    float64
	Version      int64
	CompletedRun int64
	CurrentRun   int64 // selected in this run
	CountedRun   int64 // completion already counted for this run
}

// TaskView is the safe, serialisable copy returned to the UI.
type TaskView struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Format       string  `json:"format"`
	RelDir       string  `json:"relDir,omitempty"`
	Size         int64   `json:"size"`
	Status       string  `json:"status"`
	Stage        string  `json:"stage,omitempty"`
	Error        string  `json:"error,omitempty"`
	OutputPath   string  `json:"outputPath,omitempty"`
	OutputName   string  `json:"outputName,omitempty"`
	OutputFormat string  `json:"outputFormat,omitempty"`
	Width        int     `json:"width,omitempty"`
	Height       int     `json:"height,omitempty"`
	OutputSize   int64   `json:"outputSize,omitempty"`
	KeptOriginal bool    `json:"keptOriginal"`
	SavedBytes   int64   `json:"savedBytes"`
	SavedPercent float64 `json:"savedPercent"`
	ElapsedMs    float64 `json:"elapsedMs,omitempty"`
	Version      int64   `json:"version"`
	CompletedRun int64   `json:"completedRun,omitempty"`
}

type Summary struct {
	Total          int     `json:"total"`
	Queued         int     `json:"queued"`
	Running        int     `json:"running"`
	Done           int     `json:"done"`
	Failed         int     `json:"failed"`
	Cancelled      int     `json:"cancelled"`
	TotalBytes     int64   `json:"totalBytes"`
	DoneInputBytes int64   `json:"doneInputBytes"`
	OutputBytes    int64   `json:"outputBytes"`
	SavedBytes     int64   `json:"savedBytes"`
	SavedPercent   float64 `json:"savedPercent"`
	KeptOriginal   int     `json:"keptOriginal"`
}

type State struct {
	Busy            bool       `json:"busy"`
	CancelRequested bool       `json:"cancelRequested"`
	Tasks           []TaskView `json:"tasks"`
	Summary         Summary    `json:"summary"`
	OutputDir       string     `json:"outputDir"`
	ElapsedMs       int64      `json:"elapsedMs"`
	ThroughputMBps  float64    `json:"throughputMBps"`
	RunID           int64      `json:"runId"`
	FinishedRunID   int64      `json:"finishedRunId"`
	RunTotal        int        `json:"runTotal"`
	RunFinished     int        `json:"runFinished"`
	Cancelled       bool       `json:"cancelled"`
}

type Bootstrap struct {
	State       State           `json:"state"`
	Quality     int             `json:"quality"`
	PNGMode     string          `json:"pngMode"`
	PNGToJPEG   bool            `json:"pngToJpeg"`
	Workers     int             `json:"workers"`
	LogicalCPUs int             `json:"logicalCpus"`
	MemoryGB    float64         `json:"memoryGB"`
	MaxTasks    int             `json:"maxTasks"`
	MaxUploadMB int             `json:"maxUploadMB"`
	MaxPixelsMP int             `json:"maxPixelsMP"`
	Version     string          `json:"version"`
	GPU         codec.GPUStatus `json:"gpu"`
}

type AddStats struct {
	Added      int
	Duplicates int
	Invalid    int
	Limit      int
}

type thumbCacheEntry struct {
	key  string
	data []byte
}

type thumbCall struct {
	done   chan struct{}
	result []byte
	err    error
}

type App struct {
	mu sync.Mutex

	tasks      []*Task
	byID       map[string]*Task
	sourceKeys map[string]string
	outputDir  string
	settings   savedSettings

	busy            bool
	cancel          context.CancelFunc
	runCancelled    bool
	cancelRequested bool
	runID           int64
	finishedRunID   int64
	runStarted      time.Time
	runEnded        time.Time
	runDoneInput    int64
	runTotal        int
	runFinished     int
	reserved        map[string]string
	nextSuffix      map[string]int
	createdDirs     map[string]bool

	workers      int
	memBudget    int64
	totalMemory  uint64
	dataDir      string
	settingsPath string
	picturesPath string
	inboxDir     string
	ownerHWND    uintptr

	thumbMu         sync.Mutex
	thumbCache      map[string]*list.Element
	thumbLRU        *list.List
	thumbCacheBytes int64
	thumbInflight   map[string]*thumbCall
	thumbSem        chan struct{}

	liveSeq         atomic.Int64
	liveMu          sync.Mutex
	liveWorker      *codec.Worker
	liveCacheKey    string
	liveCacheResult *livePreviewResult
}

type livePreviewResult struct {
	data         []byte
	format       codec.Format
	sourceFormat codec.Format
	origSize     int64
	width        int
	height       int
	keptOriginal bool
	elapsedMs    float64
}

// NewApp loads settings, prepares an isolated WebView data folder, and creates
// a per-session inbox for files dropped onto the page.
func NewApp() *App {
	codec.Init()
	dataDir := localDataDir()
	a := &App{
		byID:          make(map[string]*Task),
		sourceKeys:    make(map[string]string),
		dataDir:       dataDir,
		settingsPath:  filepath.Join(dataDir, "settings.json"),
		picturesPath:  picturesDir(),
		workers:       runtime.GOMAXPROCS(0),
		totalMemory:   totalPhysicalMemory(),
		thumbCache:    make(map[string]*list.Element),
		thumbLRU:      list.New(),
		thumbInflight: make(map[string]*thumbCall),
		thumbSem:      make(chan struct{}, 2),
	}
	if a.workers > 32 {
		a.workers = 32
	}
	if a.workers < 1 {
		a.workers = 1
	}
	a.memBudget = memoryBudget(a.totalMemory)
	a.settings = loadSettings(a.settingsPath)
	a.outputDir = a.settings.OutputDir
	a.prepareInbox()
	return a
}

func (a *App) prepareInbox() {
	inboxRoot := filepath.Join(a.dataDir, "inbox")
	if err := os.MkdirAll(inboxRoot, 0o700); err != nil {
		return
	}
	a.inboxDir = filepath.Join(inboxRoot, "session-"+randomID())
	if err := os.MkdirAll(a.inboxDir, 0o700); err != nil {
		a.inboxDir = ""
		return
	}
	// Old inbox folders are temporary sources uploaded by drag-and-drop. Keep
	// them for a week so a long-running second instance is never disturbed by a
	// new window's housekeeping; clean exits remove their own inbox immediately.
	entries, _ := os.ReadDir(inboxRoot)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == filepath.Base(a.inboxDir) {
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(inboxRoot, entry.Name()))
		}
	}
}

// Close removes this session's uploaded copies and releases the live preview
// worker. Native input files are never touched; generated outputs live outside
// this inbox.
func (a *App) Close() {
	a.releaseLiveResources()
	codec.ReleaseGPUScratch()
	if a.inboxDir != "" {
		_ = os.RemoveAll(a.inboxDir)
	}
}

func (a *App) releaseLiveResources() {
	a.liveMu.Lock()
	if a.liveWorker != nil {
		a.liveWorker.Close()
		a.liveWorker = nil
	}
	a.liveCacheKey = ""
	a.liveCacheResult = nil
	a.liveMu.Unlock()
}

func (a *App) releaseLiveResourcesIfSeq(seq int64) {
	a.liveMu.Lock()
	if a.liveSeq.Load() == seq {
		if a.liveWorker != nil {
			a.liveWorker.Close()
			a.liveWorker = nil
		}
		a.liveCacheKey = ""
		a.liveCacheResult = nil
	}
	a.liveMu.Unlock()
}

func (a *App) clearLiveCache() {
	a.liveMu.Lock()
	a.liveCacheKey = ""
	a.liveCacheResult = nil
	a.liveMu.Unlock()
}

func (a *App) setOwner(hwnd uintptr) {
	a.mu.Lock()
	a.ownerHWND = hwnd
	a.mu.Unlock()
}

func (a *App) owner() uintptr {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ownerHWND
}

func randomID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

func (a *App) Bootstrap() Bootstrap {
	gpu := codec.GPUStatusInfo()
	a.mu.Lock()
	defer a.mu.Unlock()
	return Bootstrap{
		State:       a.stateLocked(),
		Quality:     a.settings.Quality,
		PNGMode:     a.settings.PNGMode,
		PNGToJPEG:   a.settings.PNGToJPEG,
		Workers:     a.workers,
		LogicalCPUs: runtime.NumCPU(),
		MemoryGB:    float64(a.totalMemory) / (1 << 30),
		MaxTasks:    maxTasks,
		MaxUploadMB: int(maxUploadBytes / (1 << 20)),
		MaxPixelsMP: codec.MaxPixels / 1_000_000,
		Version:     appVersion,
		GPU:         gpu,
	}
}

func (a *App) State() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateLocked()
}

func (a *App) stateLocked() State {
	s := State{
		Busy:            a.busy,
		CancelRequested: a.cancelRequested,
		Tasks:           make([]TaskView, 0, len(a.tasks)),
		OutputDir:       a.outputDir,
		RunID:           a.runID,
		FinishedRunID:   a.finishedRunID,
		RunTotal:        a.runTotal,
		RunFinished:     a.runFinished,
		Cancelled:       a.runCancelled,
	}
	for _, t := range a.tasks {
		v := TaskView{
			ID: t.ID, Name: t.Name, Format: string(t.Format), RelDir: t.RelDir,
			Size: t.Size, Status: t.Status, Stage: t.Stage, Error: t.Error,
			OutputPath: t.OutputPath, Width: t.Width, Height: t.Height,
			OutputSize: t.OutputSize, KeptOriginal: t.KeptOriginal,
			ElapsedMs: t.ElapsedMs, Version: t.Version, CompletedRun: t.CompletedRun,
		}
		if t.OutputPath != "" {
			v.OutputName = filepath.Base(t.OutputPath)
		}
		if t.OutputFormat != "" {
			v.OutputFormat = string(t.OutputFormat)
		}
		if t.Status == "done" && t.Size > 0 {
			v.SavedBytes = t.Size - t.OutputSize
			v.SavedPercent = float64(v.SavedBytes) / float64(t.Size) * 100
		}
		s.Tasks = append(s.Tasks, v)
		s.Summary.Total++
		s.Summary.TotalBytes += t.Size
		switch t.Status {
		case "queued":
			s.Summary.Queued++
		case "running":
			s.Summary.Running++
		case "done":
			s.Summary.Done++
			s.Summary.DoneInputBytes += t.Size
			s.Summary.OutputBytes += t.OutputSize
			if t.KeptOriginal {
				s.Summary.KeptOriginal++
			}
		case "error":
			s.Summary.Failed++
		case "cancelled":
			s.Summary.Cancelled++
		}
	}
	if s.Summary.DoneInputBytes > 0 {
		s.Summary.SavedBytes = s.Summary.DoneInputBytes - s.Summary.OutputBytes
		s.Summary.SavedPercent = float64(s.Summary.SavedBytes) / float64(s.Summary.DoneInputBytes) * 100
	}
	if a.runID > 0 && !a.runStarted.IsZero() {
		end := time.Now()
		if !a.runEnded.IsZero() {
			end = a.runEnded
		}
		elapsed := end.Sub(a.runStarted)
		if elapsed < 0 {
			elapsed = 0
		}
		s.ElapsedMs = elapsed.Milliseconds()
		if elapsed > 0 && a.runDoneInput > 0 {
			s.ThroughputMBps = float64(a.runDoneInput) / 1_000_000 / elapsed.Seconds()
		}
	}
	return s
}

func normalizeLocalKey(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return strings.ToLower(filepath.Clean(path))
}

type addCandidate struct {
	path, name, relDir, key string
	format                  codec.Format
	size                    int64
}

func validateImageFile(path string) (codec.Format, int64, error) {
	name := filepath.Base(path)
	format, ok := codec.FormatFromName(name)
	if !ok {
		return "", 0, errors.New("不支持的格式")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("不是普通文件")
	}
	if info.Size() == 0 {
		return "", 0, errors.New("空文件")
	}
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
	actual, err := codec.DetectFormat(header[:n])
	if err != nil || actual != format {
		return "", 0, errors.New("扩展名与实际格式不符")
	}
	return format, info.Size(), nil
}

func (a *App) checkIdle() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return errBusy
	}
	return nil
}

// AddPickedFiles validates files selected through the native dialog and adds
// them to the queue. It never copies native files.
func (a *App) AddPickedFiles(paths []string) (AddStats, error) {
	stats := AddStats{}
	if err := a.checkIdle(); err != nil {
		return stats, err
	}
	var candidates []addCandidate
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			stats.Invalid++
			continue
		}
		format, size, err := validateImageFile(abs)
		if err != nil {
			stats.Invalid++
			continue
		}
		candidates = append(candidates, addCandidate{
			path: abs, name: filepath.Base(abs), relDir: "", key: normalizeLocalKey(abs),
			format: format, size: size,
		})
	}
	added, duplicates, limited, err := a.commitCandidates(candidates)
	stats.Added += added
	stats.Duplicates += duplicates
	stats.Limit += limited
	return stats, err
}

// AddFolder scans a folder tree once and adds supported images with a relative
// folder prefix so mixed-name batches stay organised in the output directory.
func (a *App) AddFolder(root string) (AddStats, error) {
	stats := AddStats{}
	if err := a.checkIdle(); err != nil {
		return stats, err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return stats, err
	}
	a.mu.Lock()
	outputDir := a.outputDir
	a.mu.Unlock()
	rootName := rootFolderName(rootAbs)
	var candidates []addCandidate
	walkErr := filepath.WalkDir(rootAbs, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			stats.Invalid++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != rootAbs && pathWithin(path, outputDir) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if _, ok := codec.FormatFromName(d.Name()); !ok {
			return nil
		}
		format, size, err := validateImageFile(path)
		if err != nil {
			stats.Invalid++
			return nil
		}
		relParent, err := filepath.Rel(rootAbs, filepath.Dir(path))
		if err != nil {
			stats.Invalid++
			return nil
		}
		relParts := []string{rootName}
		if relParent != "." && relParent != "" {
			relParts = append(relParts, strings.Split(filepath.ToSlash(relParent), "/")...)
		}
		relDir, err := sanitizeRelDir(strings.Join(relParts, "/"))
		if err != nil {
			stats.Invalid++
			return nil
		}
		candidates = append(candidates, addCandidate{
			path: path, name: d.Name(), relDir: relDir, key: normalizeLocalKey(path),
			format: format, size: size,
		})
		return nil
	})
	if walkErr != nil {
		return stats, fmt.Errorf("读取文件夹失败: %w", walkErr)
	}
	added, duplicates, limited, err := a.commitCandidates(candidates)
	stats.Added += added
	stats.Duplicates += duplicates
	stats.Limit += limited
	return stats, err
}

func (a *App) commitCandidates(candidates []addCandidate) (added, duplicates, limited int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return 0, 0, 0, errBusy
	}
	for _, c := range candidates {
		if _, exists := a.sourceKeys[c.key]; exists {
			duplicates++
			continue
		}
		if len(a.tasks) >= maxTasks {
			limited++
			continue
		}
		t := &Task{
			ID: randomID(), Name: c.name, SourcePath: c.path, SourceKey: c.key,
			Format: c.format, RelDir: c.relDir, Size: c.size,
			Status: "queued", Version: 1,
		}
		a.tasks = append(a.tasks, t)
		a.byID[t.ID] = t
		a.sourceKeys[c.key] = t.ID
		added++
	}
	return added, duplicates, limited, nil
}

func addStatsMessage(stats AddStats) string {
	if stats.Added == 0 && stats.Duplicates == 0 && stats.Invalid == 0 && stats.Limit == 0 {
		return "没有选择图片"
	}
	var parts []string
	if stats.Added > 0 {
		parts = append(parts, fmt.Sprintf("已添加 %d 张图片", stats.Added))
	}
	if stats.Duplicates > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 张已在列表中的图片", stats.Duplicates))
	}
	if stats.Invalid > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 个无效或不支持的条目", stats.Invalid))
	}
	if stats.Limit > 0 {
		parts = append(parts, fmt.Sprintf("超过 %d 张上限，%d 张未添加", maxTasks, stats.Limit))
	}
	if stats.Added == 0 {
		return strings.Join(parts, "；")
	}
	return strings.Join(parts, "；")
}

func rootFolderName(root string) string {
	base := filepath.Base(filepath.Clean(root))
	if base == "" || base == "." || base == string(filepath.Separator) || strings.Contains(base, ":") {
		return "images"
	}
	if _, err := sanitizeRelDir(base); err != nil {
		return "images"
	}
	return base
}

func pathWithin(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// sanitizeRelDir normalises a relative directory into forward-slash form and
// rejects traversal, device names, and characters Windows cannot use.
func sanitizeRelDir(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return "", nil
	}
	parts := strings.Split(rel, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if err := validatePathComponent(part); err != nil {
			return "", err
		}
		clean = append(clean, part)
	}
	if len(clean) == 0 {
		return "", nil
	}
	if len(clean) > 40 {
		return "", errors.New("文件夹层级过深")
	}
	return strings.Join(clean, "/"), nil
}

func validatePathComponent(part string) error {
	if part == "" || part == "." || part == ".." {
		return errors.New("无效的文件夹名称")
	}
	if !utf8.ValidString(part) || utf8.RuneCountInString(part) > 200 {
		return errors.New("文件夹名称无效或过长")
	}
	if strings.ContainsAny(part, `<>:"/\|?*`) || strings.ContainsRune(part, 0) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
		return errors.New("文件夹名称包含 Windows 不支持的字符")
	}
	if isReservedWindowsName(part) {
		return errors.New("文件夹名称是 Windows 保留名称")
	}
	return nil
}

func isReservedWindowsName(name string) bool {
	base := strings.ToUpper(strings.TrimSuffix(name, filepath.Ext(name)))
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		c := base[3]
		return c >= '1' && c <= '9'
	}
	return false
}

// cleanUploadName turns a dropped file's name into a safe Windows filename
// while keeping the JPG/PNG extension that drives the output codec.
func cleanUploadName(name string) (string, codec.Format, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 180 || strings.ContainsRune(name, 0) {
		return "", "", errors.New("文件名无效")
	}
	ext := filepath.Ext(name)
	format, ok := codec.FormatFromName(name)
	if !ok {
		return "", "", errors.New("仅支持 JPG 和 PNG 图片")
	}
	base := strings.TrimSuffix(name, ext)
	var b strings.Builder
	for _, r := range base {
		switch {
		case r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*':
			b.WriteRune('_')
		case r < 0x20:
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	base = strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if base == "" {
		base = "image"
	}
	if isReservedWindowsName(base) {
		base = "_" + base
	}
	newExt := ".jpg"
	if format == codec.FormatPNG {
		newExt = ".png"
	} else if format == codec.FormatHEIC {
		newExt = ".heic"
	}
	if utf8.RuneCountInString(base) > 120 {
		rs := []rune(base)
		base = string(rs[:120])
	}
	return base + newExt, format, nil
}

// addUploadedTask is called by the upload handler after bytes are safely in
// the session inbox. The bytes never enter the compression worker's source
// path until this lock-protected append succeeds.
func (a *App) addUploadedTask(name, relDir, tempPath string, format codec.Format) (TaskView, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return TaskView{}, errBusy
	}
	if len(a.tasks) >= maxTasks {
		return TaskView{}, fmt.Errorf("最多支持 %d 张图片，请先移除一些再添加", maxTasks)
	}
	id := randomID()
	ext := ".jpg"
	if format == codec.FormatPNG {
		ext = ".png"
	} else if format == codec.FormatHEIC {
		ext = ".heic"
	}
	final := filepath.Join(a.inboxDir, id+ext)
	if err := os.Rename(tempPath, final); err != nil {
		return TaskView{}, fmt.Errorf("保存拖入的图片失败: %w", err)
	}
	size := int64(0)
	if info, err := os.Stat(final); err == nil {
		size = info.Size()
	}
	t := &Task{
		ID: id, Name: name, SourcePath: final, Format: format, RelDir: relDir,
		Size: size, Uploaded: true, Status: "queued", Version: 1,
	}
	a.tasks = append(a.tasks, t)
	a.byID[id] = t
	return TaskView{
		ID: id, Name: t.Name, Format: string(format), RelDir: relDir, Size: size,
		Status: t.Status, Version: 1,
	}, nil
}

// RemoveTask removes one row without deleting any output file already written.
func (a *App) RemoveTask(id string) error {
	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return errBusy
	}
	t, ok := a.byID[id]
	if !ok {
		a.mu.Unlock()
		return nil
	}
	var removePath string
	if t.Uploaded && a.inboxDir != "" && pathWithin(t.SourcePath, a.inboxDir) {
		removePath = t.SourcePath
	}
	delete(a.byID, id)
	if t.SourceKey != "" {
		delete(a.sourceKeys, t.SourceKey)
	}
	for i, candidate := range a.tasks {
		if candidate.ID == id {
			a.tasks = append(a.tasks[:i], a.tasks[i+1:]...)
			break
		}
	}
	queueEmpty := len(a.tasks) == 0
	a.dropThumbCacheLocked(id)
	a.mu.Unlock()
	if removePath != "" {
		_ = os.Remove(removePath)
	}
	if queueEmpty {
		a.releaseLiveResources()
	} else {
		a.clearLiveCache()
	}
	return nil
}

// ClearTasks clears the list and keeps all files already written to disk.
// It returns whether the list contained any tasks.
func (a *App) ClearTasks() (bool, error) {
	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return false, errBusy
	}
	had := len(a.tasks) > 0
	var removePaths []string
	if a.inboxDir != "" {
		for _, t := range a.tasks {
			if t.Uploaded && pathWithin(t.SourcePath, a.inboxDir) {
				removePaths = append(removePaths, t.SourcePath)
			}
		}
	}
	a.tasks = nil
	a.byID = make(map[string]*Task)
	a.sourceKeys = make(map[string]string)
	a.thumbMu.Lock()
	a.thumbCacheClearLocked()
	a.thumbMu.Unlock()
	a.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
	a.releaseLiveResources()
	codec.ReleaseGPUScratch()
	return had, nil
}

func (a *App) thumbCacheGetLocked(key string) ([]byte, bool) {
	elem, ok := a.thumbCache[key]
	if !ok {
		return nil, false
	}
	a.thumbLRU.MoveToFront(elem)
	return elem.Value.(*thumbCacheEntry).data, true
}

func (a *App) thumbCachePutLocked(key string, data []byte) {
	size := int64(len(data))
	if size > maxThumbCacheBytes {
		a.thumbCacheDeleteLocked(key)
		return
	}
	if elem, ok := a.thumbCache[key]; ok {
		entry := elem.Value.(*thumbCacheEntry)
		a.thumbCacheBytes -= int64(len(entry.data))
		entry.data = data
		a.thumbCacheBytes += size
		a.thumbLRU.MoveToFront(elem)
	} else {
		entry := &thumbCacheEntry{key: key, data: data}
		a.thumbCache[key] = a.thumbLRU.PushFront(entry)
		a.thumbCacheBytes += size
	}
	for a.thumbCacheBytes > maxThumbCacheBytes && a.thumbLRU.Len() > 0 {
		back := a.thumbLRU.Back()
		if back == nil {
			break
		}
		a.thumbCacheDeleteElemLocked(back)
	}
}

func (a *App) thumbCacheDeleteElemLocked(elem *list.Element) {
	entry := elem.Value.(*thumbCacheEntry)
	a.thumbLRU.Remove(elem)
	delete(a.thumbCache, entry.key)
	a.thumbCacheBytes -= int64(len(entry.data))
	if a.thumbCacheBytes < 0 {
		a.thumbCacheBytes = 0
	}
}

func (a *App) thumbCacheDeleteLocked(key string) {
	if elem, ok := a.thumbCache[key]; ok {
		a.thumbCacheDeleteElemLocked(elem)
	}
}

func (a *App) thumbCacheClearLocked() {
	a.thumbCache = make(map[string]*list.Element)
	a.thumbLRU.Init()
	a.thumbCacheBytes = 0
}

func (a *App) dropThumbCacheLocked(id string) {
	a.thumbMu.Lock()
	defer a.thumbMu.Unlock()
	a.thumbCacheDeleteLocked("orig|" + id)
	prefix := "out|" + id + "|"
	var toDelete []string
	for key := range a.thumbCache {
		if strings.HasPrefix(key, prefix) {
			toDelete = append(toDelete, key)
		}
	}
	for _, key := range toDelete {
		a.thumbCacheDeleteLocked(key)
	}
}

func (a *App) clearOutputThumbCache() {
	a.thumbMu.Lock()
	defer a.thumbMu.Unlock()
	var toDelete []string
	for key := range a.thumbCache {
		if strings.HasPrefix(key, "out|") {
			toDelete = append(toDelete, key)
		}
	}
	for _, key := range toDelete {
		a.thumbCacheDeleteLocked(key)
	}
}

// ChooseOutputDir validates and remembers the user's selected output folder.
func (a *App) ChooseOutputDir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("未选择文件夹")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("输出路径无效: %w", err)
	}
	abs = filepath.Clean(abs)
	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return "", errBusy
	}
	a.outputDir = abs
	a.settings.OutputDir = abs
	s := a.settings
	a.mu.Unlock()
	_ = saveSettings(a.settingsPath, s)
	return abs, nil
}

// sortedTaskViews is used only by tests and diagnostics.
func (a *App) sortedTaskViews() []TaskView {
	s := a.State()
	sort.SliceStable(s.Tasks, func(i, j int) bool { return s.Tasks[i].ID < s.Tasks[j].ID })
	return s.Tasks
}
