//go:build !tinygo && !pgquery_cgo

package parser

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/wasilibs/go-pgquery/internal/wasm"
	"github.com/wasilibs/wazero-helpers/allocator"
)

var (
	errFailedWrite = errors.New("failed to write to wasm memory")
	errFailedRead  = errors.New("failed to read from wasm memory")

	errAlreadyStarted = errors.New("go-pgquery: SetCompilationCacheDir must be called before the first parse")
)

var (
	wasmRT       wazero.Runtime
	wasmCompiled wazero.CompiledModule
	rootMod      api.Module

	wasmInitOnce sync.Once

	// cacheMu guards compilationCache and wasmStarted, so that
	// SetCompilationCacheDir and the first parse agree on whether the
	// runtime was built with the cache.
	cacheMu          sync.Mutex
	compilationCache wazero.CompilationCache
	wasmStarted      bool
)

// SetCompilationCacheDir makes the parser keep the machine code it compiles
// from its WebAssembly in dir, creating dir if needed, so that later
// processes using the same dir skip that compilation. It must be called
// before the first call that parses, scans, normalizes, fingerprints or
// deparses; after that it returns an error and changes nothing. Builds using
// cgo (the pgquery_cgo tag) have nothing to compile, and it does nothing
// there.
func SetCompilationCacheDir(dir string) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if wasmStarted {
		return errAlreadyStarted
	}
	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		return fmt.Errorf("go-pgquery: compilation cache: %w", err)
	}
	compilationCache = cache
	return nil
}

func initWASM() {
	ctx := context.Background()
	ctx = experimental.WithMemoryAllocator(ctx, allocator.NewNonMoving())

	cacheMu.Lock()
	wasmStarted = true
	cache := compilationCache
	cacheMu.Unlock()

	rtCfg := wazero.NewRuntimeConfig().
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads | experimental.CoreFeaturesExceptionHandling)
	if cache != nil {
		rtCfg = rtCfg.WithCompilationCache(cache)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)

	wasi_snapshot_preview1.MustInstantiate(ctx, rt)

	code, err := rt.CompileModule(ctx, wasm.LibPGQuery)
	if err != nil {
		panic(err)
	}

	if _, err := rt.InstantiateWithConfig(ctx, wasm.Memory, wazero.NewModuleConfig().WithName("env")); err != nil {
		panic(err)
	}

	cfg := wazero.NewModuleConfig().WithSysNanotime().WithStdout(os.Stdout).WithStderr(os.Stderr).WithName("").WithStartFunctions("_initialize")
	root, err := rt.InstantiateModule(ctx, code, cfg)
	if err != nil {
		panic(err)
	}

	wasmRT = rt
	wasmCompiled = code
	rootMod = root
}

// ParseToJSON - Parses the given SQL statement into a parse tree (JSON format).
func ParseToJSON(input string) (result string, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryParse(inputC)
}

// ParseToProtobuf - Parses the given SQL statement into a parse tree (Protobuf format).
func ParseToProtobuf(input string) (result []byte, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryParseProtobuf(inputC)
}

// DeparseFromProtobuf - Deparses the given Protobuf format parse tree into a SQL statement.
func DeparseFromProtobuf(input []byte) (result string, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCStringFromBytes(input)
	defer inputC.Close()

	return abi.pgQueryDeParseFromProtobuf(inputC)
}

// Scans the given SQL statement into a protobuf ScanResult.
func ScanToProtobuf(input string) (result []byte, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryScanProtobuf(inputC)
}

// ParsePlPgSqlToJSON - Parses the given PL/pgSQL function statement into a parse tree (JSON format).
func ParsePlPgSqlToJSON(input string) (result string, err error) { //nolint:revive // Match upstream method name
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryParsePlPgSqlToJSON(inputC)
}

// Normalize the passed SQL statement to replace constant values with ? characters.
func Normalize(input string) (result string, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryNormalize(inputC)
}

// FingerprintToUInt64 - Fingerprint the passed SQL statement using the C extension and returns result as uint64.
func FingerprintToUInt64(input string) (result uint64, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryFingerprintToUint64(inputC)
}

// FingerprintToHexStr - Fingerprint the passed SQL statement using the C extension and returns result as hex string.
func FingerprintToHexStr(input string) (result string, err error) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCString(input)
	defer inputC.Close()

	return abi.pgQueryFingerprintToHexStr(inputC)
}

// HashXXH3_64 - Helper method to run XXH3 hash function (64-bit variant) on the given bytes, with the specified seed.
func HashXXH3_64(input []byte, seed uint64) (result uint64) {
	abi := getABI()
	defer abi.Close()

	inputC := abi.newCStringFromBytes(input)
	defer inputC.Close()

	return abi.pgQueryHashXXH364(inputC, seed)
}

var (
	abiPool   = list.New()
	abiPoolMu sync.Mutex

	// rootMu serializes execution of the root module, which shares one stack
	// and thread-local storage among its invocations.
	rootMu sync.Mutex
)

func newABI() *abi {
	ctx := context.Background()

	tlsSize := rootMod.ExportedGlobal("__tls_size").Get()
	tlsAlign := rootMod.ExportedGlobal("__tls_align").Get()
	// The stack is placed at the bottom of memory, so the root module's
	// initial stack pointer is also the size of the stack.
	stackSize := rootMod.ExportedGlobal("__stack_pointer").Get()
	size := tlsSize + tlsAlign + stackSize

	rootMu.Lock()
	mallocRes, err := rootMod.ExportedFunction("malloc").Call(ctx, size)
	rootMu.Unlock()
	if err != nil {
		panic(err)
	}
	ptr := uint32(mallocRes[0])

	cfg := wazero.NewModuleConfig().WithSysNanotime().WithStdout(os.Stdout).WithStderr(os.Stderr).WithName("").
		// Start functions already executed with the root module.
		WithStartFunctions()
	mod, err := wasmRT.InstantiateModule(ctx, wasmCompiled, cfg)
	if err != nil {
		panic(err)
	}

	tlsBase := (uint64(ptr) + tlsAlign - 1) &^ (tlsAlign - 1)
	if _, err := mod.ExportedFunction("__wasm_init_tls").Call(ctx, tlsBase); err != nil {
		panic(err)
	}

	stackTop := (uint64(ptr) + size) &^ 15
	mod.ExportedGlobal("__stack_pointer").(api.MutableGlobal).Set(stackTop) //nolint:forcetypeassert // __stack_pointer is a mutable global in this module.

	res := &abi{
		fPgQueryInit:                    newLazyFunction(mod, "pg_query_init"),
		fPgQueryParse:                   newLazyFunction(mod, "pg_query_parse"),
		fPgQueryFreeParseResult:         newLazyFunction(mod, "pg_query_free_parse_result"),
		fPgQueryParseProtobuf:           newLazyFunction(mod, "pg_query_parse_protobuf"),
		fPgQueryFreeProtobufParseResult: newLazyFunction(mod, "pg_query_free_protobuf_parse_result"),
		fPgQueryParsePlpgsql:            newLazyFunction(mod, "pg_query_parse_plpgsql"),
		fPgQueryFreePlpgsqlParseResult:  newLazyFunction(mod, "pg_query_free_plpgsql_parse_result"),
		fPgQueryScan:                    newLazyFunction(mod, "pg_query_scan"),
		fPgQueryFreeScanResult:          newLazyFunction(mod, "pg_query_free_scan_result"),
		fPgQueryNormalize:               newLazyFunction(mod, "pg_query_normalize"),
		fPgQueryFreeNormalizeResult:     newLazyFunction(mod, "pg_query_free_normalize_result"),
		fPgQueryFingerprint:             newLazyFunction(mod, "pg_query_fingerprint"),
		fPgQueryFreeFingerprintResult:   newLazyFunction(mod, "pg_query_free_fingerprint_result"),
		fPgQueryDeparseProtobuf:         newLazyFunction(mod, "pg_query_deparse_protobuf"),
		fPgQueryFreeDeparseResult:       newLazyFunction(mod, "pg_query_free_deparse_result"),
		hashXXH364:                      newLazyFunction(mod, "XXH3_64bits_withSeed"),

		malloc: newLazyFunction(mod, "malloc"),
		free:   newLazyFunction(mod, "free"),

		mod:        mod,
		wasmMemory: mod.Memory(),
	}

	res.pgQueryInit()

	return res
}

func getABI() *abi {
	wasmInitOnce.Do(initWASM)

	abiPoolMu.Lock()

	e := abiPool.Front()
	if e == nil {
		abiPoolMu.Unlock()
		return newABI()
	}

	abiPool.Remove(e)
	abiPoolMu.Unlock()
	return e.Value.(*abi) //nolint:forcetypeassert // Private implementation detail: only *abi values are stored in abiPool.
}

type abi struct {
	fPgQueryInit                    lazyFunction
	fPgQueryParse                   lazyFunction
	fPgQueryFreeParseResult         lazyFunction
	fPgQueryParseProtobuf           lazyFunction
	fPgQueryFreeProtobufParseResult lazyFunction
	fPgQueryParsePlpgsql            lazyFunction
	fPgQueryFreePlpgsqlParseResult  lazyFunction
	fPgQueryScan                    lazyFunction
	fPgQueryFreeScanResult          lazyFunction
	fPgQueryNormalize               lazyFunction
	fPgQueryFreeNormalizeResult     lazyFunction
	fPgQueryFingerprint             lazyFunction
	fPgQueryFreeFingerprintResult   lazyFunction
	fPgQueryDeparseProtobuf         lazyFunction
	fPgQueryFreeDeparseResult       lazyFunction
	hashXXH364                      lazyFunction

	malloc lazyFunction
	free   lazyFunction

	wasmMemory api.Memory

	mod api.Module
}

// Close returns the ABI to the pool. It must be called directly by defer so
// that it can detect a panic from a failed wasm call, in which case the
// instance may be left in a corrupt state (e.g., an unrestored stack pointer)
// and is dropped instead of being pooled. The module is not closed since that
// would free memory shared with other instances.
func (abi *abi) Close() {
	if r := recover(); r != nil {
		panic(r)
	}
	abiPoolMu.Lock()
	abiPool.PushBack(abi)
	abiPoolMu.Unlock()
}

func (abi *abi) pgQueryInit() {
	abi.fPgQueryInit.Call0(context.Background())
}

func (abi *abi) pgQueryParse(input cString) (result string, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 12)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryParse.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeParseResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 12)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[8:])
	if errPtr != 0 {
		return "", newPgQueryError(abi.mod, errPtr)
	}

	result = readCStringPtr(abi.wasmMemory, uint32(resPtr))

	return
}

func (abi *abi) pgQueryParseProtobuf(input cString) (result []byte, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 16)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryParseProtobuf.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeProtobufParseResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 16)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[12:])
	if errPtr != 0 {
		return nil, newPgQueryError(abi.mod, errPtr)
	}

	pgQueryProtobufLen := binary.LittleEndian.Uint32(resBuf)
	pgQueryProtobufData := binary.LittleEndian.Uint32(resBuf[4:])

	buf, ok := abi.wasmMemory.Read(pgQueryProtobufData, pgQueryProtobufLen)
	if !ok {
		panic(errFailedRead)
	}

	result = bytes.Clone(buf)

	return
}

func (abi *abi) pgQueryDeParseFromProtobuf(input cString) (result string, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 8)
	defer abi.free.Call1(ctx, resPtr)

	paramPtr := abi.malloc.Call1(ctx, 8)
	defer abi.free.Call1(ctx, paramPtr)

	abi.wasmMemory.WriteUint32Le(uint32(paramPtr), uint32(input.length))
	abi.wasmMemory.WriteUint32Le(uint32(paramPtr+4), input.ptr)

	abi.fPgQueryDeparseProtobuf.Call2(ctx, resPtr, paramPtr)
	defer abi.fPgQueryFreeDeparseResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 8)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[4:])
	if errPtr != 0 {
		return "", newPgQueryError(abi.mod, errPtr)
	}

	result = readCStringPtr(abi.wasmMemory, uint32(resPtr))

	return
}

func (abi *abi) pgQueryScanProtobuf(input cString) (result []byte, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 16)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryScan.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeScanResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 16)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[12:])
	if errPtr != 0 {
		return nil, newPgQueryError(abi.mod, errPtr)
	}

	pgQueryProtobufLen := binary.LittleEndian.Uint32(resBuf)
	pgQueryProtobufData := binary.LittleEndian.Uint32(resBuf[4:])

	buf, ok := abi.wasmMemory.Read(pgQueryProtobufData, pgQueryProtobufLen)
	if !ok {
		panic(errFailedRead)
	}

	result = bytes.Clone(buf)

	return
}

func (abi *abi) pgQueryNormalize(input cString) (result string, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 8)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryNormalize.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeNormalizeResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 8)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[4:])
	if errPtr != 0 {
		return "", newPgQueryError(abi.mod, errPtr)
	}

	result = readCStringPtr(abi.wasmMemory, uint32(resPtr))

	return
}

func (abi *abi) pgQueryParsePlPgSqlToJSON(input cString) (result string, err error) { //nolint:revive // Match upstream method name
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 8)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryParsePlpgsql.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreePlpgsqlParseResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 8)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[4:])
	if errPtr != 0 {
		return "", newPgQueryError(abi.mod, errPtr)
	}

	result = readCStringPtr(abi.wasmMemory, uint32(resPtr))

	return
}

func (abi *abi) pgQueryFingerprintToUint64(input cString) (result uint64, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 20)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryFingerprint.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeFingerprintResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 20)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[16:])
	if errPtr != 0 {
		return 0, newPgQueryError(abi.mod, errPtr)
	}

	result = binary.LittleEndian.Uint64(resBuf)

	return
}

func (abi *abi) pgQueryFingerprintToHexStr(input cString) (result string, err error) {
	ctx := context.Background()

	resPtr := abi.malloc.Call1(ctx, 20)
	defer abi.free.Call1(ctx, resPtr)

	abi.fPgQueryFingerprint.Call2(ctx, resPtr, uint64(input.ptr))
	defer abi.fPgQueryFreeFingerprintResult.Call1(ctx, resPtr)

	resBuf, ok := abi.wasmMemory.Read(uint32(resPtr), 20)
	if !ok {
		panic(errFailedRead)
	}

	errPtr := binary.LittleEndian.Uint32(resBuf[16:])
	if errPtr != 0 {
		return "", newPgQueryError(abi.mod, errPtr)
	}

	result = readCStringPtr(abi.wasmMemory, uint32(resPtr)+8)

	return
}

func (abi *abi) pgQueryHashXXH364(input cString, seed uint64) uint64 {
	ctx := context.Background()

	res := abi.hashXXH364.Call3(ctx, uint64(input.ptr), uint64(input.length), seed) //nolint:gosec // length is positive
	return res
}

func newPgQueryError(mod api.Module, errPtr uint32) error {
	message := readCStringPtr(mod.Memory(), errPtr)
	funcname := readCStringPtr(mod.Memory(), errPtr+4)
	filename := readCStringPtr(mod.Memory(), errPtr+8)
	lineno, ok := mod.Memory().ReadUint32Le(errPtr + 12)
	if !ok {
		panic(errFailedRead)
	}
	cursorpos, ok := mod.Memory().ReadUint32Le(errPtr + 16)
	if !ok {
		panic(errFailedRead)
	}
	context := readCStringPtr(mod.Memory(), errPtr+20)

	return &Error{
		Message:   message,
		Funcname:  funcname,
		Filename:  filename,
		Lineno:    int(lineno),
		Cursorpos: int(cursorpos),
		Context:   context,
	}
}

func readCStringPtr(mem api.Memory, ptrptr uint32) string {
	ptr, ok := mem.ReadUint32Le(ptrptr)
	if !ok {
		panic(errFailedRead)
	}
	s := ""
	if ptr == 0 {
		return s
	}
	endPtr := ptr
	for {
		if b, ok := mem.ReadByte(endPtr); !ok {
			panic(errFailedRead)
		} else if b == 0 {
			break
		}
		endPtr++
	}
	buf, ok := mem.Read(ptr, endPtr-ptr)
	if !ok {
		panic(errFailedRead)
	}
	return string(buf)
}

type lazyFunction struct {
	f    api.Function
	name string
	mod  api.Module
}

func newLazyFunction(mod api.Module, name string) lazyFunction {
	return lazyFunction{mod: mod, name: name}
}

func (f *lazyFunction) Call0(ctx context.Context) uint64 {
	var callStack [1]uint64
	return f.callWithStack(ctx, callStack[:])
}

func (f *lazyFunction) Call1(ctx context.Context, arg1 uint64) uint64 {
	var callStack [1]uint64
	callStack[0] = arg1
	return f.callWithStack(ctx, callStack[:])
}

func (f *lazyFunction) Call2(ctx context.Context, arg1 uint64, arg2 uint64) uint64 {
	var callStack [2]uint64
	callStack[0] = arg1
	callStack[1] = arg2
	return f.callWithStack(ctx, callStack[:])
}

func (f *lazyFunction) Call3(ctx context.Context, arg1 uint64, arg2 uint64, arg3 uint64) uint64 {
	var callStack [3]uint64
	callStack[0] = arg1
	callStack[1] = arg2
	callStack[2] = arg3
	return f.callWithStack(ctx, callStack[:])
}

func (f *lazyFunction) Call8(ctx context.Context, arg1 uint64, arg2 uint64, arg3 uint64, arg4 uint64, arg5 uint64, arg6 uint64, arg7 uint64, arg8 uint64) uint64 {
	var callStack [8]uint64
	callStack[0] = arg1
	callStack[1] = arg2
	callStack[2] = arg3
	callStack[3] = arg4
	callStack[4] = arg5
	callStack[5] = arg6
	callStack[6] = arg7
	callStack[7] = arg8
	return f.callWithStack(ctx, callStack[:])
}

func (f *lazyFunction) callWithStack(ctx context.Context, callStack []uint64) uint64 {
	if f.f == nil {
		f.f = f.mod.ExportedFunction(f.name)
	}
	if err := f.f.CallWithStack(ctx, callStack); err != nil {
		panic(err)
	}
	return callStack[0]
}

type cString struct {
	ptr    uint32
	length int
	abi    *abi
}

func (abi *abi) newCString(s string) cString {
	ptr := uint32(abi.malloc.Call1(context.Background(), uint64(len(s)+1)))
	if !abi.wasmMemory.WriteString(ptr, s) {
		panic(errFailedWrite)
	}
	if !abi.wasmMemory.WriteByte(ptr+uint32(len(s)), 0) { //nolint:gosec // string must fit in 32-bit
		panic(errFailedWrite)
	}
	return cString{
		ptr:    ptr,
		length: len(s),
		abi:    abi,
	}
}

func (abi *abi) newCStringFromBytes(s []byte) cString {
	ptr := uint32(abi.malloc.Call1(context.Background(), uint64(len(s)+1)))
	if !abi.wasmMemory.Write(ptr, s) {
		panic(errFailedWrite)
	}
	if !abi.wasmMemory.WriteByte(ptr+uint32(len(s)), 0) { //nolint:gosec // string must fit in 32-bit
		panic(errFailedWrite)
	}
	return cString{
		ptr:    ptr,
		length: len(s),
		abi:    abi,
	}
}

func (s cString) Close() {
	s.abi.free.Call1(context.Background(), uint64(s.ptr))
}
