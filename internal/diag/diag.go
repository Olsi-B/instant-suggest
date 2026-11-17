// Package diag exposes the runtime's profiling and metrics endpoints on
// a listener of their own, for finding where a process saturates.
//
// The endpoints are meant for an operator with go tool pprof, not for
// the public port: they reveal the binary's symbols and cost CPU while
// a profile runs. The binaries leave them off unless -debug-addr is
// given, and a deployment should bind that address where only
// operators can reach it.
//
// The block and mutex profiles are served but empty: collecting them
// costs every lock operation, so the binaries do not turn on
// runtime.SetBlockProfileRate or runtime.SetMutexProfileFraction.
package diag

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"runtime/metrics"
	"syscall"
	"time"

	"instant-suggest/internal/httpapi"
)

// Handler returns the debug endpoints:
//
//   - /debug/pprof/ and the profiles under it, as net/http/pprof serves
//     them on its own mux;
//   - /debug/runtime, a JSON Snapshot of the runtime's counters.
//
// net/http/pprof also registers itself on http.DefaultServeMux at init;
// nothing here serves that mux.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("GET /debug/runtime", handleRuntime)
	return mux
}

// Snapshot is one reading of the runtime counters that bound the
// process: what the collector is doing, what the process costs in CPU,
// and how many goroutines are waiting for one. Counters are cumulative
// since process start; take two readings and divide the differences by
// the wall time between them for rates.
type Snapshot struct {
	// Time is when the reading was taken, for computing rates between
	// two readings.
	Time time.Time `json:"time"`

	// GOMAXPROCS is how many OS threads may run Go code at once. Inside a
	// container it follows the cgroup CPU limit.
	GOMAXPROCS int `json:"gomaxprocs"`
	// GOGC is the collector's growth target in percent.
	GOGC int `json:"gogc"`
	// GOMEMLimitBytes is the soft memory limit, or math.MaxInt64 when
	// none is set.
	GOMEMLimitBytes uint64 `json:"gomemlimit_bytes"`

	// HeapLiveBytes is the heap the last collection found reachable —
	// zero until one has run — and HeapGoalBytes the size at which the
	// next collection starts.
	HeapLiveBytes uint64 `json:"heap_live_bytes"`
	HeapGoalBytes uint64 `json:"heap_goal_bytes"`
	// HeapObjects is the number of live heap objects.
	HeapObjects uint64 `json:"heap_objects"`
	// MemoryTotalBytes is everything the runtime has mapped, and
	// MemoryReleasedBytes the part of it returned to the OS. The
	// difference is what GOMEMLIMIT is compared against.
	MemoryTotalBytes    uint64 `json:"memory_total_bytes"`
	MemoryReleasedBytes uint64 `json:"memory_released_bytes"`

	// AllocBytesTotal and AllocObjectsTotal count every heap allocation
	// since start. Their rate is the allocation rate the collector has
	// to keep up with.
	AllocBytesTotal   uint64 `json:"alloc_bytes_total"`
	AllocObjectsTotal uint64 `json:"alloc_objects_total"`

	// GCCycles counts completed collections.
	GCCycles uint64 `json:"gc_cycles"`
	// GCCPUSeconds is the CPU the collector has used. Compare its rate
	// with GOMAXPROCS: a collector taking a quarter of the process's CPU
	// is the sign that GOMEMLIMIT sits too close to the live heap.
	GCCPUSeconds float64 `json:"gc_cpu_seconds"`
	// GCLimiterLastEnabledCycle is the last collection in which the
	// runtime capped the collector at half the CPU because it could not
	// otherwise hold GOMEMLIMIT. Zero means never; the limit is then not
	// the bottleneck.
	GCLimiterLastEnabledCycle uint64 `json:"gc_limiter_last_enabled_cycle"`

	// UserCPUSeconds and SystemCPUSeconds are the process's CPU time as
	// the kernel accounts it, and MaxRSSBytes its peak resident set.
	// These are measurements, not the runtime's estimates.
	UserCPUSeconds   float64 `json:"user_cpu_seconds"`
	SystemCPUSeconds float64 `json:"system_cpu_seconds"`
	MaxRSSBytes      uint64  `json:"max_rss_bytes"`

	// Goroutines is every live goroutine; GoroutinesRunnable the ones
	// ready to run but waiting for a thread. A runnable count that stays
	// above zero means the process is out of CPU, whatever the heap says.
	Goroutines         uint64 `json:"goroutines"`
	GoroutinesRunnable uint64 `json:"goroutines_runnable"`
	GoroutinesRunning  uint64 `json:"goroutines_running"`
}

// The runtime/metrics names behind Snapshot, in one place so a missing
// one fails the read of every request rather than silently reads zero.
const (
	mGOMAXPROCS   = "/sched/gomaxprocs:threads"
	mGOGC         = "/gc/gogc:percent"
	mGOMEMLimit   = "/gc/gomemlimit:bytes"
	mHeapLive     = "/gc/heap/live:bytes"
	mHeapGoal     = "/gc/heap/goal:bytes"
	mHeapObjects  = "/gc/heap/objects:objects"
	mMemTotal     = "/memory/classes/total:bytes"
	mMemReleased  = "/memory/classes/heap/released:bytes"
	mAllocBytes   = "/gc/heap/allocs:bytes"
	mAllocObjects = "/gc/heap/allocs:objects"
	mGCCycles     = "/gc/cycles/total:gc-cycles"
	mGCCPU        = "/cpu/classes/gc/total:cpu-seconds"
	mGCLimiter    = "/gc/limiter/last-enabled:gc-cycle"
	mGoroutines   = "/sched/goroutines:goroutines"
	mRunnable     = "/sched/goroutines/runnable:goroutines"
	mRunning      = "/sched/goroutines/running:goroutines"
)

// Read takes a Snapshot of the calling process.
func Read() (Snapshot, error) {
	names := []string{
		mGOMAXPROCS, mGOGC, mGOMEMLimit,
		mHeapLive, mHeapGoal, mHeapObjects, mMemTotal, mMemReleased,
		mAllocBytes, mAllocObjects,
		mGCCycles, mGCCPU, mGCLimiter,
		mGoroutines, mRunnable, mRunning,
	}
	samples := make([]metrics.Sample, len(names))
	for i, name := range names {
		samples[i].Name = name
	}
	metrics.Read(samples)

	by := make(map[string]metrics.Value, len(samples))
	for _, s := range samples {
		if s.Value.Kind() == metrics.KindBad {
			return Snapshot{}, &unknownMetricError{name: s.Name}
		}
		by[s.Name] = s.Value
	}

	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return Snapshot{}, err
	}

	return Snapshot{
		Time:                      time.Now(),
		GOMAXPROCS:                int(by[mGOMAXPROCS].Uint64()),
		GOGC:                      int(by[mGOGC].Uint64()),
		GOMEMLimitBytes:           by[mGOMEMLimit].Uint64(),
		HeapLiveBytes:             by[mHeapLive].Uint64(),
		HeapGoalBytes:             by[mHeapGoal].Uint64(),
		HeapObjects:               by[mHeapObjects].Uint64(),
		MemoryTotalBytes:          by[mMemTotal].Uint64(),
		MemoryReleasedBytes:       by[mMemReleased].Uint64(),
		AllocBytesTotal:           by[mAllocBytes].Uint64(),
		AllocObjectsTotal:         by[mAllocObjects].Uint64(),
		GCCycles:                  by[mGCCycles].Uint64(),
		GCCPUSeconds:              by[mGCCPU].Float64(),
		GCLimiterLastEnabledCycle: by[mGCLimiter].Uint64(),
		UserCPUSeconds:            time.Duration(ru.Utime.Nano()).Seconds(),
		SystemCPUSeconds:          time.Duration(ru.Stime.Nano()).Seconds(),
		MaxRSSBytes:               maxRSSBytes(&ru),
		Goroutines:                by[mGoroutines].Uint64(),
		GoroutinesRunnable:        by[mRunnable].Uint64(),
		GoroutinesRunning:         by[mRunning].Uint64(),
	}, nil
}

// unknownMetricError reports a runtime/metrics name this Go version does
// not provide. It cannot happen on the version in go.mod; it is here so
// a future toolchain that drops a metric fails loudly.
type unknownMetricError struct {
	name string
}

func (e *unknownMetricError) Error() string {
	return "runtime/metrics: unknown metric " + e.name
}

func handleRuntime(w http.ResponseWriter, _ *http.Request) {
	snap, err := Read()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	body, err := json.Marshal(snap)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// A write that fails here means the client went away; there is no
	// one left to report it to.
	_, _ = w.Write(body)
}

// Serve runs Handler on addr until ctx is done, then shuts it down
// gracefully within grace. A profile is written for as long as its
// ?seconds= parameter says, so the write bound is minutes, not the
// seconds the API listener allows.
func Serve(ctx context.Context, addr string, logger *slog.Logger, grace time.Duration) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	logger.Info("debug listening (profiles at /debug/pprof/, counters at /debug/runtime)", slog.String("addr", addr))
	return httpapi.Run(ctx, srv, logger, grace)
}
