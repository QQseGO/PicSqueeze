package codec

import (
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// psvpl.dll is built from native/psvpl.c. vplruntime.pack.zst contains the
// solid zstd-compressed oneVPL dispatcher and app-local MSVC runtime DLLs. The
// actual Quick Sync implementation (libmfx64-gen.dll) is discovered from the
// Intel graphics driver by the dispatcher.
//
//go:embed embedded/psvpl.dll.zst
var psvplDLLZst string

//go:embed embedded/vplruntime.pack.zst
var vplRuntimePackZst string

type vplAPI struct {
	helper     *windows.DLL
	probe      *windows.Proc
	encode     *windows.Proc
	free       *windows.Proc
	libvplPath string
	libvplPtr  *uint16
}

var (
	vplOnce    sync.Once
	vplInst    *vplAPI
	vplLoadErr error

	vplStatusOnce sync.Once
	vplStatusOK   bool
	vplStatusMsg  string

	vplAllowSWOnce sync.Once
	vplAllowSWVal  bool
)

const vplErrCap = 512

// Below this size CPU TurboJPEG is usually faster than a oneVPL session setup.
const vplMinPixels = 262_144

func vplAllowSoftware() bool {
	vplAllowSWOnce.Do(func() {
		vplAllowSWVal = os.Getenv("PICSQUEEZE_VPL_ALLOW_SOFTWARE") == "1"
	})
	return vplAllowSWVal
}

// materializeVPLRuntime extracts fixed-name files (libvpl.dll and app-local
// MSVC runtime DLLs) from the solid zstd bundle into a content-addressed
// folder. The helper loads libvpl.dll with LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR so
// those dependencies are resolved from this same folder.
func materializeVPLRuntime() (string, error) {
	if len(vplBundleFiles) == 0 {
		return "", errors.New("oneVPL 运行库未嵌入")
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		cacheDir = os.TempDir()
	}
	dir := filepath.Join(cacheDir, "PicSqueeze", "runtime", "vpl-"+vplBundleSHA256[:16])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Warm-start fast path: skip decompression when every file already exists
	// with the expected size.
	allPresent := true
	for _, meta := range vplBundleFiles {
		path := filepath.Join(dir, meta.name)
		if info, statErr := os.Stat(path); statErr != nil || info.Size() != int64(meta.rawLen) {
			allPresent = false
			break
		}
	}
	if allPresent {
		return filepath.Join(dir, "libvpl.dll"), nil
	}

	rawPack, err := decompressZstd(vplRuntimePackZst, -1)
	if err != nil {
		return "", fmt.Errorf("解压 oneVPL 运行库失败: %w", err)
	}
	if len(rawPack) < 4 {
		return "", errors.New("oneVPL 运行库包损坏")
	}
	count := int(binary.LittleEndian.Uint32(rawPack[:4]))
	if count != len(vplBundleFiles) {
		return "", errors.New("oneVPL 运行库清单不匹配")
	}
	pos := 4
	for i := 0; i < count; i++ {
		if pos+2 > len(rawPack) {
			return "", errors.New("oneVPL 运行库包损坏")
		}
		nameLen := int(binary.LittleEndian.Uint16(rawPack[pos : pos+2]))
		pos += 2
		if pos+nameLen+4 > len(rawPack) {
			return "", errors.New("oneVPL 运行库包损坏")
		}
		name := string(rawPack[pos : pos+nameLen])
		pos += nameLen
		dataLen := int(binary.LittleEndian.Uint32(rawPack[pos : pos+4]))
		pos += 4
		if dataLen < 0 || pos+dataLen > len(rawPack) {
			return "", errors.New("oneVPL 运行库包损坏")
		}
		content := rawPack[pos : pos+dataLen]
		pos += dataLen
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return "", errors.New("oneVPL 运行库文件名无效")
		}
		meta := vplBundleFiles[i]
		if name != meta.name || len(content) != meta.rawLen {
			return "", fmt.Errorf("oneVPL 运行库条目 %s 不匹配", name)
		}
		sum := sha256.Sum256(content)
		if hex.EncodeToString(sum[:]) != meta.sha256 {
			return "", fmt.Errorf("oneVPL 运行库条目 %s 校验失败", name)
		}
		path := filepath.Join(dir, name)
		if info, statErr := os.Stat(path); statErr == nil && info.Size() == int64(len(content)) {
			continue
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, content, 0o600); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			if info, statErr := os.Stat(path); statErr == nil && info.Size() == int64(len(content)) {
				continue
			}
			return "", err
		}
	}
	if pos != len(rawPack) {
		return "", errors.New("oneVPL 运行库包包含多余数据")
	}
	return filepath.Join(dir, "libvpl.dll"), nil
}

func loadVPL() (*vplAPI, error) {
	vplOnce.Do(func() {
		libvplPath, err := materializeVPLRuntime()
		if err != nil {
			vplLoadErr = fmt.Errorf("释放 oneVPL 运行库失败: %w", err)
			return
		}
		helperPath, err := materializeEmbeddedLibrary(psvplMeta, psvplDLLZst)
		if err != nil {
			vplLoadErr = fmt.Errorf("释放 oneVPL 辅助模块失败: %w", err)
			return
		}
		helper, err := windows.LoadDLL(helperPath)
		if err != nil {
			vplLoadErr = fmt.Errorf("加载 oneVPL 辅助模块失败: %w", err)
			return
		}
		api := &vplAPI{helper: helper, libvplPath: libvplPath}
		resolve := []struct {
			name string
			dst  **windows.Proc
		}{
			{"psvpl_probe", &api.probe},
			{"psvpl_encode_jpeg", &api.encode},
			{"psvpl_free", &api.free},
		}
		for _, item := range resolve {
			proc, findErr := helper.FindProc(item.name)
			if findErr != nil {
				vplLoadErr = fmt.Errorf("oneVPL 辅助模块缺少入口 %s: %w", item.name, findErr)
				return
			}
			*item.dst = proc
		}
		api.libvplPtr, err = windows.UTF16PtrFromString(libvplPath)
		if err != nil {
			vplLoadErr = err
			return
		}
		vplInst = api
	})
	return vplInst, vplLoadErr
}

func vplErrText(buf []byte) string {
	for i, b := range buf {
		if b == 0 {
			if i == 0 {
				return ""
			}
			return string(buf[:i])
		}
	}
	return string(buf)
}

func (a *vplAPI) callProbe(allowSoftware bool) (bool, string) {
	var errBuf [vplErrCap]byte
	allow := uintptr(0)
	if allowSoftware {
		allow = 1
	}
	rc := nvCall(a.probe,
		uintptr(unsafe.Pointer(a.libvplPtr)), allow,
		uintptr(unsafe.Pointer(&errBuf[0])), uintptr(len(errBuf)),
	)
	if int32(rc) == 1 {
		return true, ""
	}
	msg := vplErrText(errBuf[:])
	if msg == "" {
		msg = "未检测到可用的 Intel oneVPL JPEG 编码器"
	}
	return false, msg
}

// vplStatus caches whether oneVPL can encode JPEG. Normal builds only accept
// hardware (Quick Sync) implementations. Setting PICSQUEEZE_VPL_ALLOW_SOFTWARE=1
// enables the oneVPL CPU reference implementation for verification on machines
// without an Intel GPU.
func vplStatus() (bool, string) {
	vplStatusOnce.Do(func() {
		api, err := loadVPL()
		if err != nil {
			vplStatusMsg = err.Error()
			return
		}
		ok, msg := api.callProbe(vplAllowSoftware())
		if !ok {
			vplStatusMsg = msg
			return
		}
		vplStatusOK = true
		if vplAllowSoftware() {
			vplStatusMsg = "CPU 参考实现（测试模式）"
		} else {
			vplStatusMsg = "Intel Quick Sync（oneVPL）"
		}
	})
	return vplStatusOK, vplStatusMsg
}

func intelGPUInfo() GPUInfo {
	info := GPUInfo{Vendor: "Intel", Accelerator: "oneVPL"}
	ok, message := vplStatus()
	info.Available = ok
	info.Detail = message
	return info
}

// decodeJPEGBGRX decodes a color JPEG to upright BGRX pixels for the oneVPL
// encoder. Grayscale and CMYK inputs return an error and stay on CPU.
func (w *Worker) decodeJPEGBGRX(data []byte, probed *Info) (pixels []byte, width, height, orientation int, err error) {
	if len(data) == 0 {
		return nil, 0, 0, 0, errors.New("空的 JPEG 文件")
	}
	var iw, ih, colorspace int
	if probed != nil {
		iw, ih = probed.Width, probed.Height
		colorspace = probed.colorspace
		orientation = probed.Orientation
	} else {
		_, err = callTJ(w.dec, tj3DecompressHeader,
			w.dec, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
		runtime.KeepAlive(data)
		if err != nil {
			return nil, 0, 0, 0, fmt.Errorf("无法读取 JPEG: %w", err)
		}
		iw, err = w.GetJPEGParam(w.dec, tjParamJPEGWidth)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		ih, err = w.GetJPEGParam(w.dec, tjParamJPEGHeight)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		if iw <= 0 || ih <= 0 || uint64(iw)*uint64(ih) > MaxPixels {
			return nil, 0, 0, 0, ErrTooLarge
		}
		colorspace, err = w.GetJPEGParam(w.dec, tjParamColorspace)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		orientation = jpegOrientation(data)
	}
	if colorspace == 2 {
		return nil, 0, 0, 0, errors.New("grayscale JPEG stays on CPU")
	}
	if colorspace == tjColorspaceCMYK || colorspace == tjColorspaceYCCK {
		return nil, 0, 0, 0, errors.New("CMYK/YCCK JPEG stays on CPU")
	}
	raw := borrowBuf(&w.rawBuf, iw*ih*4)
	_, err = callTJ(w.dec, tj3Decompress8,
		w.dec, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&raw[0])), uintptr(iw*4), uintptr(tjPixelBGRX),
	)
	runtime.KeepAlive(data)
	runtime.KeepAlive(raw)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("解码 JPEG 失败: %w", err)
	}
	outW, outH := transposeDimensions(iw, ih, orientation)
	if orientation >= 2 && orientation <= 8 {
		rot := borrowBuf(&w.rotBuf, len(raw))
		raw = orientPixelsInto(rot, raw, iw, ih, 4, orientation)
	}
	return raw, outW, outH, orientation, nil
}

// compressJPEGVPL encodes one JPEG through Intel oneVPL. The decoded surface
// comes from CPU TurboJPEG so color subsampling and orientation follow the
// normal CPU path. Only the expensive JPEG encoding step is moved to Quick
// Sync. attempted=false means oneVPL was unavailable, busy, or not applicable.
func (w *Worker) compressJPEGVPL(data []byte, quality int) (Result, bool, error) {
	res, attempted, _, _, _, _, err := w.compressJPEGVPLWithInfo(data, quality, nil)
	return res, attempted, err
}

func (w *Worker) compressJPEGVPLWithInfo(data []byte, quality int, probed *Info) (Result, bool, []byte, int, int, int, error) {
	ok, _ := vplStatus()
	if !ok || quality >= 90 {
		// oneVPL's RGBX/YUV420 encode uses 4:2:0; CPU preserves the 4:4:4
		// behavior promised for quality 90+.
		return Result{}, false, nil, 0, 0, 0, nil
	}
	if probed != nil && (probed.colorspace == 2 || probed.colorspace == tjColorspaceCMYK || probed.colorspace == tjColorspaceYCCK) {
		return Result{}, false, nil, 0, 0, 0, nil
	}
	api, err := loadVPL()
	if err != nil {
		return Result{}, false, nil, 0, 0, 0, err
	}
	pixels, outW, outH, orientation, err := w.decodeJPEGBGRX(data, probed)
	if err != nil {
		return Result{}, false, nil, 0, 0, 0, err // CPU handles the error or unsupported mode.
	}
	started := time.Now()
	allow := uintptr(0)
	if vplAllowSoftware() {
		allow = 1
	}
	var errBuf [vplErrCap]byte
	var outPtr uintptr
	var outLen uintptr
	rc := nvCall(api.encode,
		uintptr(unsafe.Pointer(api.libvplPtr)), allow,
		uintptr(unsafe.Pointer(&pixels[0])),
		uintptr(outW), uintptr(outH), uintptr(quality),
		uintptr(unsafe.Pointer(&outPtr)), uintptr(unsafe.Pointer(&outLen)),
		uintptr(unsafe.Pointer(&errBuf[0])), uintptr(len(errBuf)),
	)
	runtime.KeepAlive(pixels)
	runtime.KeepAlive(data)
	if outPtr != 0 {
		defer api.free.Call(outPtr)
	}
	if int32(rc) == 2 {
		// All pooled oneVPL sessions are busy; caller reuses decoded pixels on CPU.
		return Result{}, false, pixels, outW, outH, orientation, nil
	}
	if int32(rc) != 0 {
		msg := vplErrText(errBuf[:])
		if msg == "" {
			msg = "oneVPL JPEG 编码失败"
		}
		return Result{}, true, pixels, outW, outH, orientation, errors.New(msg)
	}
	if outPtr == 0 || outLen == 0 {
		return Result{}, true, pixels, outW, outH, orientation, errors.New("oneVPL 返回空 JPEG")
	}
	out := append([]byte(nil), unsafe.Slice((*byte)(cPointer(outPtr)), int(outLen))...)
	if len(out) < 4 || out[0] != 0xFF || out[1] != 0xD8 {
		return Result{}, true, pixels, outW, outH, orientation, errors.New("oneVPL 输出不是有效 JPEG")
	}
	if segments := jpegICCSegments(data); len(segments) > 0 {
		out = insertJPEGICCSegments(out, segments)
	}
	return Result{
		Data: out, Format: FormatJPEG, Width: outW, Height: outH,
		Orientation: orientation, Duration: time.Since(started),
	}, true, nil, 0, 0, 0, nil
}
