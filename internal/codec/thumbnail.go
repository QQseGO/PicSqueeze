package codec

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	"math"
	"runtime"
	"sort"
	"sync"
	"unsafe"

	"github.com/woozymasta/png"
	xdraw "golang.org/x/image/draw"
)

const thumbDecPoolSize = 4

var (
	thumbDecPool = make(chan uintptr, thumbDecPoolSize)

	scalingFactorsOnce sync.Once
	scalingFactors     []tjScalingFactor
)

func loadScalingFactors() []tjScalingFactor {
	scalingFactorsOnce.Do(func() {
		if err := Init(); err != nil {
			return
		}
		var n int32
		ptr, _, _ := tj3GetScalingFactors.Call(uintptr(unsafe.Pointer(&n)))
		if ptr == 0 || n <= 0 || n > 64 {
			return
		}
		raw := unsafe.Slice((*tjScalingFactor)(cPointer(ptr)), int(n))
		out := make([]tjScalingFactor, 0, len(raw))
		for _, f := range raw {
			if f.num > 0 && f.denom > 0 {
				out = append(out, f)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return int64(out[i].num)*int64(out[j].denom) < int64(out[j].num)*int64(out[i].denom)
		})
		scalingFactors = out
	})
	return scalingFactors
}

func tjScaled(dim int, f tjScalingFactor) int {
	return (dim*int(f.num) + int(f.denom) - 1) / int(f.denom)
}

func packScalingFactor(f tjScalingFactor) uintptr {
	return uintptr(uint32(f.num)) | (uintptr(uint32(f.denom)) << 32)
}

func chooseScalingFactor(width, height, maxDim int) tjScalingFactor {
	unscaled := tjScalingFactor{num: 1, denom: 1}
	maxSide := max(width, height)
	if maxSide <= maxDim {
		return unscaled
	}
	scale := float64(maxDim) / float64(maxSide)
	targetW := max(1, int(math.Round(float64(width)*scale)))
	targetH := max(1, int(math.Round(float64(height)*scale)))
	for _, f := range loadScalingFactors() {
		if tjScaled(width, f) >= targetW && tjScaled(height, f) >= targetH {
			return f
		}
	}
	return unscaled
}

func acquireThumbDecoder() (uintptr, error) {
	select {
	case dec := <-thumbDecPool:
		return dec, nil
	default:
	}
	if err := Init(); err != nil {
		return 0, err
	}
	dec, _, _ := tj3InitVersion.Call(tjInitDecompress, turboJPEGVersion)
	if dec == 0 {
		return 0, errors.New("初始化 JPEG 解码器失败")
	}
	_, _ = callTJ(dec, tj3Set, dec, tjParamSaveMarkers, 0)
	_, _ = callTJ(dec, tj3Set, dec, tjParamFastUpsample, 1)
	_, _ = callTJ(dec, tj3Set, dec, tjParamFastDCT, 1)
	return dec, nil
}

func releaseThumbDecoder(dec uintptr) {
	if dec == 0 {
		return
	}
	select {
	case thumbDecPool <- dec:
	default:
		tj3Destroy.Call(dec)
	}
}

func getTJParam(handle uintptr, param int) (int, error) {
	value, _, _ := tj3Get.Call(handle, uintptr(param))
	signed := int32(value)
	if signed < 0 {
		return 0, turboError(handle)
	}
	return int(signed), nil
}

// MakeThumb decodes an image, applies EXIF orientation, and returns a small
// JPEG thumbnail for the list UI. Thumbnails are generated on demand.
func MakeThumb(data []byte, maxDim int) ([]byte, error) {
	if maxDim < 8 || maxDim > 1024 {
		return nil, errors.New("缩略图尺寸无效")
	}
	format, err := DetectFormat(data)
	if err != nil {
		return nil, err
	}

	var src image.Image
	opaque := false
	switch format {
	case FormatJPEG:
		dec, err := acquireThumbDecoder()
		if err != nil {
			return nil, err
		}
		src, err = decodeJPEGThumbNRGBA(dec, data, maxDim)
		releaseThumbDecoder(dec)
		if err != nil {
			return nil, err
		}
		opaque = true
	case FormatPNG:
		src, err = png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
	case FormatHEIC:
		src, err = decodeHEICThumbNRGBA(data, maxDim)
		if err != nil {
			return nil, err
		}
		opaque = true
	default:
		return nil, ErrUnsupported
	}
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, errors.New("图片尺寸无效")
	}
	scale := math.Min(1, math.Min(float64(maxDim)/float64(width), float64(maxDim)/float64(height)))
	tw := max(1, int(math.Round(float64(width)*scale)))
	th := max(1, int(math.Round(float64(height)*scale)))
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	op := xdraw.Src
	if !opaque {
		background := color.NRGBA{R: 0xF3, G: 0xF4, B: 0xF6, A: 0xFF}
		for i := 0; i < len(dst.Pix); i += 4 {
			dst.Pix[i] = background.R
			dst.Pix[i+1] = background.G
			dst.Pix[i+2] = background.B
			dst.Pix[i+3] = background.A
		}
		op = xdraw.Over
	}
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, bounds, op, nil)
	var out bytes.Buffer
	if err := stdjpeg.Encode(&out, dst, &stdjpeg.Options{Quality: 82}); err != nil {
		return nil, fmt.Errorf("生成缩略图失败: %w", err)
	}
	return out.Bytes(), nil
}

// decodeJPEGThumbNRGBA uses TurboJPEG IDCT downscaling and direct RGBA output
// so large photos decode at a fraction of their full size and rotate only the
// already-shrunk image.
func decodeJPEGThumbNRGBA(dec uintptr, data []byte, maxDim int) (*image.NRGBA, error) {
	if len(data) == 0 {
		return nil, errors.New("空的 JPEG 文件")
	}
	unscaled := tjScalingFactor{num: 1, denom: 1}
	_, _ = callTJ(dec, tj3SetScalingFactor, dec, packScalingFactor(unscaled))
	_, err := callTJ(dec, tj3DecompressHeader,
		dec, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	runtime.KeepAlive(data)
	if err != nil {
		return nil, fmt.Errorf("无法读取 JPEG: %w", err)
	}
	width, err := getTJParam(dec, tjParamJPEGWidth)
	if err != nil {
		return nil, err
	}
	height, err := getTJParam(dec, tjParamJPEGHeight)
	if err != nil {
		return nil, err
	}
	if width <= 0 || height <= 0 || uint64(width)*uint64(height) > MaxPixels {
		return nil, ErrTooLarge
	}
	colorspace, err := getTJParam(dec, tjParamColorspace)
	if err != nil {
		return nil, err
	}
	if colorspace == tjColorspaceCMYK || colorspace == tjColorspaceYCCK {
		return nil, errors.New("CMYK/YCCK 印刷用 JPEG 暂不支持")
	}
	lossless, _ := getTJParam(dec, tjParamLossless)
	decW, decH := width, height
	if lossless == 0 {
		if f := chooseScalingFactor(width, height, maxDim); f != unscaled {
			if _, err := callTJ(dec, tj3SetScalingFactor, dec, packScalingFactor(f)); err == nil {
				decW = tjScaled(width, f)
				decH = tjScaled(height, f)
			}
		}
	}

	grayscale := colorspace == 2
	pixelFormat, bpp := tjPixelRGBA, 4
	if grayscale {
		pixelFormat, bpp = tjPixelGray, 1
	}
	orientation := jpegOrientation(data)
	outW, outH := transposeDimensions(decW, decH, orientation)

	if !grayscale && orientation == 1 {
		dst := image.NewNRGBA(image.Rect(0, 0, decW, decH))
		_, err = callTJ(dec, tj3Decompress8,
			dec,
			uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
			uintptr(unsafe.Pointer(&dst.Pix[0])),
			uintptr(decW*4), uintptr(pixelFormat),
		)
		runtime.KeepAlive(data)
		runtime.KeepAlive(dst.Pix)
		if err != nil {
			return nil, fmt.Errorf("解码 JPEG 失败: %w", err)
		}
		return dst, nil
	}

	raw := make([]byte, decW*decH*bpp)
	_, err = callTJ(dec, tj3Decompress8,
		dec,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(decW*bpp), uintptr(pixelFormat),
	)
	runtime.KeepAlive(data)
	runtime.KeepAlive(raw)
	if err != nil {
		return nil, fmt.Errorf("解码 JPEG 失败: %w", err)
	}
	pixels := raw
	if orientation >= 2 && orientation <= 8 {
		pixels = orientPixels(raw, decW, decH, bpp, orientation)
	}
	if !grayscale {
		return &image.NRGBA{Pix: pixels, Stride: outW * 4, Rect: image.Rect(0, 0, outW, outH)}, nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, outW, outH))
	for i, v := range pixels[:outW*outH] {
		d := i * 4
		dst.Pix[d] = v
		dst.Pix[d+1] = v
		dst.Pix[d+2] = v
		dst.Pix[d+3] = 0xFF
	}
	return dst, nil
}
