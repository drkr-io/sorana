//go:build (darwin || linux) && (amd64 || arm64)

package ort

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// apiEntries is how many leading OrtApi entries the binding reads; the
// highest it uses is AddSessionConfigEntry.
const apiEntries = 131

// Indices into the OrtApi function table (onnxruntime_c_api.h, stable
// across versions since entries are only ever appended).
const (
	idxGetErrorMessage                = 2
	idxCreateEnv                      = 3
	idxDisableTelemetryEvents         = 6
	idxCreateSession                  = 7
	idxRun                            = 9
	idxCreateSessionOptions           = 10
	idxSetSessionExecutionMode        = 13
	idxSetSessionGraphOptimization    = 23
	idxSetIntraOpNumThreads           = 24
	idxSetInterOpNumThreads           = 25
	idxCreateTensorWithDataAsOrtValue = 49
	idxGetTensorMutableData           = 51
	idxGetTensorElementType           = 60
	idxGetTensorShapeElementCount     = 64
	idxGetTensorTypeAndShape          = 65
	idxCreateCPUMemoryInfo            = 69
	idxReleaseStatus                  = 93
	idxReleaseSession                 = 95
	idxReleaseValue                   = 96
	idxReleaseTensorTypeAndShapeInfo  = 99
	idxReleaseSessionOptions          = 100
	idxAddSessionConfigEntry          = 130
)

// C enum values.
const (
	loggingLevelWarning  = 2
	executionSequential  = 0
	graphOptimizationAll = 99
	allocatorDevice      = 0
	memTypeDefault       = 0
	elementTypeFloat     = 1
	elementTypeInt64     = 7
	float32Size          = 4
	int64Size            = 8
)

type apiBase struct {
	getAPI           uintptr
	getVersionString uintptr
}

type apiTable [apiEntries]uintptr

// Runtime is a loaded ONNX Runtime library with its process-wide
// environment.
type Runtime struct {
	version string
	env     uintptr
	mem     uintptr // CPU memory info for input tensors

	errorMessage       func(status uintptr) string
	releaseStatus      func(status uintptr)
	createSession      func(env uintptr, model string, opts uintptr, out *uintptr) uintptr
	run                func(sess, runOpts uintptr, inNames, in unsafe.Pointer, nIn uintptr, outNames unsafe.Pointer, nOut uintptr, out unsafe.Pointer) uintptr
	createOptions      func(out *uintptr) uintptr
	releaseOptions     func(opts uintptr)
	setExecutionMode   func(opts uintptr, mode int32) uintptr
	setOptimization    func(opts uintptr, level int32) uintptr
	setIntraOp         func(opts uintptr, n int32) uintptr
	setInterOp         func(opts uintptr, n int32) uintptr
	addConfigEntry     func(opts uintptr, key, value string) uintptr
	createTensor       func(mem uintptr, data unsafe.Pointer, size uintptr, shape unsafe.Pointer, rank uintptr, typ int32, out *uintptr) uintptr
	tensorData         func(v uintptr, out *unsafe.Pointer) uintptr
	typeAndShape       func(v uintptr, out *uintptr) uintptr
	elementType        func(info uintptr, out *int32) uintptr
	elementCount       func(info uintptr, out *uintptr) uintptr
	releaseTypeAndInfo func(info uintptr)
	releaseValue       func(v uintptr)
	releaseSession     func(s uintptr)
}

var (
	loadMu sync.Mutex
	loaded *Runtime
	// loadedPath is the library loaded; a process holds one.
	loadedPath string
)

// Load loads the ONNX Runtime library at lib, requesting C API version
// api, and creates the process's ONNX Runtime environment. Loading the
// same path again returns the same Runtime; a process loads one library,
// which is never unloaded.
func Load(lib string, api uint32) (*Runtime, error) {
	loadMu.Lock()
	defer loadMu.Unlock()
	if loaded != nil {
		if lib != loadedPath {
			return nil, fmt.Errorf("ort: %s already loaded; cannot also load %s", loadedPath, lib)
		}
		return loaded, nil
	}
	h, err := purego.Dlopen(lib, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("ort: %w", err)
	}
	r, err := bind(h, api)
	if err != nil {
		_ = purego.Dlclose(h)
		return nil, err
	}
	loaded, loadedPath = r, lib
	return r, nil
}

func bind(h uintptr, api uint32) (*Runtime, error) {
	sym, err := purego.Dlsym(h, "OrtGetApiBase")
	if err != nil {
		return nil, fmt.Errorf("ort: not an ONNX Runtime library: %w", err)
	}
	var getBase func() *apiBase
	purego.RegisterFunc(&getBase, sym)
	base := getBase()
	if base == nil || base.getAPI == 0 || base.getVersionString == 0 {
		return nil, errors.New("ort: OrtGetApiBase returned no API")
	}
	var (
		getAPI     func(uint32) *apiTable
		getVersion func() string
	)
	purego.RegisterFunc(&getAPI, base.getAPI)
	purego.RegisterFunc(&getVersion, base.getVersionString)
	r := &Runtime{version: getVersion()}
	t := getAPI(api)
	if t == nil {
		return nil, fmt.Errorf("ort: version %s does not support C API version %d", r.version, api)
	}
	reg := func(fn any, i int) { purego.RegisterFunc(fn, t[i]) }
	reg(&r.errorMessage, idxGetErrorMessage)
	reg(&r.releaseStatus, idxReleaseStatus)
	reg(&r.createSession, idxCreateSession)
	reg(&r.run, idxRun)
	reg(&r.createOptions, idxCreateSessionOptions)
	reg(&r.releaseOptions, idxReleaseSessionOptions)
	reg(&r.setExecutionMode, idxSetSessionExecutionMode)
	reg(&r.setOptimization, idxSetSessionGraphOptimization)
	reg(&r.setIntraOp, idxSetIntraOpNumThreads)
	reg(&r.setInterOp, idxSetInterOpNumThreads)
	reg(&r.addConfigEntry, idxAddSessionConfigEntry)
	reg(&r.createTensor, idxCreateTensorWithDataAsOrtValue)
	reg(&r.tensorData, idxGetTensorMutableData)
	reg(&r.typeAndShape, idxGetTensorTypeAndShape)
	reg(&r.elementType, idxGetTensorElementType)
	reg(&r.elementCount, idxGetTensorShapeElementCount)
	reg(&r.releaseTypeAndInfo, idxReleaseTensorTypeAndShapeInfo)
	reg(&r.releaseValue, idxReleaseValue)
	reg(&r.releaseSession, idxReleaseSession)

	var (
		createEnv        func(level int32, logID string, out *uintptr) uintptr
		disableTelemetry func(env uintptr) uintptr
		createMem        func(alloc, mem int32, out *uintptr) uintptr
	)
	reg(&createEnv, idxCreateEnv)
	reg(&disableTelemetry, idxDisableTelemetryEvents)
	reg(&createMem, idxCreateCPUMemoryInfo)
	if err := r.status(createEnv(loggingLevelWarning, "sorana", &r.env)); err != nil {
		return nil, err
	}
	if err := r.status(disableTelemetry(r.env)); err != nil {
		return nil, err
	}
	if err := r.status(createMem(allocatorDevice, memTypeDefault, &r.mem)); err != nil {
		return nil, err
	}
	return r, nil
}

// Version is the library's version string.
func (r *Runtime) Version() string { return r.version }

// status turns an OrtStatus into an error and releases it.
func (r *Runtime) status(s uintptr) error {
	if s == 0 {
		return nil
	}
	msg := r.errorMessage(s)
	r.releaseStatus(s)
	return errors.New("ort: " + msg)
}

// Session is a model loaded into ONNX Runtime. Run may be called
// concurrently; Close must not overlap a Run.
type Session struct {
	rt *Runtime
	h  uintptr

	mu sync.Mutex
	// names holds the C strings of tensor names, pinned until Close.
	names  map[string]*byte
	pinner runtime.Pinner
}

// NewSession loads the model file at model. threads is the number of
// intra-op threads; operators run sequentially, without spinning.
func (r *Runtime) NewSession(model string, threads int) (*Session, error) {
	var opts uintptr
	if err := r.status(r.createOptions(&opts)); err != nil {
		return nil, err
	}
	defer r.releaseOptions(opts)
	threads = max(threads, 1)
	for _, s := range []uintptr{
		r.setExecutionMode(opts, executionSequential),
		r.setOptimization(opts, graphOptimizationAll),
		r.setIntraOp(opts, int32(threads)),
		r.setInterOp(opts, 1),
		r.addConfigEntry(opts, "session.intra_op.allow_spinning", "0"),
	} {
		if err := r.status(s); err != nil {
			return nil, err
		}
	}
	s := &Session{rt: r, names: map[string]*byte{}}
	if err := r.status(r.createSession(r.env, model, opts, &s.h)); err != nil {
		return nil, fmt.Errorf("%w (model %s)", err, model)
	}
	return s, nil
}

// Close releases the session.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.h == 0 {
		return
	}
	s.rt.releaseSession(s.h)
	s.h = 0
	s.pinner.Unpin()
	s.names = nil
}

// cname returns name as a pinned C string, cached for the session.
func (s *Session) cname(name string) *byte {
	if p, ok := s.names[name]; ok {
		return p
	}
	b := make([]byte, len(name)+1)
	copy(b, name)
	s.pinner.Pin(&b[0])
	s.names[name] = &b[0]
	return &b[0]
}

// Run runs the model on in and copies each named output into out.
func (s *Session) Run(in, out []Tensor) error {
	if len(out) == 0 {
		return errors.New("ort: no outputs requested")
	}
	for i := range in {
		if err := in[i].check(); err != nil {
			return err
		}
	}
	inNames := make([]*byte, len(in))
	outNames := make([]*byte, len(out))
	s.mu.Lock()
	if s.h == 0 {
		s.mu.Unlock()
		return errClosed
	}
	h := s.h
	for i := range in {
		inNames[i] = s.cname(in[i].Name)
	}
	for i := range out {
		outNames[i] = s.cname(out[i].Name)
	}
	s.mu.Unlock()

	r := s.rt
	var pin runtime.Pinner
	defer pin.Unpin()
	values := make([]uintptr, len(in)+len(out))
	inValues, outValues := values[:len(in)], values[len(in):]
	defer func() {
		for _, v := range values {
			if v != 0 {
				r.releaseValue(v)
			}
		}
	}()
	for i := range in {
		t := &in[i]
		var (
			data unsafe.Pointer
			size uintptr
			typ  int32
		)
		if t.Float32 != nil {
			data, size, typ = unsafe.Pointer(&t.Float32[0]), uintptr(len(t.Float32))*float32Size, elementTypeFloat
		} else {
			data, size, typ = unsafe.Pointer(&t.Int64[0]), uintptr(len(t.Int64))*int64Size, elementTypeInt64
		}
		pin.Pin(data)
		var shape unsafe.Pointer
		if len(t.Shape) > 0 {
			shape = unsafe.Pointer(&t.Shape[0])
			pin.Pin(shape)
		}
		if err := r.status(r.createTensor(r.mem, data, size, shape, uintptr(len(t.Shape)), typ, &inValues[i])); err != nil {
			return fmt.Errorf("%w (input %q)", err, t.Name)
		}
	}
	var inNamesP, inValuesP unsafe.Pointer
	if len(in) > 0 {
		inNamesP, inValuesP = unsafe.Pointer(&inNames[0]), unsafe.Pointer(&inValues[0])
		pin.Pin(inNamesP)
		pin.Pin(inValuesP)
	}
	outNamesP, outValuesP := unsafe.Pointer(&outNames[0]), unsafe.Pointer(&outValues[0])
	pin.Pin(outNamesP)
	pin.Pin(outValuesP)
	if err := r.status(r.run(h, 0, inNamesP, inValuesP, uintptr(len(in)), outNamesP, uintptr(len(out)), outValuesP)); err != nil {
		return err
	}
	for i := range out {
		if err := r.copyOut(outValues[i], &out[i]); err != nil {
			return err
		}
	}
	return nil
}

// copyOut copies the float32 tensor v into t.Float32.
func (r *Runtime) copyOut(v uintptr, t *Tensor) error {
	var info uintptr
	if err := r.status(r.typeAndShape(v, &info)); err != nil {
		return err
	}
	var (
		typ int32
		n   uintptr
	)
	err := r.status(r.elementType(info, &typ))
	if err == nil {
		err = r.status(r.elementCount(info, &n))
	}
	r.releaseTypeAndInfo(info)
	switch {
	case err != nil:
		return err
	case typ != elementTypeFloat:
		return fmt.Errorf("ort: output %q has element type %d, not float32", t.Name, typ)
	case n != uintptr(len(t.Float32)):
		return fmt.Errorf("ort: output %q has %d elements, buffer holds %d", t.Name, n, len(t.Float32))
	case n == 0:
		return nil
	}
	var p unsafe.Pointer
	if err := r.status(r.tensorData(v, &p)); err != nil {
		return err
	}
	copy(t.Float32, unsafe.Slice((*float32)(p), n))
	return nil
}
