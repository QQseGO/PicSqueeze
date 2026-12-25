package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type invokeResult struct {
	Message string `json:"message,omitempty"`
	Level   string `json:"level,omitempty"`
}

// Invoke is the single binding behind the UI's buttons. payload is a JSON
// string so the bound Go signature stays stable for every action.
func (a *App) Invoke(method, payload string) (invokeResult, error) {
	if strings.TrimSpace(payload) == "" {
		payload = "{}"
	}
	switch method {
	case "add_files":
		if err := a.checkIdle(); err != nil {
			return invokeResult{}, err
		}
		paths, err := pickImageFiles(a.owner(), a.picturesPath)
		if err != nil {
			return invokeResult{}, err
		}
		if len(paths) == 0 {
			return invokeResult{}, nil
		}
		stats, err := a.AddPickedFiles(paths)
		if err != nil {
			return invokeResult{}, err
		}
		return addResult(stats), nil

	case "add_folder":
		if err := a.checkIdle(); err != nil {
			return invokeResult{}, err
		}
		dir, err := pickFolder(a.owner(), "选择要批量压缩的图片文件夹")
		if err != nil {
			return invokeResult{}, err
		}
		if dir == "" {
			return invokeResult{}, nil
		}
		stats, err := a.AddFolder(dir)
		if err != nil {
			return invokeResult{}, err
		}
		return addResult(stats), nil

	case "choose_output":
		if err := a.checkIdle(); err != nil {
			return invokeResult{}, err
		}
		dir, err := pickFolder(a.owner(), "选择压缩后的图片保存位置")
		if err != nil {
			return invokeResult{}, err
		}
		if dir == "" {
			return invokeResult{}, nil
		}
		if _, err := a.ChooseOutputDir(dir); err != nil {
			return invokeResult{}, err
		}
		return invokeResult{Message: "输出位置已更新", Level: "info"}, nil

	case "remove":
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(payload), &req); err != nil || req.ID == "" {
			return invokeResult{}, errors.New("无效的图片编号")
		}
		if err := a.RemoveTask(req.ID); err != nil {
			return invokeResult{}, err
		}
		return invokeResult{Message: "已从列表移除，已生成的输出文件仍会保留", Level: "info"}, nil

	case "clear":
		hadTasks, err := a.ClearTasks()
		if err != nil {
			return invokeResult{}, err
		}
		if hadTasks {
			return invokeResult{Message: "列表已清空；已生成的输出文件仍保留在输出文件夹", Level: "info"}, nil
		}
		return invokeResult{}, nil

	case "start":
		var req startRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return invokeResult{}, errors.New("压缩参数无效")
		}
		if err := a.Start(req); err != nil {
			return invokeResult{}, err
		}
		return invokeResult{}, nil

	case "cancel":
		a.Cancel()
		return invokeResult{}, nil

	case "open_output":
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(payload), &req); err != nil || req.ID == "" {
			return invokeResult{}, errors.New("无效的图片编号")
		}
		path, err := a.outputPathFor(req.ID)
		if err != nil {
			return invokeResult{}, err
		}
		if err := revealFile(path); err != nil {
			return invokeResult{}, err
		}
		return invokeResult{}, nil

	case "open_output_dir":
		a.mu.Lock()
		dir := a.outputDir
		a.mu.Unlock()
		if dir == "" {
			return invokeResult{}, errors.New("尚未设置输出文件夹")
		}
		if err := openFolder(dir); err != nil {
			return invokeResult{}, err
		}
		return invokeResult{}, nil

	default:
		return invokeResult{}, fmt.Errorf("未知操作: %s", method)
	}
}

func addResult(stats AddStats) invokeResult {
	level := "info"
	if stats.Added == 0 || stats.Invalid > 0 || stats.Limit > 0 {
		level = "warn"
	}
	return invokeResult{Message: addStatsMessage(stats), Level: level}
}

func (a *App) outputPathFor(id string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.byID[id]
	if !ok || t.Status != "done" || t.OutputPath == "" {
		return "", errors.New("这张图片还没有压缩结果")
	}
	return t.OutputPath, nil
}
