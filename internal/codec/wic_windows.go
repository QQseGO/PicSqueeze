package codec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	stdjpeg "image/jpeg"
	"math"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	coinitMultithreaded = 0x0
	clsctxInprocServer  = 0x1
	sOK                 = 0x00000000
	sFalse              = 0x00000001
	rpcEChangedMode     = 0x80010106

	wicDecodeMetadataCacheOnDemand = 0
	wicBitmapDitherTypeNone        = 0
	wicBitmapPaletteTypeCustom     = 0
	wicBitmapInterpolationModeFant = 3
	wicColorContextProfile         = 1

	vtUI2 = 18

	winCodecErrComponentNotFound = 0x88982F50
	winCodecErrUnknownImageFmt   = 0x88982F07
	ePointer                     = 0x80004003
	wicMaxConcurrency            = 4
)

var (
	wicMTAOnce sync.Once
	wicSem     = make(chan struct{}, wicMaxConcurrency)
)

func ensureWICMTA() {
	wicMTAOnce.Do(func() {
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			_, _, _ = procCoInitializeEx.Call(0, coinitMultithreaded)
			close(ready)
			select {}
		}()
		<-ready
	})
}

var (
	ole32DLL           = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize = ole32DLL.NewProc("CoUninitialize")
	procCoCreateInst   = ole32DLL.NewProc("CoCreateInstance")
	procPropVarClear   = ole32DLL.NewProc("PropVariantClear")

	// GUIDs verified against ziglang wincodec.h.
	clsidWICImagingFactory = windows.GUID{
		Data1: 0xcacaf262, Data2: 0x9370, Data3: 0x4615,
		Data4: [8]byte{0xa1, 0x3b, 0x9f, 0x55, 0x39, 0xda, 0x4c, 0x0a},
	}
	iidIWICImagingFactory = windows.GUID{
		Data1: 0xec5ec8a9, Data2: 0xc395, Data3: 0x4314,
		Data4: [8]byte{0x9c, 0x77, 0x54, 0xd7, 0xa9, 0x35, 0xff, 0x70},
	}
	guidWICPixelFormat32bppBGR = windows.GUID{
		Data1: 0x6fddc324, Data2: 0x4e03, Data3: 0x4bfe,
		Data4: [8]byte{0xb1, 0x85, 0x3d, 0x77, 0x76, 0x8d, 0xc9, 0x0e},
	}
	guidWICPixelFormat32bppRGBA = windows.GUID{
		Data1: 0xf5c7ad2d, Data2: 0x6a8d, Data3: 0x43dd,
		Data4: [8]byte{0xa7, 0xa8, 0xa2, 0x99, 0x35, 0x26, 0x1a, 0xe9},
	}
)

var (
	errHEICExtensionMissing = errors.New("系统未安装 HEIF / HEVC 图像扩展，请在 Microsoft Store 安装「HEIF 图像扩展」和「HEVC 视频扩展」后重试")

	exifQueryPaths = []string{
		"/app1/ifd/{ushort=274}",
		"/ifd/{ushort=274}",
	}
)

// comCall invokes method index on a COM object pointer using its vtable.
//go:uintptrescapes
func comCall(obj uintptr, methodIdx uintptr, args ...uintptr) uintptr {
	if obj == 0 {
		return ePointer
	}
	vtbl := *(*uintptr)(cPointer(obj))
	if vtbl == 0 {
		return ePointer
	}
	fn := *(*uintptr)(cPointer(vtbl + methodIdx*unsafe.Sizeof(uintptr(0))))
	if fn == 0 {
		return ePointer
	}
	var buf [16]uintptr
	var all []uintptr
	if 1+len(args) <= len(buf) {
		all = buf[:1+len(args)]
	} else {
		all = make([]uintptr, 1+len(args))
	}
	all[0] = obj
	copy(all[1:], args)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comCall(obj, 2) // IUnknown::Release
	}
}

func hresultErr(op string, hr uintptr) error {
	code := uint32(hr)
	if code == 0 {
		return nil
	}
	if code == winCodecErrComponentNotFound || code == winCodecErrUnknownImageFmt {
		return errHEICExtensionMissing
	}
	return fmt.Errorf("%s 失败 (HRESULT 0x%08X)", op, code)
}

func withWICFrame(data []byte, fn func(factory, frame uintptr, width, height, orientation int) error) error {
	if len(data) == 0 {
		return errors.New("空的 HEIC 文件")
	}
	defer runtime.KeepAlive(data)

	ensureWICMTA()
	wicSem <- struct{}{}
	defer func() { <-wicSem }()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	code := uint32(hr)
	if code == sOK || code == sFalse {
		defer procCoUninitialize.Call()
	} else if code != rpcEChangedMode {
		return hresultErr("初始化 COM", hr)
	}

	var factory uintptr
	hr, _, _ = procCoCreateInst.Call(
		uintptr(unsafe.Pointer(&clsidWICImagingFactory)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIWICImagingFactory)),
		uintptr(unsafe.Pointer(&factory)),
	)
	if err := hresultErr("创建 WIC 工厂", hr); err != nil {
		return err
	}
	if factory == 0 {
		return errors.New("创建 WIC 工厂失败: 返回空对象")
	}
	defer comRelease(factory)

	// IWICImagingFactory::CreateStream (vtable 14)
	var stream uintptr
	if err := hresultErr("创建 WIC 流", comCall(factory, 14, uintptr(unsafe.Pointer(&stream)))); err != nil {
		return err
	}
	if stream == 0 {
		return errors.New("创建 WIC 流失败: 返回空对象")
	}
	defer comRelease(stream)

	// IWICStream::InitializeFromMemory (vtable 16)
	hr = comCall(stream, 16, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	runtime.KeepAlive(data)
	if err := hresultErr("读取 HEIC 流", hr); err != nil {
		return err
	}

	// IWICImagingFactory::CreateDecoderFromStream (vtable 4)
	var decoder uintptr
	hr = comCall(factory, 4, stream, 0, wicDecodeMetadataCacheOnDemand, uintptr(unsafe.Pointer(&decoder)))
	runtime.KeepAlive(data)
	if err := hresultErr("打开 HEIC 解码器", hr); err != nil {
		return err
	}
	if decoder == 0 {
		return errors.New("打开 HEIC 解码器失败: 返回空对象")
	}
	defer comRelease(decoder)

	// IWICBitmapDecoder::GetFrame (vtable 13)
	var frame uintptr
	if err := hresultErr("读取 HEIC 主画面", comCall(decoder, 13, 0, uintptr(unsafe.Pointer(&frame)))); err != nil {
		return err
	}
	if frame == 0 {
		return errors.New("读取 HEIC 主画面失败: 返回空对象")
	}
	defer comRelease(frame)

	// IWICBitmapSource::GetSize (vtable 3)
	var w, h uint32
	if err := hresultErr("读取 HEIC 尺寸", comCall(frame, 3, uintptr(unsafe.Pointer(&w)), uintptr(unsafe.Pointer(&h)))); err != nil {
		return err
	}
	if w == 0 || h == 0 || uint64(w)*uint64(h) > MaxPixels {
		return ErrTooLarge
	}

	orientation := readWICOrientation(frame)
	err := fn(factory, frame, int(w), int(h), orientation)
	runtime.KeepAlive(data)
	return err
}

func readWICOrientation(frame uintptr) int {
	// IWICBitmapFrameDecode::GetMetadataQueryReader (vtable 8)
	var reader uintptr
	if uint32(comCall(frame, 8, uintptr(unsafe.Pointer(&reader)))) != 0 || reader == 0 {
		return 1
	}
	defer comRelease(reader)

	var pv [24]byte // PROPVARIANT on Windows x64
	for _, query := range exifQueryPaths {
		qPtr, err := windows.UTF16PtrFromString(query)
		if err != nil {
			continue
		}
		clearPV := func() {
			_, _, _ = procPropVarClear.Call(uintptr(unsafe.Pointer(&pv[0])))
			pv = [24]byte{}
		}
		// IWICMetadataQueryReader::GetMetadataByName (vtable 5)
		if uint32(comCall(reader, 5, uintptr(unsafe.Pointer(qPtr)), uintptr(unsafe.Pointer(&pv[0])))) == 0 {
			vt := binary.LittleEndian.Uint16(pv[0:2])
			val := int(binary.LittleEndian.Uint16(pv[8:10]))
			clearPV()
			if vt == vtUI2 && val >= 1 && val <= 8 {
				return val
			}
		} else {
			clearPV()
		}
	}
	return 1
}

func readWICColorProfile(factory, frame uintptr) []byte {
	// IWICImagingFactory::CreateColorContext (vtable 15)
	var ctx uintptr
	if uint32(comCall(factory, 15, uintptr(unsafe.Pointer(&ctx)))) != 0 || ctx == 0 {
		return nil
	}
	defer comRelease(ctx)

	// IWICBitmapFrameDecode::GetColorContexts (vtable 9)
	var actual uint32
	if uint32(comCall(frame, 9, 1, uintptr(unsafe.Pointer(&ctx)), uintptr(unsafe.Pointer(&actual)))) != 0 || actual == 0 {
		return nil
	}
	// IWICColorContext::GetType (vtable 6)
	var ccType uint32
	if uint32(comCall(ctx, 6, uintptr(unsafe.Pointer(&ccType)))) != 0 || ccType != wicColorContextProfile {
		return nil
	}
	// IWICColorContext::GetProfileBytes (vtable 7)
	var size uint32
	if uint32(comCall(ctx, 7, 0, 0, uintptr(unsafe.Pointer(&size)))) != 0 || size == 0 || size > maxICCProfileBytes {
		return nil
	}
	buf := make([]byte, size)
	var got uint32
	if uint32(comCall(ctx, 7, uintptr(size), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&got)))) != 0 || got == 0 {
		return nil
	}
	if got > size {
		got = size
	}
	return buf[:got]
}

func probeHEIC(data []byte) (Info, error) {
	var info Info
	err := withWICFrame(data, func(factory, frame uintptr, width, height, orientation int) error {
		displayW, displayH := width, height
		if orientation >= 5 {
			displayW, displayH = height, width
		}
		info = Info{
			Format:        FormatHEIC,
			Width:         width,
			Height:        height,
			DisplayWidth:  displayW,
			DisplayHeight: displayH,
			Orientation:   orientation,
		}
		return nil
	})
	return info, err
}

func wicConvertPixels(factory, source uintptr, dstFmt windows.GUID, width, height int, dst []byte) error {
	if width <= 0 || height <= 0 || len(dst) < width*height*4 {
		return errors.New("HEIC 像素缓冲区大小无效")
	}
	// IWICImagingFactory::CreateFormatConverter (vtable 10)
	var conv uintptr
	if err := hresultErr("创建 WIC 格式转换器", comCall(factory, 10, uintptr(unsafe.Pointer(&conv)))); err != nil {
		return err
	}
	if conv == 0 {
		return errors.New("创建 WIC 格式转换器失败: 返回空对象")
	}
	defer comRelease(conv)

	// IWICFormatConverter::Initialize (vtable 8)
	hr := comCall(conv, 8, source, uintptr(unsafe.Pointer(&dstFmt)), wicBitmapDitherTypeNone, 0, 0, wicBitmapPaletteTypeCustom)
	if err := hresultErr("转换 HEIC 像素格式", hr); err != nil {
		return err
	}
	stride := uint32(width * 4)
	// IWICBitmapSource::CopyPixels (vtable 7)
	hr = comCall(conv, 7, 0, uintptr(stride), uintptr(len(dst)), uintptr(unsafe.Pointer(&dst[0])))
	runtime.KeepAlive(dst)
	return hresultErr("读取 HEIC 像素", hr)
}

func (w *Worker) compressHEIC(data []byte, quality int) (Result, error) {
	started := time.Now()
	if quality < 1 || quality > 100 {
		return Result{}, fmt.Errorf("JPEG 质量必须在 1-100 之间，收到 %d", quality)
	}
	var (
		pixels      []byte
		width       int
		height      int
		orientation int
		icc         []byte
	)
	err := withWICFrame(data, func(factory, frame uintptr, iw, ih, orient int) error {
		width, height, orientation = iw, ih, orient
		icc = readWICColorProfile(factory, frame)
		buf := borrowBuf(&w.rawBuf, iw*ih*4)
		if err := wicConvertPixels(factory, frame, guidWICPixelFormat32bppBGR, iw, ih, buf); err != nil {
			return err
		}
		pixels = buf
		return nil
	})
	if err != nil {
		return Result{}, err
	}

	outW, outH := width, height
	if orientation >= 2 && orientation <= 8 {
		outW, outH = transposeDimensions(width, height, orientation)
		rot := borrowBuf(&w.rotBuf, len(pixels))
		pixels = orientPixelsInto(rot, pixels, width, height, 4, orientation)
	}
	subsamp := tjSubsamp420
	if quality >= 90 {
		subsamp = tjSubsamp444
	}
	return w.encodeJPEGPixels(pixels, outW, outH, 4, tjPixelBGRX, subsamp, quality, icc, orientation, started)
}

func decodeHEICThumbNRGBA(data []byte, maxDim int) (*image.NRGBA, error) {
	var dst *image.NRGBA
	err := withWICFrame(data, func(factory, frame uintptr, width, height, orientation int) error {
		scale := math.Min(1, math.Min(float64(maxDim)/float64(width), float64(maxDim)/float64(height)))
		tw := max(1, int(math.Round(float64(width)*scale)))
		th := max(1, int(math.Round(float64(height)*scale)))

		// IWICImagingFactory::CreateBitmapScaler (vtable 11)
		var source = frame
		if tw < width || th < height {
			var scaler uintptr
			if err := hresultErr("创建 WIC 缩放器", comCall(factory, 11, uintptr(unsafe.Pointer(&scaler)))); err == nil && scaler != 0 {
				defer comRelease(scaler)
				// IWICBitmapScaler::Initialize (vtable 8)
				if uint32(comCall(scaler, 8, frame, uintptr(tw), uintptr(th), wicBitmapInterpolationModeFant)) == 0 {
					source = scaler
				}
			}
		}
		var sw, sh uint32
		if uint32(comCall(source, 3, uintptr(unsafe.Pointer(&sw)), uintptr(unsafe.Pointer(&sh)))) != 0 || sw == 0 || sh == 0 {
			sw, sh = uint32(tw), uint32(th)
		}
		wInt, hInt := int(sw), int(sh)
		img := image.NewNRGBA(image.Rect(0, 0, wInt, hInt))
		if err := wicConvertPixels(factory, source, guidWICPixelFormat32bppRGBA, wInt, hInt, img.Pix); err != nil {
			return err
		}
		if orientation >= 2 && orientation <= 8 {
			outW, outH := transposeDimensions(wInt, hInt, orientation)
			pixels := orientPixels(img.Pix, wInt, hInt, 4, orientation)
			img = &image.NRGBA{Pix: pixels, Stride: outW * 4, Rect: image.Rect(0, 0, outW, outH)}
		}
		dst = img
		return nil
	})
	return dst, err
}

// DecodeHEICPreview renders a HEIC/HEIF file to JPEG bytes for WebView2 preview
// panes, because Chromium/WebView2 cannot natively display HEIC in <img> tags.
func DecodeHEICPreview(data []byte, maxDim, quality int) ([]byte, error) {
	img, err := decodeHEICThumbNRGBA(data, maxDim)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := stdjpeg.Encode(&out, img, &stdjpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("生成 HEIC 预览失败: %w", err)
	}
	return out.Bytes(), nil
}
