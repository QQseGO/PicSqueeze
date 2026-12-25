package codec

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NVIDIA NVJPEG 12.4 plus the matching CUDA 12.4 runtime. Both are loaded
// dynamically; no CUDA Toolkit installation is required. The user's NVIDIA
// display driver supplies nvcuda.dll. If anything is missing or fails, callers
// fall back to the CPU JPEG path.
//
//go:embed embedded/nvjpeg64_12.dll.zst
var nvjpegDLLZst string

//go:embed embedded/cudart64_12.dll.zst
var cudartDLLZst string

const (
	nvjpegBackendDefault   = 0
	nvjpegBackendHybrid    = 1
	nvjpegBackendGpuHybrid = 2
	nvjpegBackendHardware  = 3

	nvjpegEncBackendGPU = 1

	// Reject malformed/truncated entropy-coded data instead of silently
	// emitting an image with gray or garbage rows. CPU TurboJPEG reports these
	// inputs as errors, so the GPU path must be just as strict.
	nvjpegFlagBitstreamStrict = 1 << 2

	nvjpegOutputRGBI = 5
	nvjpegInputRGBI  = 5

	nvjpegEncodingBaselineDCT = 0xC0

	nvjpegCss444 = 0
	nvjpegCss420 = 2

	cudaMemcpyHostToDevice = 1
	cudaMemcpyDeviceToHost = 2
	cudaStreamNonBlocking  = 1

	// Below this size CPU TurboJPEG is usually faster than a PCIe round trip.
	nvjpegMinPixels          = 262_144
	nvjpegMaxSessions        = 4
	nvMaxRetainedDeviceBytes = 64 << 20
	nvMaxRetainedOutBytes    = 32 << 20
)

type nvAPI struct {
	cudartDLL *windows.DLL
	nvjpegDLL *windows.DLL

	cudaGetDeviceCount        *windows.Proc
	cudaSetDevice             *windows.Proc
	cudaMalloc                *windows.Proc
	cudaFree                  *windows.Proc
	cudaMemcpy                *windows.Proc
	cudaMemGetInfo            *windows.Proc
	cudaStreamCreateWithFlags *windows.Proc
	cudaStreamSynchronize     *windows.Proc
	cudaStreamDestroy         *windows.Proc
	cudaGetErrorString        *windows.Proc

	nvjpegCreateEx                         *windows.Proc
	nvjpegDestroy                          *windows.Proc
	nvjpegGetImageInfo                     *windows.Proc
	nvjpegJpegStateCreate                  *windows.Proc
	nvjpegJpegStateDestroy                 *windows.Proc
	nvjpegDecode                           *windows.Proc
	nvjpegEncoderStateCreate               *windows.Proc
	nvjpegEncoderStateCreateWithBackend    *windows.Proc
	nvjpegEncoderStateDestroy              *windows.Proc
	nvjpegEncoderParamsCreate              *windows.Proc
	nvjpegEncoderParamsDestroy             *windows.Proc
	nvjpegEncoderParamsSetQuality          *windows.Proc
	nvjpegEncoderParamsSetOptimizedHuffman *windows.Proc
	nvjpegEncoderParamsSetSamplingFactors  *windows.Proc
	nvjpegEncoderParamsSetEncoding         *windows.Proc
	nvjpegEncodeGetBufferSize              *windows.Proc
	nvjpegEncodeImage                      *windows.Proc
	nvjpegEncodeRetrieveBitstream          *windows.Proc
}

var (
	nvAPIOnce sync.Once
	nvAPIInst *nvAPI
	nvAPIErr  error
)

func loadNVAPI() (*nvAPI, error) {
	nvAPIOnce.Do(func() {
		cudartPath, err := materializeEmbeddedLibrary(cudartMeta, cudartDLLZst)
		if err != nil {
			nvAPIErr = fmt.Errorf("释放 CUDA 运行库失败: %w", err)
			return
		}
		nvjpegPath, err := materializeEmbeddedLibrary(nvjpegMeta, nvjpegDLLZst)
		if err != nil {
			nvAPIErr = fmt.Errorf("释放 NVJPEG 失败: %w", err)
			return
		}
		cudartDLL, err := windows.LoadDLL(cudartPath)
		if err != nil {
			nvAPIErr = fmt.Errorf("加载 CUDA 运行库失败: %w", err)
			return
		}
		nvjpegDLL, err := windows.LoadDLL(nvjpegPath)
		if err != nil {
			nvAPIErr = fmt.Errorf("加载 NVJPEG 失败: %w", err)
			return
		}
		a := &nvAPI{cudartDLL: cudartDLL, nvjpegDLL: nvjpegDLL}
		if err := resolveNVProcs(a); err != nil {
			nvAPIErr = err
			return
		}
		nvAPIInst = a
	})
	return nvAPIInst, nvAPIErr
}

func resolveNVProcs(a *nvAPI) error {
	cuda := []struct {
		name string
		dst  **windows.Proc
	}{
		{"cudaGetDeviceCount", &a.cudaGetDeviceCount},
		{"cudaSetDevice", &a.cudaSetDevice},
		{"cudaMalloc", &a.cudaMalloc},
		{"cudaFree", &a.cudaFree},
		{"cudaMemcpy", &a.cudaMemcpy},
		{"cudaMemGetInfo", &a.cudaMemGetInfo},
		{"cudaStreamCreateWithFlags", &a.cudaStreamCreateWithFlags},
		{"cudaStreamSynchronize", &a.cudaStreamSynchronize},
		{"cudaStreamDestroy", &a.cudaStreamDestroy},
		{"cudaGetErrorString", &a.cudaGetErrorString},
	}
	for _, item := range cuda {
		p, err := a.cudartDLL.FindProc(item.name)
		if err != nil {
			return fmt.Errorf("CUDA 运行库缺少入口 %s: %w", item.name, err)
		}
		*item.dst = p
	}
	nvjpeg := []struct {
		name string
		dst  **windows.Proc
	}{
		{"nvjpegCreateEx", &a.nvjpegCreateEx},
		{"nvjpegDestroy", &a.nvjpegDestroy},
		{"nvjpegGetImageInfo", &a.nvjpegGetImageInfo},
		{"nvjpegJpegStateCreate", &a.nvjpegJpegStateCreate},
		{"nvjpegJpegStateDestroy", &a.nvjpegJpegStateDestroy},
		{"nvjpegDecode", &a.nvjpegDecode},
		{"nvjpegEncoderStateCreate", &a.nvjpegEncoderStateCreate},
		{"nvjpegEncoderStateCreateWithBackend", &a.nvjpegEncoderStateCreateWithBackend},
		{"nvjpegEncoderStateDestroy", &a.nvjpegEncoderStateDestroy},
		{"nvjpegEncoderParamsCreate", &a.nvjpegEncoderParamsCreate},
		{"nvjpegEncoderParamsDestroy", &a.nvjpegEncoderParamsDestroy},
		{"nvjpegEncoderParamsSetQuality", &a.nvjpegEncoderParamsSetQuality},
		{"nvjpegEncoderParamsSetOptimizedHuffman", &a.nvjpegEncoderParamsSetOptimizedHuffman},
		{"nvjpegEncoderParamsSetSamplingFactors", &a.nvjpegEncoderParamsSetSamplingFactors},
		{"nvjpegEncoderParamsSetEncoding", &a.nvjpegEncoderParamsSetEncoding},
		{"nvjpegEncodeGetBufferSize", &a.nvjpegEncodeGetBufferSize},
		{"nvjpegEncodeImage", &a.nvjpegEncodeImage},
		{"nvjpegEncodeRetrieveBitstream", &a.nvjpegEncodeRetrieveBitstream},
	}
	for _, item := range nvjpeg {
		p, err := a.nvjpegDLL.FindProc(item.name)
		if err != nil {
			return fmt.Errorf("NVJPEG 缺少入口 %s: %w", item.name, err)
		}
		*item.dst = p
	}
	return nil
}

func (a *nvAPI) cudaError(op string, result uintptr) error {
	code := int32(result)
	if code == 0 {
		return nil
	}
	message := fmt.Sprintf("cuda error %d", code)
	if ptr, _, _ := a.cudaGetErrorString.Call(result); ptr != 0 {
		if s := cString(ptr); s != "" {
			message = s
		}
	}
	return fmt.Errorf("%s: %s", op, message)
}

//go:uintptrescapes
func nvCall(proc *windows.Proc, args ...uintptr) uintptr {
	result, _, _ := proc.Call(args...)
	return result
}

func nvStatusError(op string, status uintptr) error {
	code := int32(status)
	if code == 0 {
		return nil
	}
	return fmt.Errorf("%s failed (NVJPEG status %d)", op, code)
}

func (a *nvAPI) cudaDeviceCount() (int, error) {
	var count int32
	if err := a.cudaError("cudaGetDeviceCount", nvCall(a.cudaGetDeviceCount, uintptr(unsafe.Pointer(&count)))); err != nil {
		return 0, err
	}
	return int(count), nil
}

func (a *nvAPI) initCUDA() (int, error) {
	count, err := a.cudaDeviceCount()
	if err != nil {
		return 0, err
	}
	if count < 1 {
		return 0, errors.New("未检测到 NVIDIA CUDA 设备")
	}
	if err := a.cudaError("cudaSetDevice", nvCall(a.cudaSetDevice, 0)); err != nil {
		return 0, err
	}
	var free, total uintptr
	_ = a.cudaError("cudaMemGetInfo", nvCall(a.cudaMemGetInfo, uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total))))
	sessions := 2
	switch {
	case total >= 10<<30:
		sessions = nvjpegMaxSessions
	case total >= 5<<30:
		sessions = 3
	}
	return sessions, nil
}

// nvImage mirrors nvjpegImage_t (NVJPEG_MAX_COMPONENT is 4).
type nvImage struct {
	channel [4]uintptr
	pitch   [4]uintptr
}

type nvSession struct {
	api       *nvAPI
	handle    uintptr
	decState  uintptr
	encState  uintptr
	encParams uintptr
	stream    uintptr
	backend   uintptr
	devA      uintptr
	devB      uintptr
	capA      uintptr
	capB      uintptr
	outBuf    []byte
}

func (a *nvAPI) newNVSession() (*nvSession, error) {
	if err := a.cudaError("cudaSetDevice", nvCall(a.cudaSetDevice, 0)); err != nil {
		return nil, err
	}
	s := &nvSession{api: a}
	if err := a.cudaError("cudaStreamCreateWithFlags", nvCall(a.cudaStreamCreateWithFlags, uintptr(unsafe.Pointer(&s.stream)), cudaStreamNonBlocking)); err != nil {
		return nil, err
	}
	cleanup := func() {
		if s.encParams != 0 {
			a.nvjpegEncoderParamsDestroy.Call(s.encParams)
		}
		if s.encState != 0 {
			a.nvjpegEncoderStateDestroy.Call(s.encState)
		}
		if s.decState != 0 {
			a.nvjpegJpegStateDestroy.Call(s.decState)
		}
		if s.handle != 0 {
			a.nvjpegDestroy.Call(s.handle)
		}
		if s.stream != 0 {
			a.cudaStreamDestroy.Call(s.stream)
		}
		if s.devA != 0 {
			a.cudaFree.Call(s.devA)
		}
		if s.devB != 0 {
			a.cudaFree.Call(s.devB)
		}
	}

	// Hardware NVDEC JPEG decode first, then progressively more compatible
	// backends. A backend accepted here may still reject progressive files;
	// those simply fall back to CPU for that image.
	var lastStatus uintptr = 1
	for _, backend := range []uintptr{nvjpegBackendHardware, nvjpegBackendGpuHybrid, nvjpegBackendHybrid, nvjpegBackendDefault} {
		var h uintptr
		status := nvCall(a.nvjpegCreateEx, backend, 0, 0, nvjpegFlagBitstreamStrict, uintptr(unsafe.Pointer(&h)))
		if int32(status) == 0 && h != 0 {
			s.handle = h
			s.backend = backend
			break
		}
		lastStatus = status
	}
	if s.handle == 0 {
		cleanup()
		return nil, fmt.Errorf("nvjpegCreateEx failed (NVJPEG status %d)", int32(lastStatus))
	}
	if status := nvCall(a.nvjpegJpegStateCreate, s.handle, uintptr(unsafe.Pointer(&s.decState))); int32(status) != 0 {
		cleanup()
		return nil, nvStatusError("nvjpegJpegStateCreate", status)
	}
	// The GPU encoder backend is preferred; the default state constructor is
	// kept as a compatibility fallback for older NVJPEG builds.
	status := nvCall(a.nvjpegEncoderStateCreateWithBackend, s.handle, uintptr(unsafe.Pointer(&s.encState)), nvjpegEncBackendGPU, s.stream)
	if int32(status) != 0 {
		status = nvCall(a.nvjpegEncoderStateCreate, s.handle, uintptr(unsafe.Pointer(&s.encState)), s.stream)
	}
	if status := int32(status); status != 0 {
		s.encState = 0
		cleanup()
		return nil, fmt.Errorf("nvjpegEncoderStateCreate failed (NVJPEG status %d)", status)
	}
	if status := nvCall(a.nvjpegEncoderParamsCreate, s.handle, uintptr(unsafe.Pointer(&s.encParams)), s.stream); int32(status) != 0 {
		s.encParams = 0
		cleanup()
		return nil, nvStatusError("nvjpegEncoderParamsCreate", status)
	}
	if err := a.cudaError("cudaStreamSynchronize", nvCall(a.cudaStreamSynchronize, s.stream)); err != nil {
		cleanup()
		return nil, err
	}
	return s, nil
}

type nvPool struct {
	api      *nvAPI
	sessions chan *nvSession
	count    int
}

var (
	nvPoolOnce sync.Once
	nvPoolInst *nvPool
	nvPoolErr  error
	nvPoolPtr  atomic.Pointer[nvPool]
)

// PrewarmGPU initializes the vendor acceleration pool early, outside any
// batch timer. It is safe to call when no supported GPU exists.
func PrewarmGPU() {
	_ = GPUStatusInfo()
}

func nvGetPool() (*nvPool, error) {
	nvPoolOnce.Do(func() {
		api, err := loadNVAPI()
		if err != nil {
			nvPoolErr = err
			return
		}
		maxSessions, err := api.initCUDA()
		if err != nil {
			nvPoolErr = err
			return
		}
		pool := &nvPool{api: api, sessions: make(chan *nvSession, maxSessions)}
		var firstErr error
		for i := 0; i < maxSessions; i++ {
			session, err := api.newNVSession()
			if err != nil {
				firstErr = err
				break
			}
			pool.sessions <- session
		}
		if len(pool.sessions) == 0 {
			if firstErr == nil {
				firstErr = errors.New("NVJPEG 会话初始化失败")
			}
			nvPoolErr = firstErr
			return
		}
		pool.count = len(pool.sessions)
		nvPoolInst = pool
		nvPoolPtr.Store(pool)
	})
	return nvPoolInst, nvPoolErr
}

func (p *nvPool) tryAcquire() *nvSession {
	select {
	case s := <-p.sessions:
		return s
	default:
		return nil
	}
}

func (p *nvPool) release(s *nvSession) {
	p.sessions <- s
}

func (s *nvSession) releaseScratch() {
	if s.devA != 0 || s.devB != 0 {
		nvCall(s.api.cudaStreamSynchronize, s.stream)
	}
	if s.devA != 0 {
		nvCall(s.api.cudaFree, s.devA)
		s.devA = 0
		s.capA = 0
	}
	if s.devB != 0 {
		nvCall(s.api.cudaFree, s.devB)
		s.devB = 0
		s.capB = 0
	}
	s.outBuf = nil
}

func (s *nvSession) trimOversizedBuffers() {
	needFreeA := s.devA != 0 && s.capA > nvMaxRetainedDeviceBytes
	needFreeB := s.devB != 0 && s.capB > nvMaxRetainedDeviceBytes
	if needFreeA || needFreeB {
		nvCall(s.api.cudaStreamSynchronize, s.stream)
	}
	if needFreeA {
		nvCall(s.api.cudaFree, s.devA)
		s.devA = 0
		s.capA = 0
	}
	if needFreeB {
		nvCall(s.api.cudaFree, s.devB)
		s.devB = 0
		s.capB = 0
	}
	if cap(s.outBuf) > nvMaxRetainedOutBytes {
		s.outBuf = nil
	}
}

// ReleaseGPUScratch frees cached CUDA device buffers and host bitstream scratch
// held by currently idle NVJPEG sessions without initializing CUDA.
func ReleaseGPUScratch() {
	pool := nvPoolPtr.Load()
	if pool == nil {
		return
	}
	acquired := make([]*nvSession, 0, pool.count)
	for i := 0; i < pool.count; i++ {
		s := pool.tryAcquire()
		if s == nil {
			break
		}
		acquired = append(acquired, s)
	}
	if len(acquired) == 0 {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_ = pool.api.cudaError("cudaSetDevice", nvCall(pool.api.cudaSetDevice, 0))
	for _, s := range acquired {
		s.releaseScratch()
		pool.release(s)
	}
}

func (a *nvAPI) ensureDeviceBuffer(ptr *uintptr, capacity *uintptr, size uintptr) error {
	if size == 0 {
		return errors.New("空的 GPU 缓冲区请求")
	}
	if *ptr != 0 && *capacity >= size {
		return nil
	}
	if *ptr != 0 {
		if err := a.cudaError("cudaFree", nvCall(a.cudaFree, *ptr)); err != nil {
			return err
		}
		*ptr = 0
		*capacity = 0
	}
	var devicePtr uintptr
	if err := a.cudaError("cudaMalloc", nvCall(a.cudaMalloc, uintptr(unsafe.Pointer(&devicePtr)), size)); err != nil {
		return err
	}
	*ptr = devicePtr
	*capacity = size
	return nil
}

// compressJPEGGPU attempts one image on an NVJPEG session. attempted=false
// means no GPU slot was free or the image is too small, so the caller should
// use CPU without treating anything as a failure.
func (w *Worker) compressJPEGGPU(data []byte, quality, orientation, width, height int) (Result, bool, error) {
	if width*height < nvjpegMinPixels {
		return Result{}, false, nil
	}
	pool, err := nvGetPool()
	if err != nil || pool == nil {
		return Result{}, false, err
	}
	session := pool.tryAcquire()
	if session == nil {
		return Result{}, false, nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer pool.release(session)
	res, err := session.compressJPEG(data, quality, orientation)
	return res, true, err
}

func (s *nvSession) compressJPEG(data []byte, quality, orientation int) (Result, error) {
	started := time.Now()
	a := s.api
	if len(data) == 0 {
		return Result{}, errors.New("空的 JPEG 数据")
	}
	if err := a.cudaError("cudaSetDevice", nvCall(a.cudaSetDevice, 0)); err != nil {
		return Result{}, err
	}
	defer s.trimOversizedBuffers()

	var components int32
	var subsampling int32
	var widths [8]int32
	var heights [8]int32
	if status := nvCall(a.nvjpegGetImageInfo,
		s.handle, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&components)),
		uintptr(unsafe.Pointer(&subsampling)),
		uintptr(unsafe.Pointer(&widths[0])), uintptr(unsafe.Pointer(&heights[0])),
	); int32(status) != 0 {
		return Result{}, nvStatusError("nvjpegGetImageInfo", status)
	}
	if components != 3 {
		return Result{}, errors.New("NVJPEG path only handles 3-component JPEGs")
	}
	width, height := int(widths[0]), int(heights[0])
	if width <= 0 || height <= 0 || uint64(width)*uint64(height) > MaxPixels {
		return Result{}, errors.New("JPEG 尺寸无效或超过限制")
	}
	pixelBytes := uintptr(width) * uintptr(height) * 4
	if err := a.ensureDeviceBuffer(&s.devA, &s.capA, pixelBytes); err != nil {
		return Result{}, err
	}

	decodeImage := nvImage{}
	decodeImage.channel[0] = s.devA
	decodeImage.pitch[0] = uintptr(width * 4)
	var status uintptr
	status = nvCall(a.nvjpegDecode,
		s.handle, s.decState,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		nvjpegOutputRGBI, uintptr(unsafe.Pointer(&decodeImage)), s.stream,
	)
	if int32(status) != 0 {
		return Result{}, nvStatusError("nvjpegDecode", status)
	}

	encodeSrc := s.devA
	encodeWidth, encodeHeight := width, height
	if orientation >= 2 && orientation <= 8 {
		if err := a.cudaError("cudaStreamSynchronize", nvCall(a.cudaStreamSynchronize, s.stream)); err != nil {
			return Result{}, err
		}
		hostPixels := make([]byte, int(pixelBytes))
		if err := a.cudaError("cudaMemcpy(D2H)", nvCall(a.cudaMemcpy,
			uintptr(unsafe.Pointer(&hostPixels[0])), s.devA, pixelBytes, cudaMemcpyDeviceToHost,
		)); err != nil {
			return Result{}, err
		}
		encodeWidth, encodeHeight = transposeDimensions(width, height, orientation)
		rotated := orientPixels(hostPixels, width, height, 4, orientation)
		if len(rotated) == 0 {
			return Result{}, errors.New("JPEG 方向处理后为空")
		}
		if err := a.ensureDeviceBuffer(&s.devB, &s.capB, pixelBytes); err != nil {
			return Result{}, err
		}
		if err := a.cudaError("cudaMemcpy(H2D)", nvCall(a.cudaMemcpy,
			s.devB, uintptr(unsafe.Pointer(&rotated[0])), pixelBytes, cudaMemcpyHostToDevice,
		)); err != nil {
			return Result{}, err
		}
		encodeSrc = s.devB
		runtime.KeepAlive(hostPixels)
		runtime.KeepAlive(rotated)
	}

	chroma := uintptr(nvjpegCss420)
	if quality >= 90 {
		chroma = nvjpegCss444
	}
	for _, call := range []struct {
		op   string
		proc *windows.Proc
		args []uintptr
	}{
		{"nvjpegEncoderParamsSetQuality", a.nvjpegEncoderParamsSetQuality, []uintptr{s.encParams, uintptr(quality), s.stream}},
		{"nvjpegEncoderParamsSetOptimizedHuffman", a.nvjpegEncoderParamsSetOptimizedHuffman, []uintptr{s.encParams, 1, s.stream}},
		{"nvjpegEncoderParamsSetSamplingFactors", a.nvjpegEncoderParamsSetSamplingFactors, []uintptr{s.encParams, chroma, s.stream}},
		{"nvjpegEncoderParamsSetEncoding", a.nvjpegEncoderParamsSetEncoding, []uintptr{s.encParams, nvjpegEncodingBaselineDCT, s.stream}},
	} {
		if st := nvCall(call.proc, call.args...); int32(st) != 0 {
			return Result{}, nvStatusError(call.op, st)
		}
	}

	var maxStreamLength uintptr
	if st := nvCall(a.nvjpegEncodeGetBufferSize, s.handle, s.encParams, uintptr(encodeWidth), uintptr(encodeHeight), uintptr(unsafe.Pointer(&maxStreamLength))); int32(st) != 0 {
		return Result{}, nvStatusError("nvjpegEncodeGetBufferSize", st)
	}
	if maxStreamLength == 0 {
		return Result{}, errors.New("NVJPEG 编码缓冲区大小为 0")
	}
	if uintptr(len(s.outBuf)) < maxStreamLength {
		s.outBuf = make([]byte, int(maxStreamLength))
	}

	encodeImage := nvImage{}
	encodeImage.channel[0] = encodeSrc
	encodeImage.pitch[0] = uintptr(encodeWidth * 4)
	status = nvCall(a.nvjpegEncodeImage,
		s.handle, s.encState, s.encParams,
		uintptr(unsafe.Pointer(&encodeImage)), nvjpegInputRGBI,
		uintptr(encodeWidth), uintptr(encodeHeight), s.stream,
	)
	if int32(status) != 0 {
		return Result{}, nvStatusError("nvjpegEncodeImage", status)
	}
	if err := a.cudaError("cudaStreamSynchronize", nvCall(a.cudaStreamSynchronize, s.stream)); err != nil {
		return Result{}, err
	}

	outLength := maxStreamLength
	status = nvCall(a.nvjpegEncodeRetrieveBitstream,
		s.handle, s.encState, uintptr(unsafe.Pointer(&s.outBuf[0])),
		uintptr(unsafe.Pointer(&outLength)), s.stream,
	)
	if int32(status) != 0 {
		return Result{}, nvStatusError("nvjpegEncodeRetrieveBitstream", status)
	}
	if err := a.cudaError("cudaStreamSynchronize", nvCall(a.cudaStreamSynchronize, s.stream)); err != nil {
		return Result{}, err
	}
	runtime.KeepAlive(&outLength)
	if outLength == 0 || outLength > uintptr(len(s.outBuf)) {
		return Result{}, errors.New("NVJPEG 返回了无效的 JPEG 长度")
	}
	out := append([]byte(nil), s.outBuf[:outLength]...)
	if segments := jpegICCSegments(data); len(segments) > 0 {
		out = insertJPEGICCSegments(out, segments)
	}
	runtime.KeepAlive(data)
	return Result{
		Data: out, Format: FormatJPEG, Width: encodeWidth, Height: encodeHeight,
		Orientation: orientation, Duration: time.Since(started),
	}, nil
}

// jpegICCSegments returns complete APP2 ICC_PROFILE marker segments from src.
// The GPU encoder does not copy application metadata, so these segments are
// inserted into its output to preserve color management. Scanning stops at SOS
// so entropy-coded image bytes are never searched.
func jpegICCSegments(data []byte) [][]byte {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil
	}
	var segments [][]byte
	total := 0
	for pos := 2; pos+4 <= len(data); {
		if data[pos] != 0xFF {
			break
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			break
		}
		payload := data[pos+2 : pos+segLen]
		if marker == 0xE2 && bytes.HasPrefix(payload, jpegICCProfileMarker) && len(payload) >= 14 {
			if total+segLen+2 <= maxICCProfileBytes {
				raw := make([]byte, segLen+2)
				raw[0], raw[1] = 0xFF, 0xE2
				copy(raw[2:], data[pos:pos+segLen])
				segments = append(segments, raw)
				total += len(raw)
			}
		}
		pos += segLen
	}
	return segments
}

// insertJPEGICCSegments puts ICC chunks after JFIF APP0 when present, matching
// normal JPEG encoder marker order. The raw chunks already include length and
// payload, so only the marker prefix and payload need moving.
func insertJPEGICCSegments(jpeg []byte, segments [][]byte) []byte {
	if len(jpeg) < 2 || jpeg[0] != 0xFF || jpeg[1] != 0xD8 || len(segments) == 0 {
		return jpeg
	}
	insertAt := 2
	if len(jpeg) >= 6 && jpeg[2] == 0xFF && jpeg[3] == 0xE0 {
		segLen := int(binary.BigEndian.Uint16(jpeg[4:6]))
		if segLen >= 2 && 4+segLen <= len(jpeg) {
			insertAt = 4 + segLen
		}
	}
	total := 0
	for _, seg := range segments {
		total += len(seg)
	}
	out := make([]byte, 0, len(jpeg)+total)
	out = append(out, jpeg[:insertAt]...)
	for _, seg := range segments {
		out = append(out, seg...)
	}
	out = append(out, jpeg[insertAt:]...)
	return out
}
