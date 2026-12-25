package codec

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"math/bits"
	"time"

	"github.com/woozymasta/png"
)

const (
	maxPNGColorMetadata  = 4 << 20
	maxRetainedPNGPixels = 16_000_000
	pngToJpegMinSide     = 256
	pngToJpegMinPixels  = 262_144
	pngToJpegMinUniq15  = 320
	pngToJpegMaxFlatPct = 40
	pngToJpegMaxSharpPct = 25
)

type pngMetadata struct {
	width, height int
	animated      bool
	hasTRNS       bool
	iccpPayload   []byte
	colorChunks   [][]byte // complete iCCP/sRGB/gAMA/cHRM chunks, in source order
}

// singlePNGBuffer retains one EncoderBuffer per single-goroutine Worker.
// Unlike a per-worker sync.Pool, it is never cleared mid-batch by the GC and
// avoids pool locking overhead.
type singlePNGBuffer struct {
	buf *png.EncoderBuffer
}

func newPNGEncoderPool() *singlePNGBuffer {
	return &singlePNGBuffer{}
}

func (p *singlePNGBuffer) Get() *png.EncoderBuffer {
	if p.buf == nil {
		return &png.EncoderBuffer{}
	}
	b := p.buf
	p.buf = nil
	return b
}

func (p *singlePNGBuffer) Put(buf *png.EncoderBuffer) {
	p.buf = buf
}

func parsePNG(data []byte, collectColor bool) (pngMetadata, error) {
	var meta pngMetadata
	if len(data) < 8 || !bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return meta, errors.New("不是有效的 PNG 文件")
	}
	pos := 8
	sawIHDR, sawIEND := false, false
	colorBytes := 0
	for pos+12 <= len(data) {
		length := uint64(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		end := uint64(pos) + 12 + length
		if length > uint64(len(data)) || end > uint64(len(data)) {
			return meta, errors.New("PNG 数据不完整")
		}
		chunkEnd := int(end)
		if !sawIHDR {
			if chunkType != "IHDR" || length != 13 {
				return meta, errors.New("PNG 缺少 IHDR")
			}
			meta.width = int(binary.BigEndian.Uint32(data[pos+8 : pos+12]))
			meta.height = int(binary.BigEndian.Uint32(data[pos+12 : pos+16]))
			if meta.width <= 0 || meta.height <= 0 {
				return meta, errors.New("PNG 尺寸无效")
			}
			if uint64(meta.width)*uint64(meta.height) > MaxPixels {
				return meta, ErrTooLarge
			}
			sawIHDR = true
		}
		switch chunkType {
		case "acTL":
			meta.animated = true
		case "tRNS":
			meta.hasTRNS = true
		case "iCCP", "sRGB", "gAMA", "cHRM":
			if chunkType == "iCCP" && len(meta.iccpPayload) == 0 && pos+8 <= chunkEnd-4 {
				meta.iccpPayload = data[pos+8 : chunkEnd-4]
			}
			if collectColor && colorBytes+int(length) <= maxPNGColorMetadata {
				meta.colorChunks = append(meta.colorChunks, data[pos:chunkEnd])
				colorBytes += int(length)
			}
		case "IEND":
			sawIEND = true
		}
		pos = chunkEnd
		if sawIEND {
			break
		}
	}
	if !sawIHDR || !sawIEND {
		return meta, errors.New("PNG 数据不完整")
	}
	return meta, nil
}

func probePNG(data []byte) (Info, error) {
	meta, err := parsePNG(data, false)
	if err != nil {
		return Info{}, err
	}
	if meta.animated {
		return Info{}, ErrAnimatedPNG
	}
	return Info{
		Format: FormatPNG, Width: meta.width, Height: meta.height,
		DisplayWidth: meta.width, DisplayHeight: meta.height, Orientation: 1,
	}, nil
}

func (w *Worker) compressPNG(data []byte, opts Options, cached *pngMetadata) (Result, error) {
	started := time.Now()
	level := opts.PNGLevel
	if level < 1 || level > 9 {
		return Result{}, fmt.Errorf("PNG 压缩级别必须在 1-9 之间，收到 %d", level)
	}
	var meta pngMetadata
	if cached != nil {
		meta = *cached
	} else {
		var err error
		meta, err = parsePNG(data, true)
		if err != nil {
			return Result{}, err
		}
	}
	if meta.animated {
		return Result{}, ErrAnimatedPNG
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return Result{}, fmt.Errorf("解码 PNG 失败: %w", err)
	}
	if bounds := img.Bounds(); bounds.Dx() != meta.width || bounds.Dy() != meta.height {
		return Result{}, errors.New("PNG 尺寸校验失败")
	}

	var candidateJPEG Result
	hasCandidateJPEG := false
	if opts.PNGToJPEG && opts.JPEGQuality >= 1 && opts.JPEGQuality <= 100 {
		if bgrx, ok := w.opaquePhotoPNGToBGRX(img, meta); ok {
			subsamp := tjSubsamp420
			if opts.JPEGQuality >= 90 {
				subsamp = tjSubsamp444
			}
			icc := extractPNGICC(meta.iccpPayload)
			if jpgRes, jpgErr := w.encodeJPEGPixels(bgrx, meta.width, meta.height, 4, tjPixelBGRX, subsamp, opts.JPEGQuality, icc, 1, started); jpgErr == nil {
				// Fast path: skip the expensive lossless PNG encode when JPEG
				// is already at least 40% smaller than the source PNG.
				if len(jpgRes.Data) < len(data)*60/100 {
					return jpgRes, nil
				}
				candidateJPEG = jpgRes
				hasCandidateJPEG = true
			}
		}
	}

	var buf bytes.Buffer
	buf.Grow(len(data) + 4096)
	var pool png.EncoderBufferPool
	if uint64(meta.width)*uint64(meta.height) <= maxRetainedPNGPixels {
		pool = w.png
	}
	enc := png.Encoder{
		CompressionLevel: png.CompressionLevel(level),
		BufferPool:       pool,
	}
	if err := enc.Encode(&buf, img); err != nil {
		return Result{}, fmt.Errorf("编码 PNG 失败: %w", err)
	}
	out, err := insertPNGColorChunks(buf.Bytes(), meta.colorChunks)
	if err != nil {
		return Result{}, err
	}
	if hasCandidateJPEG && len(candidateJPEG.Data) < len(out)*65/100 && len(candidateJPEG.Data) < len(data) {
		return candidateJPEG, nil
	}
	return Result{
		Data: out, Format: FormatPNG, Width: meta.width, Height: meta.height,
		Orientation: 1, Duration: time.Since(started),
	}, nil
}

// extractPNGICC inflates the ICC profile from a PNG iCCP chunk payload. Any
// malformed or oversized profile is ignored so encoding still proceeds.
func extractPNGICC(payload []byte) []byte {
	nul := bytes.IndexByte(payload, 0)
	if nul <= 0 || nul > 79 || nul+2 >= len(payload) || payload[nul+1] != 0 {
		return nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(payload[nul+2:]))
	if err != nil {
		return nil
	}
	defer zr.Close()
	icc, err := io.ReadAll(io.LimitReader(zr, maxICCProfileBytes+1))
	if err != nil || len(icc) == 0 || len(icc) > maxICCProfileBytes {
		return nil
	}
	return icc
}

func absDiffInt(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}

// opaquePhotoPNGToBGRX returns BGRX pixels if img is a completely opaque,
// photo-like continuous-tone PNG worth converting to JPEG. Paletted, grayscale,
// tiny, transparent, synthetic-noisy, and flat UI screenshots return false.
func (w *Worker) opaquePhotoPNGToBGRX(img image.Image, meta pngMetadata) ([]byte, bool) {
	if meta.hasTRNS {
		return nil, false
	}
	width, height := meta.width, meta.height
	if width < pngToJpegMinSide || height < pngToJpegMinSide || uint64(width)*uint64(height) < pngToJpegMinPixels {
		return nil, false
	}
	switch img.(type) {
	case *image.Paletted, *image.Gray, *image.Gray16:
		return nil, false
	}

	bgrx := borrowBuf(&w.rawBuf, width*height*4)
	bounds := img.Bounds()
	switch src := img.(type) {
	case *image.RGBA:
		for y := 0; y < height; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+width*4]
			dRow := bgrx[y*width*4 : (y+1)*width*4]
			for x := 0; x < width*4; x += 4 {
				if sRow[x+3] != 0xFF {
					return nil, false
				}
				dRow[x] = sRow[x+2]
				dRow[x+1] = sRow[x+1]
				dRow[x+2] = sRow[x]
				dRow[x+3] = 0xFF
			}
		}
	case *image.NRGBA:
		for y := 0; y < height; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+width*4]
			dRow := bgrx[y*width*4 : (y+1)*width*4]
			for x := 0; x < width*4; x += 4 {
				if sRow[x+3] != 0xFF {
					return nil, false
				}
				dRow[x] = sRow[x+2]
				dRow[x+1] = sRow[x+1]
				dRow[x+2] = sRow[x]
				dRow[x+3] = 0xFF
			}
		}
	case *image.NRGBA64:
		for y := 0; y < height; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+width*8]
			dRow := bgrx[y*width*4 : (y+1)*width*4]
			for x := 0; x < width; x++ {
				si := x * 8
				if sRow[si+6] != 0xFF || sRow[si+7] != 0xFF {
					return nil, false
				}
				di := x * 4
				dRow[di] = sRow[si+4]
				dRow[di+1] = sRow[si+2]
				dRow[di+2] = sRow[si]
				dRow[di+3] = 0xFF
			}
		}
	case *image.RGBA64:
		for y := 0; y < height; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+width*8]
			dRow := bgrx[y*width*4 : (y+1)*width*4]
			for x := 0; x < width; x++ {
				si := x * 8
				if sRow[si+6] != 0xFF || sRow[si+7] != 0xFF {
					return nil, false
				}
				di := x * 4
				dRow[di] = sRow[si+4]
				dRow[di+1] = sRow[si+2]
				dRow[di+2] = sRow[si]
				dRow[di+3] = 0xFF
			}
		}
	default:
		for y := 0; y < height; y++ {
			dRow := bgrx[y*width*4 : (y+1)*width*4]
			for x := 0; x < width; x++ {
				r, g, b, a := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
				if a != 0xFFFF {
					return nil, false
				}
				di := x * 4
				dRow[di] = byte(b >> 8)
				dRow[di+1] = byte(g >> 8)
				dRow[di+2] = byte(r >> 8)
				dRow[di+3] = 0xFF
			}
		}
	}

	stepY := max(1, height/180)
	stepX := max(1, width/180)
	var seen [512]uint64 // 32,768 15-bit RGB buckets, stack-allocated
	for y := 0; y < height; y += stepY {
		row := bgrx[y*width*4 : (y+1)*width*4]
		for x := 0; x < width; x += stepX {
			i := x * 4
			bucket := (int(row[i]>>3) << 10) | (int(row[i+1]>>3) << 5) | int(row[i+2]>>3)
			seen[bucket>>6] |= 1 << (bucket & 63)
		}
	}
	uniq15 := 0
	for _, word := range seen {
		uniq15 += bits.OnesCount64(word)
	}
	if uniq15 < pngToJpegMinUniq15 {
		return nil, false
	}

	maxW := min(width, 2000)
	var totalPairs, flatPairs, sharpPairs int
	for y := 0; y < height; y += stepY {
		row := bgrx[y*width*4 : (y+1)*width*4]
		for x := 1; x < maxW; x++ {
			i := x * 4
			d := absDiffInt(int(row[i]), int(row[i-4])) +
				absDiffInt(int(row[i+1]), int(row[i-3])) +
				absDiffInt(int(row[i+2]), int(row[i-2]))
			totalPairs++
			if d == 0 {
				flatPairs++
			} else if d >= 120 {
				sharpPairs++
			}
		}
	}
	if totalPairs == 0 {
		return nil, false
	}
	if flatPairs*100 > totalPairs*pngToJpegMaxFlatPct {
		return nil, false
	}
	if sharpPairs*100 > totalPairs*pngToJpegMaxSharpPct {
		return nil, false
	}
	return bgrx, true
}

// insertPNGColorChunks copies only color-management chunks. EXIF, XMP, text,
// timestamps, and other ancillary data are intentionally dropped. When encoded
// has spare capacity (common because buf is pre-grown to len(input)+4096), the
// chunks are spliced in place without a second full-image allocation.
func insertPNGColorChunks(encoded []byte, chunks [][]byte) ([]byte, error) {
	if len(chunks) == 0 {
		return encoded, nil
	}
	const ihdrEnd = 8 + 4 + 4 + 13 + 4
	if len(encoded) < ihdrEnd || string(encoded[12:16]) != "IHDR" {
		return nil, errors.New("PNG 编码结果缺少 IHDR")
	}
	total := 0
	for _, chunk := range chunks {
		total += len(chunk)
	}
	if cap(encoded)-len(encoded) >= total {
		oldLen := len(encoded)
		encoded = encoded[:oldLen+total]
		copy(encoded[ihdrEnd+total:], encoded[ihdrEnd:oldLen])
		pos := ihdrEnd
		for _, chunk := range chunks {
			pos += copy(encoded[pos:], chunk)
		}
		return encoded, nil
	}
	out := make([]byte, 0, len(encoded)+total)
	out = append(out, encoded[:ihdrEnd]...)
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	out = append(out, encoded[ihdrEnd:]...)
	return out, nil
}
