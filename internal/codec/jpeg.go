package codec

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
	"unsafe"
)

const (
	tjPixelBGRX        = 3
	tjParamQuality     = 3
	tjParamSubsamp     = 4
	tjSubsamp444       = 0
	tjSubsamp420       = 2
	maxICCProfileBytes = 8 << 20
)

func (w *Worker) probeJPEG(data []byte) (Info, error) {
	if len(data) == 0 {
		return Info{}, errors.New("空的 JPEG 文件")
	}
	_, err := callTJ(w.dec, tj3DecompressHeader,
		w.dec, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	runtime.KeepAlive(data)
	if err != nil {
		return Info{}, fmt.Errorf("无法读取 JPEG: %w", err)
	}
	width, err := w.GetJPEGParam(w.dec, tjParamJPEGWidth)
	if err != nil {
		return Info{}, fmt.Errorf("无法读取 JPEG 宽度: %w", err)
	}
	height, err := w.GetJPEGParam(w.dec, tjParamJPEGHeight)
	if err != nil {
		return Info{}, fmt.Errorf("无法读取 JPEG 高度: %w", err)
	}
	if width <= 0 || height <= 0 || uint64(width)*uint64(height) > MaxPixels {
		return Info{}, ErrTooLarge
	}
	colorspace, err := w.GetJPEGParam(w.dec, tjParamColorspace)
	if err != nil {
		return Info{}, fmt.Errorf("无法读取 JPEG 色彩空间: %w", err)
	}
	meta := parseJPEGHeader(data)
	displayW, displayH := width, height
	if meta.orientation >= 5 {
		displayW, displayH = height, width
	}
	return Info{
		Format: FormatJPEG, Width: width, Height: height,
		DisplayWidth: displayW, DisplayHeight: displayH, Orientation: meta.orientation,
		colorspace: colorspace, hasICC: meta.hasICC,
	}, nil
}

func (w *Worker) compressJPEG(data []byte, quality int, probed *Info) (Result, error) {
	started := time.Now()
	if quality < 1 || quality > 100 {
		return Result{}, fmt.Errorf("JPEG 质量必须在 1-100 之间，收到 %d", quality)
	}
	if len(data) == 0 {
		return Result{}, errors.New("空的 JPEG 文件")
	}
	var width, height, colorspace, orientation int
	var hasICC bool
	if probed != nil {
		width, height = probed.Width, probed.Height
		colorspace = probed.colorspace
		orientation = probed.Orientation
		hasICC = probed.hasICC
	} else {
		_, err := callTJ(w.dec, tj3DecompressHeader,
			w.dec, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
		runtime.KeepAlive(data)
		if err != nil {
			return Result{}, fmt.Errorf("无法读取 JPEG: %w", err)
		}
		width, err = w.GetJPEGParam(w.dec, tjParamJPEGWidth)
		if err != nil {
			return Result{}, err
		}
		height, err = w.GetJPEGParam(w.dec, tjParamJPEGHeight)
		if err != nil {
			return Result{}, err
		}
		if width <= 0 || height <= 0 {
			return Result{}, errors.New("JPEG 尺寸无效")
		}
		if uint64(width)*uint64(height) > MaxPixels {
			return Result{}, ErrTooLarge
		}
		colorspace, err = w.GetJPEGParam(w.dec, tjParamColorspace)
		if err != nil {
			return Result{}, err
		}
		meta := parseJPEGHeader(data)
		orientation = meta.orientation
		hasICC = meta.hasICC
	}
	grayscale := colorspace == 2
	if colorspace == tjColorspaceCMYK || colorspace == tjColorspaceYCCK {
		return Result{}, errors.New("CMYK/YCCK 印刷用 JPEG 暂不支持，文件未改动")
	}

	pixelFormat := tjPixelBGRX
	bpp := 4
	subsamp := tjSubsamp420
	if quality >= 90 {
		subsamp = tjSubsamp444
	}
	if grayscale {
		pixelFormat = tjPixelGray
		bpp = 1
		subsamp = tjSubsampGray
	}

	var icc []byte
	if hasICC {
		var err error
		icc, err = w.readICCProfile()
		if err != nil {
			return Result{}, fmt.Errorf("读取 JPEG 色彩配置失败: %w", err)
		}
	}

	raw := borrowBuf(&w.rawBuf, width*height*bpp)
	_, err := callTJ(w.dec, tj3Decompress8,
		w.dec,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(width*bpp), uintptr(pixelFormat),
	)
	runtime.KeepAlive(data)
	runtime.KeepAlive(raw)
	if err != nil {
		return Result{}, fmt.Errorf("解码 JPEG 失败: %w", err)
	}

	pixels := raw
	outW, outH := width, height
	if orientation >= 2 {
		outW, outH = transposeDimensions(width, height, orientation)
		rot := borrowBuf(&w.rotBuf, len(raw))
		pixels = orientPixelsInto(rot, raw, width, height, bpp, orientation)
	}
	return w.encodeJPEGPixels(pixels, outW, outH, bpp, pixelFormat, subsamp, quality, icc, orientation, started)
}

func (w *Worker) encodeJPEGPixels(pixels []byte, outW, outH, bpp, pixelFormat, subsamp, quality int, icc []byte, orientation int, started time.Time) (Result, error) {
	if len(pixels) == 0 {
		return Result{}, errors.New("JPEG 解码结果为空")
	}

	if err := w.SetJPEGParam(w.enc, tjParamQuality, quality); err != nil {
		return Result{}, fmt.Errorf("配置 JPEG 质量失败: %w", err)
	}
	if err := w.SetJPEGParam(w.enc, tjParamSubsamp, subsamp); err != nil {
		return Result{}, fmt.Errorf("配置 JPEG 色度采样失败: %w", err)
	}
	if err := w.SetJPEGParam(w.enc, tjParamOptimize, 1); err != nil {
		return Result{}, fmt.Errorf("配置 JPEG 优化失败: %w", err)
	}
	if len(icc) > 0 {
		if err := w.setICCProfile(w.enc, icc); err != nil {
			return Result{}, fmt.Errorf("写入 JPEG 色彩配置失败: %w", err)
		}
		w.encHasICC = true
		defer func() {
			_ = w.setICCProfile(w.enc, nil) // ICC belongs to one source image only.
			w.encHasICC = false
		}()
	} else if w.encHasICC {
		if err := w.setICCProfile(w.enc, nil); err != nil {
			return Result{}, fmt.Errorf("清除 JPEG 色彩配置失败: %w", err)
		}
		w.encHasICC = false
	}

	var dst uintptr
	var dstSize uintptr
	_, compressErr := callTJ(w.enc, tj3Compress8,
		w.enc,
		uintptr(unsafe.Pointer(&pixels[0])),
		uintptr(outW), uintptr(outW*bpp), uintptr(outH),
		uintptr(pixelFormat),
		uintptr(unsafe.Pointer(&dst)), uintptr(unsafe.Pointer(&dstSize)),
	)
	runtime.KeepAlive(pixels)
	if dst != 0 {
		defer tj3Free.Call(dst)
	}
	if compressErr != nil {
		return Result{}, fmt.Errorf("编码 JPEG 失败: %w", compressErr)
	}
	if dst == 0 || dstSize == 0 {
		return Result{}, errors.New("JPEG 编码器返回空结果")
	}
	out := make([]byte, int(dstSize))
	copy(out, unsafe.Slice((*byte)(cPointer(dst)), int(dstSize)))
	return Result{
		Data: out, Format: FormatJPEG, Width: outW, Height: outH,
		Orientation: orientation, Duration: time.Since(started),
	}, nil
}

func (w *Worker) readICCProfile() ([]byte, error) {
	var ptr uintptr
	var size uintptr
	_, err := callTJ(w.dec, tj3GetICCProfile,
		w.dec, uintptr(unsafe.Pointer(&ptr)), uintptr(unsafe.Pointer(&size)))
	if ptr != 0 {
		defer tj3Free.Call(ptr)
	}
	if err != nil {
		if ptr == 0 && strings.Contains(err.Error(), "No ICC profile") {
			return nil, nil
		}
		return nil, err
	}
	if ptr == 0 || size == 0 {
		return nil, nil
	}
	if size > maxICCProfileBytes {
		return nil, fmt.Errorf("ICC 配置过大 (%d 字节)", size)
	}
	return append([]byte(nil), unsafe.Slice((*byte)(cPointer(ptr)), int(size))...), nil
}

func (w *Worker) setICCProfile(handle uintptr, icc []byte) error {
	if len(icc) == 0 {
		_, err := callTJ(handle, tj3SetICCProfile, handle, 0, 0)
		return err
	}
	_, err := callTJ(handle, tj3SetICCProfile,
		handle, uintptr(unsafe.Pointer(&icc[0])), uintptr(len(icc)))
	runtime.KeepAlive(icc)
	return err
}

func transposeDimensions(width, height, orientation int) (int, int) {
	if orientation >= 5 && orientation <= 8 {
		return height, width
	}
	return width, height
}

// orientPixels returns an upright copy using the EXIF orientation mapping.
// bpp is 1 for grayscale JPEG data and 4 for BGRX/RGBA data.
func orientPixels(src []byte, width, height, bpp, orientation int) []byte {
	if orientation <= 1 || orientation > 8 {
		return src
	}
	dst := make([]byte, len(src))
	return orientPixelsInto(dst, src, width, height, bpp, orientation)
}

// orientPixelsInto writes an upright version of src into dst (len == len(src)).
// It hoists the orientation switch out of the hot loops, copies 4-bpp pixels as
// uint32 values, and tiles 90/270-degree transposes for cache locality.
func orientPixelsInto(dst, src []byte, width, height, bpp, orientation int) []byte {
	if orientation <= 1 || orientation > 8 {
		return src
	}
	if len(src) == 0 || width <= 0 || height <= 0 || len(dst) < len(src) {
		return dst[:0]
	}
	const tile = 32
	if bpp == 4 {
		n := width * height
		src32 := unsafe.Slice((*uint32)(unsafe.Pointer(&src[0])), n)
		dst32 := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), n)
		switch orientation {
		case 2:
			for y := 0; y < height; y++ {
				row := y * width
				for x := 0; x < width; x++ {
					dst32[row+x] = src32[row+width-1-x]
				}
			}
		case 3:
			for i := 0; i < n; i++ {
				dst32[i] = src32[n-1-i]
			}
		case 4:
			for y := 0; y < height; y++ {
				dRow := y * width
				sRow := (height - 1 - y) * width
				copy(dst32[dRow:dRow+width], src32[sRow:sRow+width])
			}
		case 5:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						for x := x0; x < xEnd; x++ {
							dst32[dRow+x] = src32[x*width+y]
						}
					}
				}
			}
		case 6:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						for x := x0; x < xEnd; x++ {
							dst32[dRow+x] = src32[(height-1-x)*width+y]
						}
					}
				}
			}
		case 7:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						sx := width - 1 - y
						for x := x0; x < xEnd; x++ {
							dst32[dRow+x] = src32[(height-1-x)*width+sx]
						}
					}
				}
			}
		case 8:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						sx := width - 1 - y
						for x := x0; x < xEnd; x++ {
							dst32[dRow+x] = src32[x*width+sx]
						}
					}
				}
			}
		}
		return dst[:len(src)]
	}
	if bpp == 1 {
		n := width * height
		switch orientation {
		case 2:
			for y := 0; y < height; y++ {
				row := y * width
				for x := 0; x < width; x++ {
					dst[row+x] = src[row+width-1-x]
				}
			}
		case 3:
			for i := 0; i < n; i++ {
				dst[i] = src[n-1-i]
			}
		case 4:
			for y := 0; y < height; y++ {
				dRow := y * width
				sRow := (height - 1 - y) * width
				copy(dst[dRow:dRow+width], src[sRow:sRow+width])
			}
		case 5:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						for x := x0; x < xEnd; x++ {
							dst[dRow+x] = src[x*width+y]
						}
					}
				}
			}
		case 6:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						for x := x0; x < xEnd; x++ {
							dst[dRow+x] = src[(height-1-x)*width+y]
						}
					}
				}
			}
		case 7:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						sx := width - 1 - y
						for x := x0; x < xEnd; x++ {
							dst[dRow+x] = src[(height-1-x)*width+sx]
						}
					}
				}
			}
		case 8:
			outW, outH := height, width
			for y0 := 0; y0 < outH; y0 += tile {
				yEnd := min(y0+tile, outH)
				for x0 := 0; x0 < outW; x0 += tile {
					xEnd := min(x0+tile, outW)
					for y := y0; y < yEnd; y++ {
						dRow := y * outW
						sx := width - 1 - y
						for x := x0; x < xEnd; x++ {
							dst[dRow+x] = src[x*width+sx]
						}
					}
				}
			}
		}
		return dst[:len(src)]
	}
	outW, outH := width, height
	if orientation >= 5 {
		outW, outH = height, width
	}
	for y := 0; y < outH; y++ {
		for x := 0; x < outW; x++ {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = width-1-x, y
			case 3:
				sx, sy = width-1-x, height-1-y
			case 4:
				sx, sy = x, height-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, height-1-x
			case 7:
				sx, sy = width-1-y, height-1-x
			case 8:
				sx, sy = width-1-y, x
			}
			copy(dst[(y*outW+x)*bpp:(y*outW+x+1)*bpp],
				src[(sy*width+sx)*bpp:(sy*width+sx+1)*bpp])
		}
	}
	return dst[:len(src)]
}
