package codec

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Format identifies a supported image container.
type Format string

const (
	FormatJPEG Format = "jpg"
	FormatPNG  Format = "png"
	FormatHEIC Format = "heic"
)

// MaxPixels bounds decoded memory for a single image. Large enough for current
// phone and full-frame cameras, small enough to reject decompression bombs.
const MaxPixels = 200_000_000

var (
	ErrUnsupported = errors.New("unsupported image format")
	ErrAnimatedPNG = errors.New("APNG 动图不受支持，文件未改动")
	ErrTooLarge    = fmt.Errorf("图片超过 %d 百万像素限制", MaxPixels/1_000_000)
)

// DetectFormat identifies JPEG/PNG/HEIC from their magic bytes, not the extension.
func DetectFormat(data []byte) (Format, error) {
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return FormatJPEG, nil
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return FormatPNG, nil
	}
	if isHEICMagic(data) {
		return FormatHEIC, nil
	}
	return "", ErrUnsupported
}

func isHEICBrand(brand []byte) bool {
	switch string(brand) {
	case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs":
		return true
	}
	return false
}

func isHEICMagic(data []byte) bool {
	if len(data) < 16 || string(data[4:8]) != "ftyp" {
		return false
	}
	major := data[8:12]
	if isHEICBrand(major) {
		return true
	}
	isMif := string(major) == "mif1" || string(major) == "msf1"
	boxSize := int(uint32(data[0])<<24 | uint32(data[1])<<16 | uint32(data[2])<<8 | uint32(data[3]))
	if boxSize < 16 {
		return false
	}
	end := boxSize
	if end > len(data) {
		end = len(data)
	}
	sawAVIF := false
	for pos := 16; pos+4 <= end; pos += 4 {
		b := data[pos : pos+4]
		if isHEICBrand(b) {
			return true
		}
		if string(b) == "avif" || string(b) == "avis" {
			sawAVIF = true
		}
	}
	return isMif && !sawAVIF
}

// FormatFromName returns the format implied by a JPG/JPEG/PNG/HEIC/HEIF extension.
func FormatFromName(name string) (Format, bool) {
	ext := strings.ToLower(name)
	switch {
	case strings.HasSuffix(ext, ".jpg"), strings.HasSuffix(ext, ".jpeg"), strings.HasSuffix(ext, ".jpe"):
		return FormatJPEG, true
	case strings.HasSuffix(ext, ".png"):
		return FormatPNG, true
	case strings.HasSuffix(ext, ".heic"), strings.HasSuffix(ext, ".heif"):
		return FormatHEIC, true
	default:
		return "", false
	}
}

// Info is lightweight metadata read before allocating full pixel buffers.
type Info struct {
	Format        Format
	Width         int // stored pixel width
	Height        int // stored pixel height
	DisplayWidth  int // upright width after applying EXIF orientation
	DisplayHeight int
	Orientation   int

	colorspace int
	hasICC     bool
}

// EstimatedMemory is deliberately conservative. It covers decoded pixels,
// orientation work, codec buffers, and the compressed input/output buffers.
func (i Info) EstimatedMemory(inputLen int) int64 {
	pixels := int64(i.DisplayWidth) * int64(i.DisplayHeight)
	if pixels <= 0 {
		pixels = int64(i.Width) * int64(i.Height)
	}
	if i.Format == FormatPNG {
		return pixels*20 + int64(inputLen)*3 + 64<<20
	}
	if i.Format == FormatHEIC {
		return pixels*16 + int64(inputLen)*3 + 64<<20
	}
	return pixels*12 + int64(inputLen)*3 + 48<<20
}

// Options controls the encoder.
type Options struct {
	JPEGQuality  int  // 1-100, used for lossy JPEG re-encoding (and PNG->JPEG when enabled)
	PNGLevel     int  // zlib level 1-9; higher is smaller and slower
	HardwareJPEG bool // use NVIDIA NVJPEG / Intel oneVPL when a GPU path is available
	PNGToJPEG    bool // convert opaque photo-like PNGs to JPEG when significantly smaller
}

// DefaultOptions are the settings used by the UI and batch mode.
func DefaultOptions() Options {
	return Options{JPEGQuality: 82, PNGLevel: 6, HardwareJPEG: true}
}

// Result is a freshly encoded image. Data can be larger than the input; the
// caller chooses whether to keep the original bytes in that case.
type Result struct {
	Data        []byte
	Format      Format
	Width       int // upright pixel width
	Height      int // upright pixel height
	Orientation int
	Duration    time.Duration
}

const maxRetainedScratchBytes = 64 << 20 // retain per-worker scratch up to 64 MiB (16 MP BGRX)

// Worker owns codec handles and scratch pools for one goroutine. Do not share a
// Worker between goroutines.
type Worker struct {
	dec        uintptr
	enc        uintptr
	encHasICC  bool
	png        *singlePNGBuffer
	rawBuf     []byte
	rotBuf     []byte
	probedData []byte
	probedInfo Info
	probedPNG  pngMetadata
	hasProbed  bool
}

func borrowBuf(slot *[]byte, size int) []byte {
	if cap(*slot) >= size {
		return (*slot)[:size]
	}
	buf := make([]byte, size)
	if size <= maxRetainedScratchBytes {
		*slot = buf
	}
	return buf
}

// NewWorker initializes per-thread TurboJPEG handles. Call Close when done.
func NewWorker() (*Worker, error) {
	if err := Init(); err != nil {
		return nil, err
	}
	w := &Worker{png: newPNGEncoderPool()}
	dec, _, _ := tj3InitVersion.Call(tjInitDecompress, turboJPEGVersion)
	if dec == 0 {
		return nil, errors.New("初始化 JPEG 解码器失败")
	}
	enc, _, _ := tj3InitVersion.Call(tjInitCompress, turboJPEGVersion)
	if enc == 0 {
		tj3Destroy.Call(dec)
		return nil, errors.New("初始化 JPEG 编码器失败")
	}
	w.dec, w.enc = dec, enc
	if err := w.SetJPEGParam(w.dec, tjParamSaveMarkers, 2); err != nil {
		w.Close()
		return nil, fmt.Errorf("配置 JPEG 解码器失败: %w", err)
	}
	return w, nil
}

// ClearProbe drops any cached header metadata held from the last Probe call.
func (w *Worker) ClearProbe() {
	if w == nil {
		return
	}
	w.probedData = nil
	w.probedPNG = pngMetadata{}
	w.hasProbed = false
}

func sameSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

// Close releases the worker's native handles.
func (w *Worker) Close() {
	if w == nil {
		return
	}
	w.ClearProbe()
	w.rawBuf = nil
	w.rotBuf = nil
	if w.png != nil {
		w.png.buf = nil
	}
	if w.enc != 0 {
		tj3Destroy.Call(w.enc)
		w.enc = 0
	}
	if w.dec != 0 {
		tj3Destroy.Call(w.dec)
		w.dec = 0
	}
}

// Probe reads dimensions and orientation without decoding the full image.
func (w *Worker) Probe(data []byte) (Info, error) {
	w.ClearProbe()
	format, err := DetectFormat(data)
	if err != nil {
		return Info{}, err
	}
	switch format {
	case FormatJPEG:
		info, err := w.probeJPEG(data)
		if err != nil {
			return Info{}, err
		}
		w.probedData = data
		w.probedInfo = info
		w.hasProbed = true
		return info, nil
	case FormatPNG:
		meta, err := parsePNG(data, true)
		if err != nil {
			return Info{}, err
		}
		if meta.animated {
			return Info{}, ErrAnimatedPNG
		}
		info := Info{
			Format: FormatPNG, Width: meta.width, Height: meta.height,
			DisplayWidth: meta.width, DisplayHeight: meta.height, Orientation: 1,
		}
		w.probedData = data
		w.probedInfo = info
		w.probedPNG = meta
		w.hasProbed = true
		return info, nil
	case FormatHEIC:
		return probeHEIC(data)
	default:
		return Info{}, ErrUnsupported
	}
}

func (w *Worker) SetJPEGParam(handle uintptr, param, value int) error {
	_, err := callTJ(handle, tj3Set, uintptr(handle), uintptr(param), uintptr(value))
	return err
}

func (w *Worker) GetJPEGParam(handle uintptr, param int) (int, error) {
	value, _, _ := tj3Get.Call(uintptr(handle), uintptr(param))
	signed := int32(value)
	if signed < 0 {
		return 0, turboError(handle)
	}
	return int(signed), nil
}
