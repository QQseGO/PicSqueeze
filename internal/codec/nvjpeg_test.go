package codec

import (
	"bytes"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	"os"
	"testing"
)

func TestNVIDIAGPUJPEG(t *testing.T) {
	if os.Getenv("PICSQUEEZE_SKIP_GPU_TESTS") == "1" {
		t.Skip("GPU tests disabled by env")
	}
	pool, err := nvGetPool()
	if err != nil || pool == nil {
		t.Skipf("NVJPEG unavailable: %v", err)
	}
	t.Logf("NVJPEG pool sessions=%d", pool.count)
	w := testWorker(t)
	src := encodeStdJPEG(t, patternImage(1280, 960, false), 96)
	info, err := w.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	res, attempted, err := w.compressJPEGGPU(src, 82, info.Orientation, info.Width, info.Height)
	if err != nil {
		t.Fatalf("GPU compress failed: %v", err)
	}
	if !attempted {
		t.Fatal("GPU compress was not attempted")
	}
	if res.Width != 1280 || res.Height != 960 {
		t.Fatalf("unexpected dimensions %dx%d", res.Width, res.Height)
	}
	if len(res.Data) >= len(src) {
		t.Fatalf("GPU output did not shrink: %d >= %d", len(res.Data), len(src))
	}
	img, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 960 {
		t.Fatalf("decoded output size %v", img.Bounds())
	}
	t.Logf("GPU output %d bytes (source %d), duration=%s", len(res.Data), len(src), res.Duration)

	// Verify the public Compress path chooses the GPU route when enabled.
	res2, err := w.Compress(src, FormatJPEG, Options{JPEGQuality: 82, PNGLevel: 6, HardwareJPEG: true})
	if err != nil {
		t.Fatalf("Compress with hardware enabled: %v", err)
	}
	if len(res2.Data) == 0 {
		t.Fatal("empty output")
	}

	// Exercise ICC segment preservation through the GPU encode path.
	iccPayload := append([]byte("ICC_PROFILE\x00"), 1, 1)
	iccPayload = append(iccPayload, bytes.Repeat([]byte{0x42}, 128)...)
	iccSeg := make([]byte, 4+len(iccPayload))
	iccSeg[0], iccSeg[1] = 0xFF, 0xE2
	iccSeg[2] = byte((len(iccPayload) + 2) >> 8)
	iccSeg[3] = byte((len(iccPayload) + 2) & 0xff)
	copy(iccSeg[4:], iccPayload)
	withICC := append(append(append([]byte{}, src[:2]...), iccSeg...), src[2:]...)
	res3, attempted, err := w.compressJPEGGPU(withICC, 82, info.Orientation, info.Width, info.Height)
	if err != nil || !attempted {
		t.Fatalf("GPU compress with ICC: attempted=%v err=%v", attempted, err)
	}
	if !bytes.Contains(res3.Data, iccPayload) {
		t.Fatal("ICC APP2 payload not preserved in GPU JPEG output")
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(res3.Data)); err != nil {
		t.Fatalf("JPEG with inserted ICC does not decode: %v", err)
	}
}

func TestNVIDIAGPUJPEGOrientation(t *testing.T) {
	if os.Getenv("PICSQUEEZE_SKIP_GPU_TESTS") == "1" {
		t.Skip("GPU tests disabled by env")
	}
	if pool, err := nvGetPool(); err != nil || pool == nil {
		t.Skipf("NVJPEG unavailable: %v", err)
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
	info, err := w.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	res, attempted, err := w.compressJPEGGPU(src, 95, info.Orientation, info.Width, info.Height)
	if err != nil || !attempted {
		t.Fatalf("GPU orientation compress: attempted=%v err=%v", attempted, err)
	}
	if res.Width != height || res.Height != width {
		t.Fatalf("wrong output dims %dx%d, want %dx%d", res.Width, res.Height, height, width)
	}
	if jpegOrientation(res.Data) != 1 {
		t.Fatal("output carries EXIF orientation")
	}
	out, err := stdjpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	// Orientation 6 (rotate 90 CW): TL=old BL, TR=old TL, BL=old BR, BR=old TR.
	checks := []struct {
		x, y int
		want color.NRGBA
	}{{120, 120, colors[2]}, {360, 120, colors[0]}, {120, 360, colors[3]}, {360, 360, colors[1]}}
	for _, c := range checks {
		got := color.NRGBAModel.Convert(out.At(c.x, c.y)).(color.NRGBA)
		if colorDistance(got, c.want) > 30 {
			t.Errorf("pixel (%d,%d) = %v, want ~%v", c.x, c.y, got, c.want)
		}
	}
}

func TestNVIDIAGPUScratchRelease(t *testing.T) {
	if os.Getenv("PICSQUEEZE_SKIP_GPU_TESTS") == "1" {
		t.Skip("GPU tests disabled by env")
	}
	pool, err := nvGetPool()
	if err != nil || pool == nil {
		t.Skipf("NVJPEG unavailable: %v", err)
	}
	w := testWorker(t)
	src := encodeStdJPEG(t, patternImage(1024, 768, false), 95)
	info, err := w.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, attempted, err := w.compressJPEGGPU(src, 82, info.Orientation, info.Width, info.Height); err != nil || !attempted {
		t.Fatalf("initial GPU compress: attempted=%v err=%v", attempted, err)
	}
	ReleaseGPUScratch()
	sessions := make([]*nvSession, 0, pool.count)
	for i := 0; i < pool.count; i++ {
		s := pool.tryAcquire()
		if s == nil {
			break
		}
		sessions = append(sessions, s)
	}
	defer func() {
		for _, s := range sessions {
			pool.release(s)
		}
	}()
	if len(sessions) == 0 {
		t.Fatal("expected idle NVJPEG sessions after ReleaseGPUScratch")
	}
	for i, s := range sessions {
		if s.devA != 0 || s.devB != 0 || s.capA != 0 || s.capB != 0 || s.outBuf != nil {
			t.Fatalf("session %d scratch not freed: devA=%x capA=%d devB=%x capB=%d outBuf=%v",
				i, s.devA, s.capA, s.devB, s.capB, s.outBuf != nil)
		}
	}
	for _, s := range sessions {
		pool.release(s)
	}
	sessions = nil

	// Subsequent GPU compression must seamlessly reallocate and succeed.
	res, attempted, err := w.compressJPEGGPU(src, 82, info.Orientation, info.Width, info.Height)
	if err != nil || !attempted {
		t.Fatalf("post-release GPU compress: attempted=%v err=%v", attempted, err)
	}
	if _, err := stdjpeg.Decode(bytes.NewReader(res.Data)); err != nil {
		t.Fatalf("post-release JPEG decode failed: %v", err)
	}
}
