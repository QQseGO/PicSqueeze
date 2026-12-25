package codec

import (
	"bytes"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	"os"
	"testing"
)

func TestIntelVPLJPEG(t *testing.T) {
	if os.Getenv("PICSQUEEZE_SKIP_GPU_TESTS") == "1" {
		t.Skip("GPU tests disabled by env")
	}
	ok, msg := vplStatus()
	if !ok {
		t.Skipf("oneVPL unavailable: %s", msg)
	}
	t.Logf("oneVPL status: %s", msg)
	w := testWorker(t)
	src := encodeStdJPEG(t, patternImage(1280, 960, false), 96)
	res, attempted, err := w.compressJPEGVPL(src, 82)
	if err != nil {
		t.Fatalf("VPL encode failed: %v", err)
	}
	if !attempted {
		t.Fatal("VPL encode was not attempted")
	}
	if res.Width != 1280 || res.Height != 960 {
		t.Fatalf("unexpected dimensions %dx%d", res.Width, res.Height)
	}
	if len(res.Data) == 0 || len(res.Data) >= len(src) {
		t.Fatalf("unexpected VPL output size %d (source %d)", len(res.Data), len(src))
	}
	img, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatalf("decode VPL output: %v", err)
	}
	if img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 960 {
		t.Fatalf("decoded VPL size %v", img.Bounds())
	}
	t.Logf("VPL output %d bytes (source %d), duration=%s", len(res.Data), len(src), res.Duration)

	// ICC APP2 chunks are copied into the oneVPL output by the Go wrapper.
	iccPayload := append([]byte("ICC_PROFILE\x00"), 1, 1)
	iccPayload = append(iccPayload, bytes.Repeat([]byte{0x42}, 128)...)
	iccSeg := make([]byte, 4+len(iccPayload))
	iccSeg[0], iccSeg[1] = 0xFF, 0xE2
	iccSeg[2] = byte((len(iccPayload) + 2) >> 8)
	iccSeg[3] = byte((len(iccPayload) + 2) & 0xff)
	copy(iccSeg[4:], iccPayload)
	withICC := append(append(append([]byte{}, src[:2]...), iccSeg...), src[2:]...)
	res2, attempted, err := w.compressJPEGVPL(withICC, 82)
	if err != nil || !attempted {
		t.Fatalf("VPL encode with ICC: attempted=%v err=%v", attempted, err)
	}
	if !bytes.Contains(res2.Data, iccPayload) {
		t.Fatal("ICC APP2 payload not preserved in VPL JPEG output")
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(res2.Data)); err != nil {
		t.Fatalf("VPL JPEG with ICC does not decode: %v", err)
	}
}

func TestIntelVPLJPEGOrientation(t *testing.T) {
	if os.Getenv("PICSQUEEZE_SKIP_GPU_TESTS") == "1" {
		t.Skip("GPU tests disabled by env")
	}
	if ok, msg := vplStatus(); !ok {
		t.Skipf("oneVPL unavailable: %s", msg)
	}
	w := testWorker(t)
	width, height := 640, 480
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	colors := [4]color.NRGBA{{R: 230, G: 30, B: 30, A: 255}, {R: 30, G: 210, B: 40, A: 255}, {R: 30, G: 60, B: 225, A: 255}, {R: 240, G: 210, B: 30, A: 255}}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			q := 0
			if x >= width/2 {
				q++
			}
			if y >= height/2 {
				q += 2
			}
			img.SetNRGBA(x, y, colors[q])
		}
	}
	src := withOrientation(encodeStdJPEG(t, img, 98), 6)
	res, attempted, err := w.compressJPEGVPL(src, 82)
	if err != nil || !attempted {
		t.Fatalf("VPL orientation encode: attempted=%v err=%v", attempted, err)
	}
	if res.Width != height || res.Height != width {
		t.Fatalf("wrong VPL output dims %dx%d, want %dx%d", res.Width, res.Height, height, width)
	}
	if jpegOrientation(res.Data) != 1 {
		t.Fatal("VPL output carries EXIF orientation")
	}
	out, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		x, y int
		want color.NRGBA
	}{{120, 120, colors[2]}, {360, 120, colors[0]}, {120, 360, colors[3]}, {360, 360, colors[1]}}
	for _, c := range checks {
		got := color.NRGBAModel.Convert(out.At(c.x, c.y)).(color.NRGBA)
		if colorDistance(got, c.want) > 40 {
			t.Errorf("VPL pixel (%d,%d) = %v, want ~%v", c.x, c.y, got, c.want)
		}
	}
}
