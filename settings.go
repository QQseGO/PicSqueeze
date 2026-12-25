package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	pngModeFast     = "fast"
	pngModeBalanced = "balanced"
	pngModeMax      = "max"

	minJPEGQuality = 15
	maxJPEGQuality = 95
)

type savedSettings struct {
	Quality   int    `json:"quality"`
	PNGMode   string `json:"pngMode"`
	PNGToJPEG bool   `json:"pngToJpeg"`
	OutputDir string `json:"outputDir"`
}

func defaultQuality() int    { return 82 }
func defaultPNGMode() string { return pngModeBalanced }
func defaultPNGToJPEG() bool { return true }

// pngLevel maps the three UI modes onto zlib levels. All modes are lossless;
// only the time/size tradeoff changes.
func pngLevel(mode string) (int, bool) {
	switch mode {
	case pngModeFast:
		return 3, true
	case pngModeBalanced:
		return 6, true
	case pngModeMax:
		return 9, true
	default:
		return 0, false
	}
}

func validPNGMode(mode string) bool {
	_, ok := pngLevel(mode)
	return ok
}

func localDataDir() string {
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		return filepath.Join(dir, "PicSqueeze")
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "PicSqueeze")
	}
	return filepath.Join(os.TempDir(), "PicSqueeze")
}

func picturesDir() string {
	if dir, err := windows.KnownFolderPath(windows.FOLDERID_Pictures, 0); err == nil && dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "Pictures")
	}
	return os.TempDir()
}

func defaultOutputDir() string {
	return filepath.Join(picturesDir(), "PicSqueeze")
}

func defaultSettings() savedSettings {
	return savedSettings{
		Quality:   defaultQuality(),
		PNGMode:   defaultPNGMode(),
		PNGToJPEG: defaultPNGToJPEG(),
		OutputDir: defaultOutputDir(),
	}
}

func sanitizeSettings(s savedSettings) savedSettings {
	d := defaultSettings()
	if s.Quality < minJPEGQuality || s.Quality > maxJPEGQuality {
		s.Quality = d.Quality
	}
	if !validPNGMode(s.PNGMode) {
		s.PNGMode = d.PNGMode
	}
	s.OutputDir = strings.TrimSpace(s.OutputDir)
	if s.OutputDir == "" || !filepath.IsAbs(s.OutputDir) {
		s.OutputDir = d.OutputDir
	} else {
		s.OutputDir = filepath.Clean(s.OutputDir)
	}
	return s
}

func loadSettings(path string) savedSettings {
	data, err := os.ReadFile(path)
	if err != nil {
		return defaultSettings()
	}
	var s savedSettings
	if err := json.Unmarshal(data, &s); err != nil {
		return defaultSettings()
	}
	return sanitizeSettings(s)
}

func saveSettings(path string, s savedSettings) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sanitizeSettings(s), "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return errors.New("无法保存设置: " + err.Error())
	}
	return nil
}
