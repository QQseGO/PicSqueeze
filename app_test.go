package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	stdjpeg "image/jpeg"
	stdpng "image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"picsqueeze/internal/codec"
)

func TestMain(m *testing.M) {
	// Load the embedded codec once from the real user cache. Tests then point
	// LOCALAPPDATA at a temporary directory for app data; otherwise the loaded
	// DLL would keep the test's temp directory locked during cleanup.
	if err := codec.Init(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// Load any available GPU runtime before tests redirect LOCALAPPDATA. DLLs
	// cannot be unloaded from a temporary test directory on Windows.
	codec.PrewarmGPU()
	os.Exit(m.Run())
}

func newTestApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("LOCALAPPDATA", t.TempDir())
	app := NewApp()
	t.Cleanup(app.Close)
	return app
}

func testPattern(width, height int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i] = uint8((x*255/width + y*20/height) % 256)
			img.Pix[i+1] = uint8((y*255/height + 30) % 256)
			img.Pix[i+2] = uint8((120 + x*40/width - y*30/height + 256) % 256)
			img.Pix[i+3] = 255
		}
	}
	return img
}

func writeJPEG(t *testing.T, path string, width, height, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := stdjpeg.Encode(&buf, testPattern(width, height), &stdjpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writePNG(t *testing.T, path string, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := stdpng.Encoder{CompressionLevel: stdpng.BestSpeed}
	if err := enc.Encode(&buf, testPattern(width, height)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func waitRun(t *testing.T, app *App, timeout time.Duration) State {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := app.State()
		if st.RunID > 0 && !st.Busy && st.FinishedRunID == st.RunID {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("run did not finish within %s; state=%+v", timeout, app.State())
	return State{}
}

func TestBatchCompressPreviewAndSafety(t *testing.T) {
	app := newTestApp(t)
	inDir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "output")
	jpg1 := filepath.Join(inDir, "one.jpg")
	jpg2 := filepath.Join(inDir, "two.jpeg")
	png1 := filepath.Join(inDir, "three.png")
	src1 := writeJPEG(t, jpg1, 900, 700, 96)
	src2 := writeJPEG(t, jpg2, 420, 300, 96)
	src3 := writePNG(t, png1, 360, 260)
	if _, err := app.ChooseOutputDir(outDir); err != nil {
		t.Fatal(err)
	}
	stats, err := app.AddPickedFiles([]string{jpg1, jpg2, png1})
	if err != nil || stats.Added != 3 {
		t.Fatalf("AddPickedFiles = %+v, %v", stats, err)
	}
	if err := app.Start(startRequest{Quality: 82, PNGMode: "balanced"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := waitRun(t, app, 20*time.Second)
	if st.Summary.Done != 3 || st.Summary.Failed != 0 || st.RunFinished != 3 || st.RunTotal != 3 {
		t.Fatalf("unexpected completion state: %+v", st.Summary)
	}
	if st.Summary.SavedBytes <= 0 || st.Summary.OutputBytes <= 0 {
		t.Fatalf("expected savings, got %+v", st.Summary)
	}
	for i, task := range st.Tasks {
		if task.Status != "done" || task.OutputPath == "" || task.OutputSize <= 0 || task.Width <= 0 || task.Height <= 0 {
			t.Fatalf("task %d not complete: %+v", i, task)
		}
		if filepath.Dir(task.OutputPath) != outDir {
			t.Fatalf("unexpected output dir: %s", task.OutputPath)
		}
		outData, err := os.ReadFile(task.OutputPath)
		if err != nil {
			t.Fatalf("read output: %v", err)
		}
		if int64(len(outData)) != task.OutputSize || int64(len(outData)) > task.Size {
			t.Fatalf("bad output size for %s: %d (task %d, input %d)", task.Name, len(outData), task.OutputSize, task.Size)
		}
		// Output must be a decodable image with the reported upright dimensions.
		var img image.Image
		if strings.HasSuffix(task.OutputPath, ".png") {
			img, _, err = image.Decode(bytes.NewReader(outData))
		} else {
			img, err = stdjpeg.Decode(bytes.NewReader(outData))
		}
		if err != nil {
			t.Fatalf("decode output %s: %v", task.Name, err)
		}
		if img.Bounds().Dx() != task.Width || img.Bounds().Dy() != task.Height {
			t.Fatalf("decoded dims differ from task for %s", task.Name)
		}
		path, _, err := app.previewFile(task.ID, "orig")
		if err != nil || path == "" {
			t.Fatalf("preview orig: %v", err)
		}
		path, _, err = app.previewFile(task.ID, "out")
		if err != nil || path != task.OutputPath {
			t.Fatalf("preview out path = %q, %v", path, err)
		}
		for _, kind := range []string{"orig", "out"} {
			thumb, err := app.thumbnail(task.ID, kind, task.Version)
			if err != nil || len(thumb) < 100 || thumb[0] != 0xFF || thumb[1] != 0xD8 {
				t.Fatalf("thumbnail %s failed: len=%d err=%v", kind, len(thumb), err)
			}
		}
	}
	// Native inputs must remain untouched.
	for p, want := range map[string][]byte{jpg1: src1, jpg2: src2, png1: src3} {
		got, _ := os.ReadFile(p)
		if !bytes.Equal(got, want) {
			t.Fatalf("source %s was modified", p)
		}
	}
}

func TestNoOverwriteOnRerunAndConflicts(t *testing.T) {
	app := newTestApp(t)
	inDir := t.TempDir()
	outDir := t.TempDir()
	existing := []byte("user-owned-file")
	if err := os.WriteFile(filepath.Join(outDir, "same.jpg"), existing, 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(inDir, "same.jpg")
	writeJPEG(t, src, 500, 400, 96)
	if _, err := app.ChooseOutputDir(outDir); err != nil {
		t.Fatal(err)
	}
	if _, err := app.AddPickedFiles([]string{src}); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(startRequest{Quality: 82, PNGMode: "balanced"}); err != nil {
		t.Fatal(err)
	}
	st := waitRun(t, app, 15*time.Second)
	firstPath := st.Tasks[0].OutputPath
	if firstPath == filepath.Join(outDir, "same.jpg") {
		t.Fatalf("existing file was chosen as output: %s", firstPath)
	}
	if !strings.HasSuffix(firstPath, "same_2.jpg") {
		t.Fatalf("expected same_2.jpg, got %s", firstPath)
	}
	if got, _ := os.ReadFile(filepath.Join(outDir, "same.jpg")); !bytes.Equal(got, existing) {
		t.Fatal("existing output file was overwritten")
	}
	firstBytes, _ := os.ReadFile(firstPath)

	if err := app.Start(startRequest{Quality: 80, PNGMode: "balanced"}); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	st2 := waitRun(t, app, 15*time.Second)
	secondPath := st2.Tasks[0].OutputPath
	if secondPath == firstPath || secondPath == filepath.Join(outDir, "same.jpg") {
		t.Fatalf("second run reused a path: %s", secondPath)
	}
	if !strings.HasSuffix(secondPath, "same_3.jpg") {
		t.Fatalf("expected same_3.jpg, got %s", secondPath)
	}
	if got, _ := os.ReadFile(firstPath); !bytes.Equal(got, firstBytes) {
		t.Fatal("previous run output was modified")
	}
	if st2.Tasks[0].CompletedRun != st2.FinishedRunID {
		t.Fatalf("completedRun=%d finishedRunId=%d", st2.Tasks[0].CompletedRun, st2.FinishedRunID)
	}
}

func TestInvalidFilesAndDuplicates(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.jpg")
	writeJPEG(t, valid, 200, 150, 90)
	fakeJPG := filepath.Join(dir, "fake.jpg")
	writePNG(t, fakeJPG, 20, 20) // PNG bytes with JPG extension
	textJPG := filepath.Join(dir, "text.jpg")
	if err := os.WriteFile(textJPG, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	pngFile := filepath.Join(dir, "keep.png")
	writePNG(t, pngFile, 40, 30)
	stats, err := app.AddPickedFiles([]string{valid, valid, fakeJPG, textJPG, pngFile})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 2 || stats.Duplicates != 1 || stats.Invalid != 2 {
		t.Fatalf("stats = %+v, want added=2 duplicates=1 invalid=2", stats)
	}
	st := app.State()
	if st.Summary.Total != 2 {
		t.Fatalf("total = %d", st.Summary.Total)
	}
}

func TestAPNGRejectedByWorker(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()
	outDir := t.TempDir()
	path := filepath.Join(dir, "animation.png")
	raw := writePNG(t, path, 80, 60)
	chunk := make([]byte, 12+8)
	binary.BigEndian.PutUint32(chunk[0:4], 8)
	copy(chunk[4:8], "acTL")
	copy(chunk[8:16], []byte{2, 0, 0, 0, 0, 0, 0, 0})
	apng := append(append(append([]byte{}, raw[:33]...), chunk...), raw[33:]...)
	if err := os.WriteFile(path, apng, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = app.ChooseOutputDir(outDir)
	if _, err := app.AddPickedFiles([]string{path}); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(startRequest{Quality: 82, PNGMode: "balanced"}); err != nil {
		t.Fatal(err)
	}
	st := waitRun(t, app, 10*time.Second)
	if st.Tasks[0].Status != "error" || !strings.Contains(st.Tasks[0].Error, "APNG") {
		t.Fatalf("APNG task = %+v", st.Tasks[0])
	}
	entries, _ := os.ReadDir(outDir)
	if len(entries) != 0 {
		t.Fatalf("APNG should not produce output, found %d files", len(entries))
	}
}

func TestCancelEndsAllTasks(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()
	outDir := t.TempDir()
	var paths []string
	for i := 0; i < 14; i++ {
		path := filepath.Join(dir, "p"+string(rune('a'+i))+".png")
		writePNG(t, path, 1100, 800)
		paths = append(paths, path)
	}
	_, _ = app.ChooseOutputDir(outDir)
	if _, err := app.AddPickedFiles(paths); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(startRequest{Quality: 82, PNGMode: "max"}); err != nil {
		t.Fatal(err)
	}
	app.Cancel()
	st := waitRun(t, app, 20*time.Second)
	if !st.Cancelled {
		t.Fatalf("cancelled flag not set")
	}
	if st.RunFinished != st.RunTotal {
		t.Fatalf("progress %d/%d after cancel", st.RunFinished, st.RunTotal)
	}
	for _, task := range st.Tasks {
		if task.Status != "done" && task.Status != "cancelled" && task.Status != "error" {
			t.Fatalf("task left non-terminal after cancel: %+v", task)
		}
		if task.Status == "done" {
			if _, err := os.Stat(task.OutputPath); err != nil {
				t.Fatalf("done output missing: %v", err)
			}
		}
	}
	// A cancelled batch must be resumable: Start selects only unfinished tasks.
	if st.Summary.Cancelled > 0 {
		if err := app.Start(startRequest{Quality: 82, PNGMode: "fast"}); err != nil {
			t.Fatalf("restart after cancel: %v", err)
		}
		st2 := waitRun(t, app, 20*time.Second)
		if st2.Summary.Done != st2.Summary.Total || st2.Summary.Failed != 0 {
			t.Fatalf("resume after cancel failed: %+v", st2.Summary)
		}
	}
}

func TestUploadHTTPPreviewAndToken(t *testing.T) {
	app := newTestApp(t)
	outDir := t.TempDir()
	_, _ = app.ChooseOutputDir(outDir)
	const secret = "test-secret-token"
	srv := httptest.NewServer(newHTTPHandler(app, secret))
	defer srv.Close()

	get := func(path string, withToken bool) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if withToken {
			q := req.URL.Query()
			q.Set("t", secret)
			req.URL.RawQuery = q.Encode()
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := get("/", false)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("root without token = %d", res.StatusCode)
	}
	res.Body.Close()
	res = get("/", true)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("PicSqueeze")) || res.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("root response = %d, csp=%q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
	}

	pngBytes := func() []byte {
		var buf bytes.Buffer
		_ = stdpng.Encode(&buf, testPattern(120, 90))
		return buf.Bytes()
	}()
	upload := func(name, rel string, data []byte, withToken bool) *http.Response {
		u := srv.URL + "/api/upload?name=" + url.QueryEscape(name) + "&rel=" + url.QueryEscape(rel)
		req, _ := http.NewRequest(http.MethodPost, u, bytes.NewReader(data))
		if withToken {
			req.Header.Set("X-PicSqueeze-Token", secret)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res = upload("drop.png", "Trip/day1", pngBytes, false)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("upload without token = %d", res.StatusCode)
	}
	res.Body.Close()
	res = upload("drop.png", "../escape", pngBytes, true)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal upload = %d", res.StatusCode)
	}
	res.Body.Close()
	res = upload("drop.png", "Trip/day1", pngBytes, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid upload = %d", res.StatusCode)
	}
	var view TaskView
	_ = json.NewDecoder(res.Body).Decode(&view)
	res.Body.Close()
	if view.ID == "" || view.RelDir != "Trip/day1" || view.Name != "drop.png" {
		t.Fatalf("upload response = %+v", view)
	}

	res = get("/api/preview?id="+view.ID+"&kind=orig", true)
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("preview orig = %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	res.Body.Close()
	res = get("/api/thumb?id="+view.ID+"&kind=orig&v=1", true)
	thumb, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(thumb) < 100 || thumb[0] != 0xFF {
		t.Fatalf("thumb orig = %d len=%d", res.StatusCode, len(thumb))
	}
	res = get("/api/preview?id="+view.ID+"&kind=orig&t=wrong", false)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("preview with wrong token = %d", res.StatusCode)
	}
	res.Body.Close()

	if err := app.Start(startRequest{Quality: 82, PNGMode: "balanced"}); err != nil {
		t.Fatal(err)
	}
	st := waitRun(t, app, 10*time.Second)
	if st.Summary.Done != 1 {
		t.Fatalf("upload batch summary = %+v", st.Summary)
	}
	task := st.Tasks[0]
	if !strings.Contains(filepath.ToSlash(task.OutputPath), "Trip/day1/drop") {
		t.Fatalf("upload output did not keep folder structure: %s", task.OutputPath)
	}
	res = get("/api/preview?id="+task.ID+"&kind=out&v="+strconv.FormatInt(task.Version, 10), true)
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("preview out = %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	res.Body.Close()
	if _, err := os.Stat(task.OutputPath); err != nil {
		t.Fatalf("output missing: %v", err)
	}
}

func TestLargeUploadRejected(t *testing.T) {
	app := newTestApp(t)
	_, _ = app.ChooseOutputDir(t.TempDir())
	const secret = "tok"
	handler := newHTTPHandler(app, secret)
	// Avoid allocating a 1 GiB body: a Content-Length above the cap is rejected
	// in-process before any body bytes are read.
	req := httptest.NewRequest(http.MethodPost, "/api/upload?name=big.png&rel=", strings.NewReader("x"))
	req.Header.Set("X-PicSqueeze-Token", secret)
	req.ContentLength = maxUploadBytes + 1
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload = %d", rec.Code)
	}
}

func TestSanitizersAndSettings(t *testing.T) {
	if got, err := sanitizeRelDir(`Trip\2024/../etc`); err == nil || got != "" {
		t.Fatalf("traversal sanitize = %q, %v", got, err)
	}
	if got, err := sanitizeRelDir(`Trip\2024//day 1`); err != nil || got != "Trip/2024/day 1" {
		t.Fatalf("normal relDir = %q, %v", got, err)
	}
	if _, err := sanitizeRelDir(`C:\absolute`); err == nil {
		t.Fatal("drive-qualified relDir should be rejected")
	}
	name, format, err := cleanUploadName(`..\folder\CON.jpg`)
	if err != nil || format != "jpg" || name != "_CON.jpg" {
		t.Fatalf("cleanUploadName = %q %q %v", name, format, err)
	}
	name, _, err = cleanUploadName("a<b>:c?.png")
	if err != nil || name != "a_b__c_.png" {
		t.Fatalf("sanitized name = %q, err=%v", name, err)
	}
	if _, _, err := cleanUploadName("evil.exe"); err == nil {
		t.Fatal("exe upload name should be rejected")
	}

	// parseMultiSelect: single file and multi-select layouts.
	single := append(utf16NoNul(`C:\pics\one.png`), 0, 0, 0)
	if got := parseMultiSelect(single); len(got) != 1 || got[0] != `C:\pics\one.png` {
		t.Fatalf("single parse = %#v", got)
	}
	multi := append(utf16NoNul(`C:\pics`), 0)
	multi = append(multi, append(utf16NoNul("a.jpg"), 0)...)
	multi = append(multi, append(utf16NoNul("b.png"), 0)...)
	multi = append(multi, 0, 0, 0)
	if got := parseMultiSelect(multi); len(got) != 2 || got[0] != `C:\pics\a.jpg` || got[1] != `C:\pics\b.png` {
		t.Fatalf("multi parse = %#v", got)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	want := savedSettings{Quality: 77, PNGMode: "max", OutputDir: filepath.Join(dir, "out")}
	if err := saveSettings(path, want); err != nil {
		t.Fatal(err)
	}
	got := loadSettings(path)
	if got != want {
		t.Fatalf("settings roundtrip = %+v, want %+v", got, want)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	fallback := loadSettings(path)
	if fallback.Quality != 82 || fallback.PNGMode != "balanced" {
		t.Fatalf("broken settings fallback = %+v", fallback)
	}
}

func TestMemoryGateCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	gate := newMemGate(ctx, 10)
	if !gate.Acquire(ctx, 8) {
		t.Fatal("first acquire should succeed")
	}
	got := make(chan bool, 1)
	go func() { got <- gate.Acquire(ctx, 5) }()
	select {
	case <-got:
		t.Fatal("second acquire should wait for capacity")
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	select {
	case ok := <-got:
		if ok {
			t.Fatal("acquire should fail after cancel")
		}
	case <-time.After(time.Second):
		t.Fatal("waiting acquire did not wake on cancel")
	}
	gate.Release(8)
	if !gate.Acquire(context.Background(), 10) {
		t.Fatal("capacity should be available after release")
	}
}

func TestClearTasksReturnAndReserveCollisions(t *testing.T) {
	app := newTestApp(t)
	if had, err := app.ClearTasks(); err != nil || had {
		t.Fatalf("empty ClearTasks = (%v, %v), want (false, nil)", had, err)
	}
	outDir := t.TempDir()
	if _, err := app.ChooseOutputDir(outDir); err != nil {
		t.Fatal(err)
	}
	// Pre-populate same.png so suffix hint must skip existing files on disk.
	if err := os.WriteFile(filepath.Join(outDir, "same.png"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	inDir := t.TempDir()
	src := filepath.Join(inDir, "same.png")
	writePNG(t, src, 40, 30)
	if _, err := app.AddPickedFiles([]string{src}); err != nil {
		t.Fatal(err)
	}
	// Populate thumbCache to confirm ClearTasks drops it in O(1).
	app.thumbMu.Lock()
	app.thumbCachePutLocked("orig|x", []byte{1})
	app.thumbCachePutLocked("out|x|1", []byte{2})
	app.thumbMu.Unlock()
	if had, err := app.ClearTasks(); err != nil || !had {
		t.Fatalf("non-empty ClearTasks = (%v, %v), want (true, nil)", had, err)
	}
	app.thumbMu.Lock()
	cacheLen := len(app.thumbCache)
	cacheBytes := app.thumbCacheBytes
	app.thumbMu.Unlock()
	if cacheLen != 0 || cacheBytes != 0 {
		t.Fatalf("thumbCache not cleared: len=%d bytes=%d", cacheLen, cacheBytes)
	}
	// Reserve 40 colliding names in one batch.
	seen := make(map[string]bool)
	for i := 0; i < 40; i++ {
		task := &Task{ID: fmt.Sprintf("t%d", i), Name: "same.png"}
		path, err := app.reserveOutput(task, codec.FormatPNG)
		if err != nil {
			t.Fatalf("reserveOutput %d: %v", i, err)
		}
		if path == filepath.Join(outDir, "same.png") || seen[path] {
			t.Fatalf("collision or overwrite path: %s", path)
		}
		seen[path] = true
	}
}

func TestLivePreviewEndpointAndGuards(t *testing.T) {
	app := newTestApp(t)
	inDir := t.TempDir()
	outDir := t.TempDir()
	if _, err := app.ChooseOutputDir(outDir); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(inDir, "live.jpg")
	writeJPEG(t, src, 640, 480, 96)
	if _, err := app.AddPickedFiles([]string{src}); err != nil {
		t.Fatal(err)
	}
	id := app.State().Tasks[0].ID
	const secret = "live-secret"
	handler := newHTTPHandler(app, secret)

	// Missing token -> 404.
	req := httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+id+"&q=82&pngMode=balanced&pngToJpeg=1", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no token = %d, want 404", rec.Code)
	}

	// Bad quality -> 400.
	for _, badQ := range []string{"10", "14"} {
		req = httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+id+"&q="+badQ+"&pngMode=balanced&pngToJpeg=1", nil)
		req.Header.Set("X-PicSqueeze-Token", secret)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad quality q=%s = %d, want 400", badQ, rec.Code)
		}
	}

	// Minimum allowed quality (15) -> 200, decodable JPEG bytes.
	req = httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+id+"&q=15&pngMode=balanced&pngToJpeg=1", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("min quality live preview = %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil {
		t.Fatalf("min quality live preview bytes do not decode: %v", err)
	}

	// Valid live preview -> 200, JPEG bytes, no disk writes.
	req = httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+id+"&q=82&pngMode=balanced&pngToJpeg=1", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid live preview = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("content-type = %q, want image/jpeg", ct)
	}
	if rec.Header().Get("X-Preview-Format") != "jpg" || rec.Header().Get("X-Preview-Size") != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("bad headers: %v", rec.Header())
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil {
		t.Fatalf("live preview bytes do not decode: %v", err)
	}
	if entries, _ := os.ReadDir(outDir); len(entries) != 0 {
		t.Fatalf("live preview must not write to outputDir, found %d entries", len(entries))
	}

	// Busy state -> 409 Conflict.
	app.mu.Lock()
	app.busy = true
	app.mu.Unlock()
	req = httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+id+"&q=75&pngMode=balanced&pngToJpeg=1", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	app.mu.Lock()
	app.busy = false
	app.mu.Unlock()
	if rec.Code != http.StatusConflict {
		t.Fatalf("busy live preview = %d, want 409", rec.Code)
	}
}

func TestResourceLeakGuards(t *testing.T) {
	app := newTestApp(t)

	// 1. thumbCache LRU bounds total cached bytes and evicts oldest entries.
	chunk := make([]byte, 10<<20)
	app.thumbMu.Lock()
	app.thumbCachePutLocked("orig|1", chunk)
	app.thumbCachePutLocked("orig|2", chunk)
	app.thumbCachePutLocked("orig|3", chunk)
	// Touch orig|1 so orig|2 becomes LRU.
	if _, ok := app.thumbCacheGetLocked("orig|1"); !ok {
		app.thumbMu.Unlock()
		t.Fatal("expected orig|1 in cache")
	}
	app.thumbCachePutLocked("orig|4", chunk)
	gotBytes := app.thumbCacheBytes
	_, has1 := app.thumbCacheGetLocked("orig|1")
	_, has2 := app.thumbCacheGetLocked("orig|2")
	_, has4 := app.thumbCacheGetLocked("orig|4")
	app.thumbCacheClearLocked()
	app.thumbMu.Unlock()
	if gotBytes > maxThumbCacheBytes {
		t.Fatalf("thumbCacheBytes = %d > %d", gotBytes, maxThumbCacheBytes)
	}
	if !has1 || has2 || !has4 {
		t.Fatalf("unexpected LRU state: has1=%v has2=%v has4=%v", has1, has2, has4)
	}

	// 2. Uploaded inbox files are deleted on RemoveTask and ClearTasks, while native files stay intact.
	inDir := t.TempDir()
	nativePath := filepath.Join(inDir, "native.jpg")
	jpgBytes := writeJPEG(t, nativePath, 320, 240, 92)
	if _, err := app.AddPickedFiles([]string{nativePath}); err != nil {
		t.Fatal(err)
	}
	upTmp1 := filepath.Join(app.inboxDir, "tmp1.tmp")
	upTmp2 := filepath.Join(app.inboxDir, "tmp2.tmp")
	if err := os.WriteFile(upTmp1, jpgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upTmp2, jpgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	v1, err := app.addUploadedTask("u1.jpg", "", upTmp1, codec.FormatJPEG)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := app.addUploadedTask("u2.jpg", "", upTmp2, codec.FormatJPEG)
	if err != nil {
		t.Fatal(err)
	}
	var upPath1, upPath2 string
	app.mu.Lock()
	upPath1 = app.byID[v1.ID].SourcePath
	upPath2 = app.byID[v2.ID].SourcePath
	app.mu.Unlock()

	// Seed thumbCache entries for v1 and verify RemoveTask removes both file and cache.
	app.thumbMu.Lock()
	app.thumbCachePutLocked("orig|"+v1.ID, []byte{1, 2, 3})
	app.thumbCachePutLocked("out|"+v1.ID+"|1", []byte{4, 5, 6})
	app.thumbMu.Unlock()
	if err := app.RemoveTask(v1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(upPath1); !os.IsNotExist(err) {
		t.Fatalf("uploaded file %s should be removed after RemoveTask", upPath1)
	}
	app.thumbMu.Lock()
	_, remOrig := app.thumbCache["orig|"+v1.ID]
	_, remOut := app.thumbCache["out|"+v1.ID+"|1"]
	app.thumbMu.Unlock()
	if remOrig || remOut {
		t.Fatalf("thumbCache entries leaked after RemoveTask: orig=%v out=%v", remOrig, remOut)
	}

	// 3. DELETE /api/live-preview releases liveWorker and liveCacheResult cleanly,
	//    and a subsequent GET /api/live-preview still succeeds.
	const secret = "leak-secret"
	handler := newHTTPHandler(app, secret)
	req := httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+v2.ID+"&q=82&pngMode=balanced&pngToJpeg=1", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial live-preview GET = %d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/live-preview", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("live-preview DELETE = %d, want 204", rec.Code)
	}
	app.liveMu.Lock()
	workerNil := app.liveWorker == nil
	cacheNil := app.liveCacheResult == nil
	app.liveMu.Unlock()
	if !workerNil || !cacheNil {
		t.Fatalf("DELETE /api/live-preview did not release resources: workerNil=%v cacheNil=%v", workerNil, cacheNil)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/live-preview?id="+v2.ID+"&q=82&pngMode=balanced&pngToJpeg=1", nil)
	req.Header.Set("X-PicSqueeze-Token", secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subsequent live-preview GET = %d body=%s", rec.Code, rec.Body.String())
	}

	// ClearTasks removes remaining uploaded file while preserving native source.
	if _, err := app.ClearTasks(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(upPath2); !os.IsNotExist(err) {
		t.Fatalf("uploaded file %s should be removed after ClearTasks", upPath2)
	}
	if _, err := os.Stat(nativePath); err != nil {
		t.Fatalf("native file %s must remain untouched: %v", nativePath, err)
	}
}

func TestJPEGQualityBounds(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "out")
	for _, tc := range []struct {
		in   int
		want int
	}{
		{14, 82},
		{15, 15},
		{95, 95},
		{96, 82},
	} {
		got := sanitizeSettings(savedSettings{Quality: tc.in, PNGMode: "balanced", OutputDir: outDir})
		if got.Quality != tc.want {
			t.Fatalf("sanitizeSettings(Quality=%d) = %d, want %d", tc.in, got.Quality, tc.want)
		}
	}

	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "local"))
	app := NewApp()
	defer app.Close()
	if _, err := app.ChooseOutputDir(outDir); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "sample.jpg")
	writeJPEG(t, src, 640, 480, 96)
	if _, err := app.AddPickedFiles([]string{src}); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(startRequest{Quality: 14, PNGMode: "balanced"}); err == nil || !strings.Contains(err.Error(), "15-95") {
		t.Fatalf("Start(Quality=14) err = %v, want error containing 15-95", err)
	}
	if err := app.Start(startRequest{Quality: 15, PNGMode: "balanced"}); err != nil {
		t.Fatalf("Start(Quality=15) failed: %v", err)
	}
	st := waitRun(t, app, 20*time.Second)
	if st.Summary.Done != 1 || st.Summary.Failed != 0 || st.Tasks[0].Status != "done" {
		t.Fatalf("unexpected completion state at quality 15: %+v", st.Summary)
	}
	outBytes, err := os.ReadFile(st.Tasks[0].OutputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(outBytes)); err != nil {
		t.Fatalf("output at quality 15 does not decode: %v", err)
	}
}

func utf16NoNul(s string) []uint16 {
	out := make([]uint16, 0, len(s))
	for _, r := range s {
		out = append(out, uint16(r))
	}
	return out
}
