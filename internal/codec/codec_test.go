package codec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	stdpng "image/png"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func testWorker(t *testing.T) *Worker {
	t.Helper()
	w, err := NewWorker()
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	t.Cleanup(w.Close)
	return w
}

func patternImage(width, height int, alpha bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i] = uint8((x*3 + y*5) % 256)
			img.Pix[i+1] = uint8((x*7 + y*2 + 40) % 256)
			img.Pix[i+2] = uint8((x + y*9 + 90) % 256)
			img.Pix[i+3] = 255
			if alpha && (x/17+y/13)%3 == 0 {
				img.Pix[i+3] = uint8((x*11 + y*13) % 256)
			}
		}
	}
	return img
}

func encodeStdJPEG(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := stdjpeg.Encode(&buf, img, &stdjpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("encode test JPEG: %v", err)
	}
	return buf.Bytes()
}

func encodeStdPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := stdpng.Encoder{CompressionLevel: stdpng.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	return buf.Bytes()
}

func TestJPEGProbeAndCompress(t *testing.T) {
	w := testWorker(t)
	src := encodeStdJPEG(t, patternImage(640, 480, false), 97)
	info, err := w.Probe(src)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Format != FormatJPEG || info.Width != 640 || info.Height != 480 || info.Orientation != 1 {
		t.Fatalf("unexpected info: %+v", info)
	}
	res, err := w.Compress(src, FormatJPEG, Options{JPEGQuality: 80, PNGLevel: 6})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res.Format != FormatJPEG || res.Width != 640 || res.Height != 480 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(res.Data) >= len(src) {
		t.Fatalf("expected q80 output smaller than q97: got %d >= %d", len(res.Data), len(src))
	}
	img, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if img.Bounds().Dx() != 640 || img.Bounds().Dy() != 480 {
		t.Fatalf("unexpected decoded size: %v", img.Bounds())
	}
}

func TestJPEGGrayscale(t *testing.T) {
	w := testWorker(t)
	gray := image.NewGray(image.Rect(0, 0, 321, 211))
	for i := range gray.Pix {
		gray.Pix[i] = uint8((i*17 + i/211*31) % 256)
	}
	src := encodeStdJPEG(t, gray, 96)
	res, err := w.Compress(src, FormatJPEG, Options{JPEGQuality: 75})
	if err != nil {
		t.Fatalf("Compress grayscale: %v", err)
	}
	img, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatalf("decode grayscale output: %v", err)
	}
	if img.Bounds().Dx() != 321 || img.Bounds().Dy() != 211 {
		t.Fatalf("unexpected size: %v", img.Bounds())
	}
}

func TestPNGLossless(t *testing.T) {
	w := testWorker(t)
	rgba := patternImage(257, 193, true)
	gray := image.NewGray(image.Rect(0, 0, 223, 151))
	for i := range gray.Pix {
		gray.Pix[i] = uint8((i*29 + i/223*7) % 256)
	}
	rgba64 := image.NewNRGBA64(image.Rect(0, 0, 97, 83))
	for y := 0; y < 83; y++ {
		for x := 0; x < 97; x++ {
			i := rgba64.PixOffset(x, y)
			rgba64.Pix[i+0] = uint8(x * 7)
			rgba64.Pix[i+1] = uint8((x*3 + y*5) % 256)
			rgba64.Pix[i+2] = uint8(y * 11)
			rgba64.Pix[i+3] = uint8((x + y) * 13)
			rgba64.Pix[i+4] = uint8(x * 11)
			rgba64.Pix[i+5] = uint8(y * 17)
			rgba64.Pix[i+6] = uint8((x*5 + y*3) % 256)
			rgba64.Pix[i+7] = 255
		}
	}
	palette := make(color.Palette, 0, 32)
	for i := 0; i < 32; i++ {
		palette = append(palette, color.NRGBA{R: uint8(i * 8), G: uint8(255 - i*7), B: uint8(i * 3), A: uint8(255 - i*5)})
	}
	paletted := image.NewPaletted(image.Rect(0, 0, 131, 111), palette)
	for i := range paletted.Pix {
		paletted.Pix[i] = uint8((i + i/131*3) % len(palette))
	}
	cases := []struct {
		name string
		img  image.Image
	}{
		{"rgba8", rgba},
		{"gray8", gray},
		{"rgba16", rgba64},
		{"paletted", paletted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := encodeStdPNG(t, tc.img)
			info, err := w.Probe(src)
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if info.Width != tc.img.Bounds().Dx() || info.Height != tc.img.Bounds().Dy() {
				t.Fatalf("unexpected info: %+v", info)
			}
			for _, level := range []int{3, 6, 9} {
				res, err := w.Compress(src, FormatPNG, Options{JPEGQuality: 82, PNGLevel: level})
				if err != nil {
					t.Fatalf("Compress level %d: %v", level, err)
				}
				orig, err := stdpng.Decode(bytes.NewReader(src))
				if err != nil {
					t.Fatal(err)
				}
				got, err := stdpng.Decode(bytes.NewReader(res.Data))
				if err != nil {
					t.Fatalf("decode output: %v", err)
				}
				if orig.Bounds() != got.Bounds() {
					t.Fatalf("bounds changed: %v -> %v", orig.Bounds(), got.Bounds())
				}
				b := orig.Bounds()
				for y := b.Min.Y; y < b.Max.Y; y++ {
					for x := b.Min.X; x < b.Max.X; x++ {
						want := color.NRGBA64Model.Convert(orig.At(x, y)).(color.NRGBA64)
						have := color.NRGBA64Model.Convert(got.At(x, y)).(color.NRGBA64)
						if want != have {
							t.Fatalf("level %d pixel (%d,%d) changed: %v -> %v", level, x, y, want, have)
						}
					}
				}
			}
		})
	}
}

func TestJPEGOrientationRoundTrip(t *testing.T) {
	w := testWorker(t)
	// Four solid-color quadrants let us check orientation independently of the
	// codec's own transform math.
	img := image.NewNRGBA(image.Rect(0, 0, 64, 48))
	colors := [4]color.NRGBA{
		{R: 230, G: 30, B: 30, A: 255},
		{R: 30, G: 210, B: 40, A: 255},
		{R: 30, G: 60, B: 225, A: 255},
		{R: 240, G: 210, B: 30, A: 255},
	}
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			q := 0
			if x >= 32 {
				q++
			}
			if y >= 24 {
				q += 2
			}
			img.SetNRGBA(x, y, colors[q])
		}
	}
	src := withOrientation(encodeStdJPEG(t, img, 98), 6)
	info, err := w.Probe(src)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Orientation != 6 || info.Width != 64 || info.Height != 48 || info.DisplayWidth != 48 || info.DisplayHeight != 64 {
		t.Fatalf("unexpected oriented info: %+v", info)
	}
	res, err := w.Compress(src, FormatJPEG, Options{JPEGQuality: 95})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if res.Width != 48 || res.Height != 64 {
		t.Fatalf("unexpected output dims: %dx%d", res.Width, res.Height)
	}
	if jpegOrientation(res.Data) != 1 {
		t.Fatalf("output should not carry EXIF orientation")
	}
	got, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	// Rotating clockwise maps: new TL=old BL, TR=old TL, BL=old BR, BR=old TR.
	checks := []struct {
		x, y int
		want color.NRGBA
	}{
		{12, 12, colors[2]},
		{36, 12, colors[0]},
		{12, 50, colors[3]},
		{36, 50, colors[1]},
	}
	for _, c := range checks {
		gotColor := color.NRGBAModel.Convert(got.At(c.x, c.y)).(color.NRGBA)
		if colorDistance(gotColor, c.want) > 24 {
			t.Errorf("pixel (%d,%d): got %v, want approx %v", c.x, c.y, gotColor, c.want)
		}
	}
}

func colorDistance(a, b color.NRGBA) int {
	return int(math.Abs(float64(a.R)-float64(b.R))) +
		int(math.Abs(float64(a.G)-float64(b.G))) +
		int(math.Abs(float64(a.B)-float64(b.B)))
}

func TestOrientPixelsAllMappings(t *testing.T) {
	width, height := 3, 2
	src := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	// Each expected sequence is the upright pixel order for the orientation.
	expect := map[int][]byte{
		1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		2: {5, 6, 3, 4, 1, 2, 11, 12, 9, 10, 7, 8},
		3: {11, 12, 9, 10, 7, 8, 5, 6, 3, 4, 1, 2},
		4: {7, 8, 9, 10, 11, 12, 1, 2, 3, 4, 5, 6},
		5: {1, 2, 7, 8, 3, 4, 9, 10, 5, 6, 11, 12},
		6: {7, 8, 1, 2, 9, 10, 3, 4, 11, 12, 5, 6},
		7: {11, 12, 5, 6, 9, 10, 3, 4, 7, 8, 1, 2},
		8: {5, 6, 11, 12, 3, 4, 9, 10, 1, 2, 7, 8},
	}
	// The hand-written expectations above use a 3x2 grid whose pixels are:
	// [1 3 5]  -> row 0 is [1..4], [5..8], [9..12]
	// [7 9 11]
	for orientation := 1; orientation <= 8; orientation++ {
		got := orientPixels(src, width, height, 2, orientation)
		want := expect[orientation]
		if !bytes.Equal(got, want) {
			// Orientation 1 is returned unchanged only when called directly;
			// compare via a manual reimplementation to avoid trusting this table.
			t.Fatalf("orientation %d: got %v want %v", orientation, got, want)
		}
	}
}

func withOrientation(jpeg []byte, orientation int) []byte {
	// Minimal EXIF APP1: TIFF header + one IFD0 entry for Orientation.
	tiff := []byte{
		'I', 'I', 42, 0,
		8, 0, 0, 0,
		1, 0, // one IFD entry
		0x12, 0x01, // Orientation
		3, 0, // SHORT
		1, 0, 0, 0, // count
		byte(orientation), 0, 0, 0,
		0, 0, 0, 0, // no next IFD
	}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := make([]byte, 4+len(payload))
	segment[0], segment[1] = 0xFF, 0xE1
	binary.BigEndian.PutUint16(segment[2:4], uint16(len(payload)+2))
	copy(segment[4:], payload)
	out := make([]byte, 0, len(jpeg)+len(segment))
	out = append(out, jpeg[:2]...)
	out = append(out, segment...)
	out = append(out, jpeg[2:]...)
	return out
}

func TestJPEGOrientationParser(t *testing.T) {
	base := encodeStdJPEG(t, patternImage(20, 12, false), 90)
	for orientation := 1; orientation <= 8; orientation++ {
		if got := jpegOrientation(withOrientation(base, orientation)); got != orientation {
			t.Errorf("orientation %d parsed as %d", orientation, got)
		}
	}
	if got := jpegOrientation(base); got != 1 {
		t.Errorf("plain JPEG orientation = %d, want 1", got)
	}
	if got := jpegOrientation([]byte("not a jpeg")); got != 1 {
		t.Errorf("invalid JPEG orientation = %d, want 1", got)
	}
}

func TestPNGColorChunks(t *testing.T) {
	w := testWorker(t)
	base := encodeStdPNG(t, patternImage(40, 30, false))
	// Insert sRGB and tEXt chunks directly after IHDR.
	const insertAt = 33
	srgb := []byte{0, 0, 0, 1} // perceptual rendering intent
	extra := make([]byte, 0, 4+4+len(srgb)+4+4+4+2)
	crc := func(chunkType string, payload []byte) uint32 {
		c := crc32IEEE(append([]byte(chunkType), payload...))
		return c
	}
	extra = binary.BigEndian.AppendUint32(extra, uint32(len(srgb)))
	extra = append(extra, "sRGB"...)
	extra = append(extra, srgb...)
	extra = binary.BigEndian.AppendUint32(extra, crc("sRGB", srgb))
	text := []byte("Comment\x00private test")
	extra = binary.BigEndian.AppendUint32(extra, uint32(len(text)))
	extra = append(extra, "tEXt"...)
	extra = append(extra, text...)
	extra = binary.BigEndian.AppendUint32(extra, crc("tEXt", text))
	withMeta := append(append(append([]byte{}, base[:insertAt]...), extra...), base[insertAt:]...)

	res, err := w.Compress(withMeta, FormatPNG, Options{JPEGQuality: 82, PNGLevel: 6})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	meta, err := parsePNG(res.Data, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.colorChunks) != 1 || string(meta.colorChunks[0][4:8]) != "sRGB" {
		t.Fatalf("expected one preserved sRGB chunk, got %d chunks", len(meta.colorChunks))
	}
	if bytes.Contains(res.Data, []byte("private test")) {
		t.Fatalf("private tEXt data leaked into compressed output")
	}
}

func TestAPNGRejected(t *testing.T) {
	// parsePNG is the gate; no need to build a decodable APNG stream.
	base := encodeStdPNG(t, patternImage(10, 10, false))
	chunk := make([]byte, 12+8)
	binary.BigEndian.PutUint32(chunk[0:4], 8)
	copy(chunk[4:8], "acTL")
	copy(chunk[8:16], []byte{2, 0, 0, 0, 0, 0, 0, 0})
	withAPNG := append(append(append([]byte{}, base[:33]...), chunk...), base[33:]...)
	w := testWorker(t)
	if _, err := w.Probe(withAPNG); err != ErrAnimatedPNG {
		t.Fatalf("Probe APNG error = %v, want ErrAnimatedPNG", err)
	}
	if _, err := w.Compress(withAPNG, FormatPNG, Options{JPEGQuality: 82, PNGLevel: 6}); err != ErrAnimatedPNG {
		t.Fatalf("Compress APNG error = %v, want ErrAnimatedPNG", err)
	}
}

func TestSmallestOriginal(t *testing.T) {
	original := []byte("original-original")
	smaller := []byte("smaller")
	out, kept := SmallestOriginal(original, smaller)
	if kept || !bytes.Equal(out, smaller) {
		t.Fatal("smaller encoded output should win")
	}
	out, kept = SmallestOriginal(original, append(append([]byte{}, original...), 'x'))
	if !kept || !bytes.Equal(out, original) {
		t.Fatal("larger encoded output must keep original")
	}
}

func TestMakeThumb(t *testing.T) {
	src := encodeStdJPEG(t, patternImage(320, 200, false), 90)
	thumb, err := MakeThumb(withOrientation(src, 6), 64)
	if err != nil {
		t.Fatalf("MakeThumb: %v", err)
	}
	img, err := stdjpeg.Decode(bytes.NewReader(thumb))
	if err != nil {
		t.Fatalf("decode thumb: %v", err)
	}
	if img.Bounds().Dx() != 40 || img.Bounds().Dy() != 64 {
		t.Fatalf("unexpected thumb size: %v", img.Bounds())
	}

	// Verify IDCT downscaling kicks in for large JPEGs and preserves upright dims.
	f := chooseScalingFactor(1600, 1200, 176)
	if int64(f.num) >= int64(f.denom) {
		t.Fatalf("expected downscaling factor for 1600x1200->176, got %+v", f)
	}
	large := encodeStdJPEG(t, patternImage(1600, 1200, false), 90)
	for _, orient := range []int{1, 6} {
		input := large
		wantW, wantH := 176, 132
		if orient == 6 {
			input = withOrientation(large, 6)
			wantW, wantH = 132, 176
		}
		tb, err := MakeThumb(input, 176)
		if err != nil {
			t.Fatalf("MakeThumb large orient=%d: %v", orient, err)
		}
		im, err := stdjpeg.Decode(bytes.NewReader(tb))
		if err != nil {
			t.Fatalf("decode large thumb orient=%d: %v", orient, err)
		}
		if im.Bounds().Dx() != wantW || im.Bounds().Dy() != wantH {
			t.Fatalf("large thumb orient=%d size = %dx%d, want %dx%d", orient, im.Bounds().Dx(), im.Bounds().Dy(), wantW, wantH)
		}
	}
}

func TestOrientPixelsTiled4And1BPP(t *testing.T) {
	refOrient := func(src []byte, w, h, bpp, orientation int) []byte {
		if orientation <= 1 {
			return src
		}
		outW, outH := transposeDimensions(w, h, orientation)
		dst := make([]byte, len(src))
		for y := 0; y < outH; y++ {
			for x := 0; x < outW; x++ {
				var sx, sy int
				switch orientation {
				case 2:
					sx, sy = w-1-x, y
				case 3:
					sx, sy = w-1-x, h-1-y
				case 4:
					sx, sy = x, h-1-y
				case 5:
					sx, sy = y, x
				case 6:
					sx, sy = y, h-1-x
				case 7:
					sx, sy = w-1-y, h-1-x
				case 8:
					sx, sy = w-1-y, x
				}
				copy(dst[(y*outW+x)*bpp:(y*outW+x+1)*bpp], src[(sy*w+sx)*bpp:(sy*w+sx+1)*bpp])
			}
		}
		return dst
	}
	const w, h = 41, 35 // larger than tile=32 and non-square
	for _, bpp := range []int{1, 4} {
		src := make([]byte, w*h*bpp)
		for i := range src {
			src[i] = byte((i*37 + i/13) % 251)
		}
		for orient := 1; orient <= 8; orient++ {
			got := orientPixels(src, w, h, bpp, orient)
			want := refOrient(src, w, h, bpp, orient)
			if !bytes.Equal(got, want) {
				t.Fatalf("bpp=%d orient=%d mismatch", bpp, orient)
			}
		}
	}
}

func TestPNGToJPEGSmartConversion(t *testing.T) {
	w := testWorker(t)
	// Build a 600x480 opaque continuous-tone image with rich 15-bit colors.
	photo := image.NewNRGBA(image.Rect(0, 0, 600, 480))
	for y := 0; y < 480; y++ {
		for x := 0; x < 600; x++ {
			i := photo.PixOffset(x, y)
			r := 128 + 60*math.Sin(float64(x)/13.0) + 40*math.Cos(float64(y)/17.0) + float64((x*7+y*11)%23)
			g := 128 + 55*math.Cos(float64(x+y)/19.0) + 35*math.Sin(float64(y)/11.0) + float64((x*5+y*13)%19)
			b := 128 + 50*math.Sin(float64(x-y)/15.0) + 45*math.Cos(float64(x)/21.0) + float64((x*3+y*17)%29)
			photo.Pix[i] = uint8(math.Max(0, math.Min(255, r)))
			photo.Pix[i+1] = uint8(math.Max(0, math.Min(255, g)))
			photo.Pix[i+2] = uint8(math.Max(0, math.Min(255, b)))
			photo.Pix[i+3] = 255
		}
	}
	src := encodeStdPNG(t, photo)

	// Disabled: must remain lossless PNG.
	resOff, err := w.Compress(src, FormatPNG, Options{JPEGQuality: 82, PNGLevel: 6, PNGToJPEG: false})
	if err != nil {
		t.Fatalf("PNGToJPEG=false: %v", err)
	}
	if resOff.Format != FormatPNG {
		t.Fatalf("expected PNG when PNGToJPEG=false, got %s", resOff.Format)
	}

	// Enabled: must convert to much smaller JPEG.
	resOn, err := w.Compress(src, FormatPNG, Options{JPEGQuality: 82, PNGLevel: 6, PNGToJPEG: true})
	if err != nil {
		t.Fatalf("PNGToJPEG=true: %v", err)
	}
	if resOn.Format != FormatJPEG {
		t.Fatalf("expected JPEG for opaque photo PNG, got %s", resOn.Format)
	}
	if len(resOn.Data) >= len(resOff.Data)/2 {
		t.Fatalf("expected JPEG much smaller than PNG: jpg=%d png=%d", len(resOn.Data), len(resOff.Data))
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(resOn.Data)); err != nil {
		t.Fatalf("converted JPEG failed to decode: %v", err)
	}

	// Transparent PNG: must stay lossless PNG even when PNGToJPEG=true.
	trans := patternImage(600, 480, true)
	transSrc := encodeStdPNG(t, trans)
	resTrans, err := w.Compress(transSrc, FormatPNG, Options{JPEGQuality: 82, PNGLevel: 6, PNGToJPEG: true})
	if err != nil {
		t.Fatalf("transparent PNG: %v", err)
	}
	if resTrans.Format != FormatPNG {
		t.Fatalf("transparent PNG must stay PNG, got %s", resTrans.Format)
	}
}

func TestHEICMagicAndAVIFRejection(t *testing.T) {
	heicHdr := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'h', 'e', 'i', 'c'}
	if f, err := DetectFormat(heicHdr); err != nil || f != FormatHEIC {
		t.Fatalf("heic header = (%q, %v), want heic", f, err)
	}
	mifHeic := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'h', 'e', 'v', 'c'}
	if f, err := DetectFormat(mifHeic); err != nil || f != FormatHEIC {
		t.Fatalf("mif1+hevc header = (%q, %v), want heic", f, err)
	}
	avifHdr := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'a', 'v', 'i', 'f'}
	if f, _ := DetectFormat(avifHdr); f == FormatHEIC {
		t.Fatalf("avif must not be detected as heic")
	}
	mifAvif := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1', 0, 0, 0, 0, 'm', 'i', 'f', '1', 'a', 'v', 'i', 'f'}
	if f, _ := DetectFormat(mifAvif); f == FormatHEIC {
		t.Fatalf("mif1+avif must not be detected as heic")
	}
	for _, name := range []string{"IMG_6552.HEIC", "photo.heif"} {
		if f, ok := FormatFromName(name); !ok || f != FormatHEIC {
			t.Fatalf("FormatFromName(%q) = (%q, %v), want (heic, true)", name, f, ok)
		}
	}
}

func TestComCallNilObjectSafe(t *testing.T) {
	if got := comCall(0, 2); uint32(got) != ePointer {
		t.Fatalf("comCall(0, 2) = 0x%08X, want 0x%08X", uint32(got), uint32(ePointer))
	}
}

func TestHEICConcurrentBatch(t *testing.T) {
	samplePath := filepath.Join("..", "..", "..", "IMG_6552.HEIC")
	data, err := os.ReadFile(samplePath)
	if err != nil {
		if os.IsNotExist(err) {
			t.Skipf("sample not present: %s", samplePath)
		}
		t.Fatalf("read %s: %v", samplePath, err)
	}
	w0 := testWorker(t)
	info0, err := w0.Probe(data)
	if err != nil {
		if errors.Is(err, errHEICExtensionMissing) {
			t.Skipf("HEIC extension unavailable: %v", err)
		}
		t.Fatalf("initial HEIC probe: %v", err)
	}

	const (
		numWorkers = 32
		numJobs    = 60
		numThumbs  = 4
	)
	jobs := make(chan int, numJobs)
	for i := 0; i < numJobs; i++ {
		jobs <- i
	}
	close(jobs)

	errCh := make(chan error, numJobs+numThumbs*4)
	opts := DefaultOptions()
	var wg sync.WaitGroup
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := NewWorker()
			if err != nil {
				errCh <- err
				return
			}
			defer w.Close()
			local := append([]byte(nil), data...)
			for range jobs {
				info, err := w.Probe(local)
				if err != nil {
					errCh <- err
					return
				}
				res, err := w.CompressWithInfo(local, FormatHEIC, opts, info)
				if err != nil {
					errCh <- err
					return
				}
				if res.Format != FormatJPEG || res.Width != info0.DisplayWidth || res.Height != info0.DisplayHeight {
					errCh <- errors.New("unexpected HEIC output format or dimensions")
					return
				}
				cfg, err := stdjpeg.DecodeConfig(bytes.NewReader(res.Data))
				if err != nil {
					errCh <- err
					return
				}
				if cfg.Width != info0.DisplayWidth || cfg.Height != info0.DisplayHeight {
					errCh <- errors.New("decoded JPEG dimensions mismatch")
					return
				}
			}
		}()
	}
	for i := 0; i < numThumbs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := append([]byte(nil), data...)
			for r := 0; r < 4; r++ {
				thumb, err := MakeThumb(local, 176)
				if err != nil {
					errCh <- err
					return
				}
				if _, err := stdjpeg.DecodeConfig(bytes.NewReader(thumb)); err != nil {
					errCh <- err
					return
				}
				prev, err := DecodeHEICPreview(local, 1024, 85)
				if err != nil {
					errCh <- err
					return
				}
				if _, err := stdjpeg.DecodeConfig(bytes.NewReader(prev)); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent HEIC failed: %v", err)
	}
}

func crc32IEEE(data []byte) uint32 {
	// Small local CRC-32 implementation so the test can build PNG chunks
	// without reaching into unexported helpers of the PNG package.
	crc := ^uint32(0)
	for _, b := range data {
		crc ^= uint32(b)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xEDB88320
			} else {
				crc >>= 1
			}
		}
	}
	return ^crc
}
