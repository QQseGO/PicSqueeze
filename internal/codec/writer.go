package codec

import (
	"errors"
	"fmt"
	"time"
)

// Compress encodes data at the requested settings. declaredFormat should be
// the format implied by the file extension; an empty value accepts either
// supported format. The returned data is always a valid re-encoded image, even
// if it is larger than the input; SmallestOriginal lets callers avoid bloat.
func (w *Worker) Compress(data []byte, declaredFormat Format, opts Options) (Result, error) {
	return w.compress(data, declaredFormat, opts, nil)
}

// CompressWithInfo reuses header metadata captured by an immediately preceding
// Probe call on the same Worker and byte slice, avoiding duplicate header scans.
func (w *Worker) CompressWithInfo(data []byte, declaredFormat Format, opts Options, info Info) (Result, error) {
	return w.compress(data, declaredFormat, opts, &info)
}

func (w *Worker) compress(data []byte, declaredFormat Format, opts Options, info *Info) (Result, error) {
	defer w.ClearProbe()
	format, err := DetectFormat(data)
	if err != nil {
		return Result{}, errors.New("不是有效的 JPG 或 PNG 图片")
	}
	if declaredFormat != "" && format != declaredFormat {
		return Result{}, errors.New("文件扩展名与实际格式不符，文件未改动")
	}
	reuse := info != nil && w.hasProbed && sameSlice(w.probedData, data) && w.probedInfo.Format == format
	switch format {
	case FormatJPEG:
		var probed *Info
		if reuse {
			p := w.probedInfo
			probed = &p
		}
		if opts.HardwareJPEG {
			// NVJPEG is tried first when a session is free. Any unsupported
			// image, busy GPU pool, or driver failure falls through to the
			// battle-tested TurboJPEG CPU path for the same file.
			if probed == nil {
				if p, probeErr := w.probeJPEG(data); probeErr == nil {
					probed = &p
				}
			}
			if probed != nil && probed.colorspace != 2 && probed.colorspace != tjColorspaceCMYK && probed.colorspace != tjColorspaceYCCK {
				if res, attempted, gpuErr := w.compressJPEGGPU(data, opts.JPEGQuality, probed.Orientation, probed.Width, probed.Height); gpuErr == nil && attempted {
					return res, nil
				}
				if probed.Width*probed.Height >= vplMinPixels {
					res, attempted, pixels, outW, outH, orient, vplErr := w.compressJPEGVPLWithInfo(data, opts.JPEGQuality, probed)
					if vplErr == nil && attempted {
						return res, nil
					}
					if len(pixels) > 0 {
						// Reuse pixels already decoded by decodeJPEGBGRX instead of
						// decoding the JPEG a second time on CPU.
						var icc []byte
						if probed.hasICC {
							icc, _ = w.readICCProfile()
						}
						return w.encodeJPEGPixels(pixels, outW, outH, 4, tjPixelBGRX, tjSubsamp420, opts.JPEGQuality, icc, orient, time.Now())
					}
				}
			}
		}
		return w.compressJPEG(data, opts.JPEGQuality, probed)
	case FormatPNG:
		var cached *pngMetadata
		if reuse {
			m := w.probedPNG
			cached = &m
		}
		return w.compressPNG(data, opts, cached)
	case FormatHEIC:
		return w.compressHEIC(data, opts.JPEGQuality)
	default:
		return Result{}, ErrUnsupported
	}
}

// SmallestOriginal returns whichever byte slice is smaller. When the original
// wins, the output is an exact copy and keptOriginal is true.
func SmallestOriginal(original, encoded []byte) (out []byte, keptOriginal bool) {
	if len(encoded) >= len(original) {
		return original, true
	}
	return encoded, false
}

// ValidateOptions rejects settings outside the ranges enforced by the codecs.
func ValidateOptions(opts Options) error {
	if opts.JPEGQuality < 1 || opts.JPEGQuality > 100 {
		return fmt.Errorf("JPEG 质量超出范围: %d", opts.JPEGQuality)
	}
	if opts.PNGLevel < 1 || opts.PNGLevel > 9 {
		return fmt.Errorf("PNG 压缩级别超出范围: %d", opts.PNGLevel)
	}
	return nil
}
