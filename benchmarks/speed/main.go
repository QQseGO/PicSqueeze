// Command speed runs PicSqueeze's codec directly over a folder tree. It is a
// benchmark/verification helper, not part of the desktop UI.
//
// Usage: go run ./benchmarks/speed <input-dir> <output-dir> [jpg|png] [workers] [jpeg-quality] [png-level]
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"picsqueeze/internal/codec"
)

type result struct {
	File         string  `json:"file"`
	Format       string  `json:"format"`
	InputBytes   int64   `json:"inputBytes"`
	OutputBytes  int64   `json:"outputBytes"`
	KeptOriginal bool    `json:"keptOriginal"`
	Milliseconds float64 `json:"milliseconds"`
	Error        string  `json:"error,omitempty"`
}

type summary struct {
	Files        int     `json:"files"`
	Failed       int     `json:"failed"`
	Workers      int     `json:"workers"`
	InputBytes   int64   `json:"inputBytes"`
	OutputBytes  int64   `json:"outputBytes"`
	KeptOriginal int     `json:"keptOriginal"`
	WallSeconds  float64 `json:"wallSeconds"`
	InputMBs     float64 `json:"inputMBps"`
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: speed <input-dir> <output-dir> [jpg|png] [workers]")
		os.Exit(2)
	}
	inputDir, outputDir := os.Args[1], os.Args[2]
	filter := ""
	if len(os.Args) > 3 {
		filter = strings.ToLower(os.Args[3])
	}
	opts := codec.DefaultOptions()
	if os.Getenv("PICSQUEEZE_CPU_ONLY") == "1" {
		opts.HardwareJPEG = false
	}
	if len(os.Args) > 5 {
		if n, err := strconv.Atoi(os.Args[5]); err == nil {
			opts.JPEGQuality = n
		}
	}
	if len(os.Args) > 6 {
		if n, err := strconv.Atoi(os.Args[6]); err == nil {
			opts.PNGLevel = n
		}
	}
	workers := runtime.NumCPU()
	if len(os.Args) > 4 {
		if n, err := strconv.Atoi(os.Args[4]); err == nil && n > 0 {
			workers = n
		}
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		panic(err)
	}
	var files []string
	err := filepath.WalkDir(inputDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		format, ok := codec.FormatFromName(d.Name())
		if !ok || (filter != "" && string(format) != filter) {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		panic(err)
	}
	sort.Strings(files)
	if err := codec.Init(); err != nil {
		panic(err)
	}
	if opts.HardwareJPEG {
		codec.PrewarmGPU()
	}

	jobs := make(chan string)
	results := make(chan result, len(files))
	var kept int64
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := codec.NewWorker()
			if err != nil {
				panic(err)
			}
			defer w.Close()
			for path := range jobs {
				fileStart := time.Now()
				r := runOne(w, inputDir, outputDir, path, opts)
				r.Milliseconds = float64(time.Since(fileStart).Microseconds()) / 1000
				if r.Error == "" && r.KeptOriginal {
					atomic.AddInt64(&kept, 1)
				}
				results <- r
			}
		}()
	}
	for _, path := range files {
		jobs <- path
	}
	close(jobs)
	wg.Wait()
	close(results)
	wall := time.Since(start)

	var all []result
	var s summary
	s.Files = len(files)
	s.Workers = workers
	s.WallSeconds = wall.Seconds()
	s.KeptOriginal = int(kept)
	for r := range results {
		all = append(all, r)
		if r.Error != "" {
			s.Failed++
			continue
		}
		s.InputBytes += r.InputBytes
		s.OutputBytes += r.OutputBytes
	}
	if s.WallSeconds > 0 {
		s.InputMBs = float64(s.InputBytes) / 1_000_000 / s.WallSeconds
	}
	sort.Slice(all, func(i, j int) bool { return all[i].File < all[j].File })
	out, _ := json.MarshalIndent(struct {
		Summary summary  `json:"summary"`
		Results []result `json:"results"`
	}{s, all}, "", "  ")
	fmt.Println(string(out))
	if s.Failed > 0 {
		os.Exit(1)
	}
}

func runOne(w *codec.Worker, inputDir, outputDir, path string, opts codec.Options) result {
	rel, _ := filepath.Rel(inputDir, path)
	r := result{File: filepath.ToSlash(rel)}
	data, err := os.ReadFile(path)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.InputBytes = int64(len(data))
	format, _ := codec.FormatFromName(path)
	r.Format = string(format)
	res, err := w.Compress(data, format, opts)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	encoded, kept := codec.SmallestOriginal(data, res.Data)
	r.KeptOriginal = kept
	r.OutputBytes = int64(len(encoded))
	dst := filepath.Join(outputDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		r.Error = err.Error()
		return r
	}
	if err := os.WriteFile(dst, encoded, 0o644); err != nil {
		r.Error = err.Error()
	}
	return r
}
