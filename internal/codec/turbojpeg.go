package codec

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/windows"
)

// turbojpegDLLZst is the zstd-compressed official libjpeg-turbo 3.2.2 x64
// runtime. Embedding it compressed keeps the app to a single executable with a
// much smaller footprint while still invoking the vendor's SIMD codec.
//
//go:embed embedded/turbojpeg.dll.zst
var turbojpegDLLZst string

const (
	turboJPEGVersion = 3002000 // TURBOJPEG_VERSION_NUMBER in 3.2.2

	tjInitCompress   = 0
	tjInitDecompress = 1

	tjParamJPEGWidth    = 5
	tjParamJPEGHeight   = 6
	tjParamColorspace   = 8
	tjParamFastUpsample = 9
	tjParamFastDCT      = 10
	tjParamOptimize     = 11
	tjParamLossless     = 15
	tjParamSaveMarkers  = 25

	tjPixelGray = 6
	tjPixelRGBA = 7

	tjSubsampGray = 3

	tjColorspaceCMYK = 3
	tjColorspaceYCCK = 4
)

type tjScalingFactor struct {
	num   int32
	denom int32
}

var (
	tjOnce sync.Once
	tjErr  error
	tjDLL  *windows.DLL

	tj3InitVersion       *windows.Proc
	tj3Destroy           *windows.Proc
	tj3Set               *windows.Proc
	tj3Get               *windows.Proc
	tj3GetScalingFactors *windows.Proc
	tj3SetScalingFactor  *windows.Proc
	tj3DecompressHeader  *windows.Proc
	tj3Decompress8       *windows.Proc
	tj3Compress8         *windows.Proc
	tj3GetICCProfile     *windows.Proc
	tj3SetICCProfile     *windows.Proc
	tj3GetErrorStr       *windows.Proc
	tj3Free              *windows.Proc
)

// Init loads the embedded TurboJPEG runtime. It is safe to call concurrently.
func Init() error {
	tjOnce.Do(func() {
		path, err := materializeTurboJPEG()
		if err != nil {
			tjErr = fmt.Errorf("释放 JPEG 解码器失败: %w", err)
			return
		}
		dll, err := windows.LoadDLL(path)
		if err != nil {
			tjErr = fmt.Errorf("加载 JPEG 解码器失败: %w", err)
			return
		}
		procs := []struct {
			name string
			dst  **windows.Proc
		}{
			{"tj3InitVersion", &tj3InitVersion},
			{"tj3Destroy", &tj3Destroy},
			{"tj3Set", &tj3Set},
			{"tj3Get", &tj3Get},
			{"tj3GetScalingFactors", &tj3GetScalingFactors},
			{"tj3SetScalingFactor", &tj3SetScalingFactor},
			{"tj3DecompressHeader", &tj3DecompressHeader},
			{"tj3Decompress8", &tj3Decompress8},
			{"tj3Compress8", &tj3Compress8},
			{"tj3GetICCProfile", &tj3GetICCProfile},
			{"tj3SetICCProfile", &tj3SetICCProfile},
			{"tj3GetErrorStr", &tj3GetErrorStr},
			{"tj3Free", &tj3Free},
		}
		for _, item := range procs {
			proc, findErr := dll.FindProc(item.name)
			if findErr != nil {
				tjErr = fmt.Errorf("JPEG 解码器缺少入口 %s: %w", item.name, findErr)
				return
			}
			*item.dst = proc
		}
		tjDLL = dll
	})
	return tjErr
}

func materializeTurboJPEG() (string, error) {
	return materializeEmbeddedLibrary(turbojpegMeta, turbojpegDLLZst)
}

func decompressZstd(comp string, expectedLen int) ([]byte, error) {
	dec, err := zstd.NewReader(nil,
		zstd.WithDecoderMaxWindow(16<<20),
		zstd.WithDecoderConcurrency(1),
	)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	outCap := expectedLen
	if outCap < 0 {
		outCap = 0
	}
	raw, err := dec.DecodeAll([]byte(comp), make([]byte, 0, outCap))
	if err != nil {
		return nil, err
	}
	if expectedLen >= 0 && len(raw) != expectedLen {
		return nil, fmt.Errorf("解压长度不符: %d != %d", len(raw), expectedLen)
	}
	return raw, nil
}

// materializeEmbeddedLibrary extracts one of the zstd-compressed native codec
// DLLs to the user's cache. The content-addressed filename prevents one
// PicSqueeze version from loading a different library extracted by another
// version, and warm starts skip decompression when the cached file matches.
func materializeEmbeddedLibrary(meta embeddedBlobMeta, compressed string) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		cacheDir = os.TempDir()
	}
	dir := filepath.Join(cacheDir, "PicSqueeze", "runtime")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	wantBytes, err := hex.DecodeString(meta.sha256)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, meta.prefix+"-"+meta.sha256[:16]+".dll")
	if ok, _ := fileMatches(path, meta.rawLen, wantBytes); ok {
		return path, nil
	}

	data, err := decompressZstd(compressed, meta.rawLen)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != meta.sha256 {
		return "", fmt.Errorf("内嵌运行库 %s 校验失败", meta.prefix)
	}

	tmp, err := os.CreateTemp(dir, "."+meta.prefix+"-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Another PicSqueeze process may have extracted the same file first.
		if ok, _ := fileMatches(path, meta.rawLen, wantBytes); ok {
			_ = os.Remove(tmpName)
			return path, nil
		}
		_ = os.Remove(tmpName)
		return "", err
	}
	return path, nil
}

func fileMatches(path string, wantLen int, wantSHA []byte) (bool, error) {
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(wantLen) {
		return false, err
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(got)
	return string(sum[:len(wantSHA)]) == string(wantSHA), nil
}

// cPointer converts a pointer returned by native code. The pointee is native
// memory, never a Go object, so it is not moved or reclaimed by the Go GC.
func cPointer(ptr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&ptr))
}

func cString(ptr uintptr) string {
	if ptr == 0 {
		return ""
	}
	p := cPointer(ptr)
	for n := 0; n < 4096; n++ {
		if *(*byte)(unsafe.Add(p, n)) == 0 {
			return string(unsafe.Slice((*byte)(p), n))
		}
	}
	return string(unsafe.Slice((*byte)(p), 4096))
}

func turboError(handle uintptr) error {
	ptr, _, _ := tj3GetErrorStr.Call(handle)
	msg := cString(ptr)
	if msg == "" {
		msg = "unknown TurboJPEG error"
	}
	return errors.New(msg)
}

//go:uintptrescapes
func callTJ(handle uintptr, proc *windows.Proc, args ...uintptr) (uintptr, error) {
	r, _, _ := proc.Call(args...)
	if int32(r) != 0 {
		return r, turboError(handle)
	}
	return r, nil
}
