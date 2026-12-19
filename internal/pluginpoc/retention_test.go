//go:build pluginpoc

package pluginpoc

import (
	"runtime"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Run explicitly with -benchtime=1x. GC and samples are part of the workload;
// this measures retention, not operation latency or resident process memory.
func BenchmarkCordisRetention(b *testing.B) {
	if b.N != 1 {
		b.Skip("use -benchtime=1x for the fixed retention workload")
	}
	s := Scope{"instance", "actor", "session", 1}
	ctx := scopeContext(b.Context(), s)
	var registry toolruntime.Registry
	load := func() *Runtime {
		r, err := Start(ctx, &registry, config(s))
		if err != nil {
			b.Fatal(err)
		}
		return r
	}
	call := func() {
		if out, err := invoke(ctx, &registry, nil, `{"text":"example"}`); err != nil || out != "example" {
			b.Fatalf("result=%q err=%v", out, err)
		}
	}
	unload := func(r *Runtime) {
		if err := r.Close(); err != nil {
			b.Fatal(err)
		}
		_, snapshot := registry.Snapshot(ctx, nil)
		if snapshot.Has(ToolName) || r.session.vm != nil || r.active || r.session.cancel != nil || len(r.session.gate) != 0 {
			b.Fatal("resources survived Close")
		}
	}
	sample := func(label string, n int, r *Runtime) {
		var pre, post runtime.MemStats
		runtime.ReadMemStats(&pre)
		runtime.GC()
		runtime.ReadMemStats(&post)
		var charged int64
		if r != nil {
			stats := r.session.vm.rt.Stats()
			if stats.PendingJobs != 0 || r.session.cancel != nil {
				b.Fatal("unfinished call")
			}
			charged = stats.AllocatedBytes
		}
		b.Logf("%s %d: heap=%d -> %d, objects=%d, GC=%d, goroutines=%d, JS charged=%d", label, n, pre.HeapAlloc, post.HeapAlloc, post.HeapObjects, post.NumGC, runtime.NumGoroutine(), charged)
	}
	warm := load()
	call()
	unload(warm)
	sample("cycles", 0, nil)
	for i := 1; i <= 100; i++ {
		r := load()
		call()
		unload(r)
		if i%20 == 0 {
			sample("cycles", i, nil)
		}
	}
	r := load()
	sample("calls", 0, r)
	for i := 1; i <= 10000; i++ {
		call()
		if i%2000 == 0 {
			sample("calls", i, r)
		}
	}
	unload(r)
	sample("closed", 10000, nil)
}
