package codec

import "fmt"

// GPUInfo describes one vendor's JPEG acceleration path.
type GPUInfo struct {
	Vendor      string `json:"vendor"`
	Accelerator string `json:"accelerator"`
	Available   bool   `json:"available"`
	Detail      string `json:"detail,omitempty"`
}

// GPUStatus is surfaced in the UI so users can see which JPEG path is active.
// PNG compression intentionally stays on CPU.
type GPUStatus struct {
	NVIDIA  GPUInfo `json:"nvidia"`
	Intel   GPUInfo `json:"intel"`
	Active  string  `json:"active"` // nvidia, intel, or cpu
	Summary string  `json:"summary"`
}

// GPUStatusInfo initializes (once) and reports available JPEG hardware paths.
// It is safe to call even on machines with no supported GPU.
func GPUStatusInfo() GPUStatus {
	status := GPUStatus{Active: "cpu"}
	status.NVIDIA = GPUInfo{Vendor: "NVIDIA", Accelerator: "NVJPEG"}
	if pool, err := nvGetPool(); err == nil && pool != nil {
		status.NVIDIA.Available = true
		status.NVIDIA.Detail = fmt.Sprintf("%d GPU 会话", pool.count)
	} else if err != nil {
		status.NVIDIA.Detail = err.Error()
	}
	status.Intel = intelGPUInfo()

	switch {
	case status.NVIDIA.Available:
		status.Active = "nvidia"
		status.Summary = "NVIDIA NVJPEG GPU 加速"
	case status.Intel.Available:
		status.Active = "intel"
		status.Summary = "Intel oneVPL / Quick Sync 编码"
	default:
		status.Summary = "仅 CPU（未检测到 NVIDIA NVJPEG / Intel oneVPL）"
	}
	return status
}
