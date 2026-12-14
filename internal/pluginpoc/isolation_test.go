//go:build pluginpoc

package pluginpoc

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// After building the P6 bundle, set FROSTAGENT_P9_ISOLATION=1 and run:
//
//	go test -tags pluginpoc,purego -run '^TestProcessIsolation$' -count=1 -v ./internal/pluginpoc
//	go test -tags pluginpoc,purego -run '^$' -bench '^BenchmarkProcessIsolation$' -benchtime=20x ./internal/pluginpoc
//	go test -tags pluginpoc,purego -run '^$' -bench '^BenchmarkProcessIsolation$/^Warm$' -benchtime=1000x ./internal/pluginpoc
func requireIsolationExperiment(t testing.TB) {
	if os.Getenv("FROSTAGENT_P9_ISOLATION") != "1" {
		t.Skip("manual P9 isolation experiment")
	}
}

type isolationGeneration struct {
	call   func(context.Context, request, service) (string, error)
	worker *isolationWorker
	next   int
}

func prepareGeneration(t testing.TB, mode, dir string) (*isolationGeneration, error) {
	g := new(isolationGeneration)
	if mode == "local" {
		v, err := newVM(t.Context(), example())
		if err != nil {
			t.Fatal(err)
		}
		g.call = v.call
	} else {
		g.worker = launchWorker(t, dir, mode)
		g.call = g.worker.call
	}
	out, err := g.call(t.Context(), request{1, "0", "start", ""}, nil)
	if err == nil && out != "echo" {
		t.Fatal("wrong tool")
	}
	return g, err
}

func readyGeneration(t testing.TB, mode string) *isolationGeneration {
	t.Helper()
	g, err := prepareGeneration(t, mode, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *isolationGeneration) stop(t testing.TB) {
	t.Helper()
	out, err := g.call(t.Context(), request{1, strconv.Itoa(g.next + 1), "stop", ""}, nil)
	if err != nil || out != "disposed" {
		t.Fatalf("stop: %q, %v", out, err)
	}
	g.call = nil
}

// Sequential model only: authority is the parent's active binding, never a
// field supplied by the worker. The counter stands in for an irreversible
// host commit; it is not a delivery receipt or a production registry check.
type isolationHost struct {
	active       *isolationGeneration
	commits      int
	beforeCommit func()
}

func (h *isolationHost) invoke(ctx context.Context, text string) error {
	g := h.active
	g.next++
	r := request{1, strconv.Itoa(g.next), "invoke", text}
	used := false
	out, err := g.call(ctx, r, func(ctx context.Context, callback request) (string, error) {
		if used || callback != (request{1, r.ID, "demo.echo", text}) {
			return "", ErrInvalid
		}
		used = true
		if h.beforeCommit != nil {
			h.beforeCommit()
		}
		if h.active != g || ctx.Err() != nil {
			return "", ErrDenied
		}
		h.commits++
		return callback.Payload, nil
	})
	if err == nil && (!used || out != text) {
		return ErrInvalid
	}
	return err
}

func (h *isolationHost) echo(t testing.TB, text string) {
	t.Helper()
	before := h.commits
	if err := h.invoke(t.Context(), text); err != nil || h.commits != before+1 {
		t.Fatalf("echo: %v, commit delta=%d", err, h.commits-before)
	}
}

func TestProcessIsolation(t *testing.T) {
	requireIsolationExperiment(t)
	for _, mode := range []string{"local", "normal"} {
		t.Run(mode, func(t *testing.T) {
			h := isolationHost{active: readyGeneration(t, mode)}
			for _, n := range []int{16, maxText} {
				h.echo(t, strings.Repeat("x", n))
			}
			h.active.stop(t)
		})
	}
	t.Run("replacement", func(t *testing.T) {
		old := readyGeneration(t, "normal")
		h := isolationHost{active: old}
		failed, err := prepareGeneration(t, "init-failure", t.TempDir())
		state := failed.worker.cmd.ProcessState
		if !errors.Is(err, ErrRuntime) || state == nil || !state.Success() || h.commits != 0 {
			t.Fatalf("candidate: %v, commits=%d", err, h.commits)
		}
		h.echo(t, "still live")
		next := readyGeneration(t, "normal")
		h.beforeCommit = func() { h.active = next }
		err = h.invoke(t.Context(), "old callback")
		if !errors.Is(err, ErrDenied) || h.active != next || h.commits != 1 || old.worker.cmd.ProcessState == nil {
			t.Fatalf("old callback: %v, commits=%d", err, h.commits)
		}
		h.beforeCommit = nil
		h.echo(t, "new generation")
		next.stop(t)
	})
	t.Run("failures", func(t *testing.T) {
		neighbor := isolationHost{active: readyGeneration(t, "normal")}
		for _, tc := range []struct {
			mode          string
			exit, commits int
		}{{"before", 41, 0}, {"after", 42, 1}, {"stall", -1, 0}} {
			t.Run(tc.mode, func(t *testing.T) {
				g := readyGeneration(t, tc.mode)
				h := isolationHost{active: g}
				ctx := t.Context()
				if tc.mode == "stall" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 250*time.Millisecond)
					defer cancel()
				}
				err := h.invoke(ctx, "once")
				state := g.worker.cmd.ProcessState
				if state == nil || state.Success() || h.commits != tc.commits || g.next != 1 {
					t.Fatalf("worker=%v, commits=%d, attempts=%d", state, h.commits, g.next)
				}
				if tc.mode == "stall" {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("stall: %v", err)
					}
				} else if !errors.Is(err, io.EOF) || state.ExitCode() != tc.exit {
					t.Fatalf("worker=%v, err=%v", state, err)
				}
				neighbor.echo(t, "unaffected")
			})
		}
		neighbor.active.stop(t)
	})
	t.Run("protocol", func(t *testing.T) {
		// Feed malformed frames directly into the same parent exchange. A
		// duplicate callback or wrong final ID cannot undo the first commit.
		echo := encode(request{1, "1", "demo.echo", "once"}) + "\n"
		for _, tc := range []struct {
			wire    string
			commits int
		}{
			{strings.Repeat("x", maxWire+1), 0},
			{strings.TrimSuffix(echo, "\n"), 0},
			{encode(request{1, "2", "demo.echo", "once"}) + "\n", 0},
			{encode(request{1, "1", "other", "once"}) + "\n", 0},
			{encode(request{1, "1", "demo.echo", strings.Repeat("x", maxText+1)}) + "\n", 0},
			{echo + echo, 1},
			{echo + encode(request{1, "2", "ok", "once"}) + "\n", 1},
		} {
			w := isolationWorker{isolationPipe: isolationPipe{bufio.NewReaderSize(strings.NewReader(tc.wire), maxWire+1), io.Discard}}
			h := isolationHost{active: &isolationGeneration{call: w.exchange}}
			if err := h.invoke(t.Context(), "once"); !errors.Is(err, ErrInvalid) || h.commits != tc.commits {
				t.Fatalf("invalid exchange: %v, commits=%d, want %d", err, h.commits, tc.commits)
			}
		}
	})
}

// Cold ends after start, Stop includes disposal and (for a worker) Wait.
// Warm reuses one generation after one untimed echo. Report standard Go N
// and mean ns/op; no throughput or latency threshold is a pass condition.
func BenchmarkProcessIsolation(b *testing.B) {
	requireIsolationExperiment(b)
	for _, tc := range []struct{ name, mode string }{{"InProcess", "local"}, {"Worker", "normal"}} {
		for _, phase := range []string{"Cold", "Stop"} {
			b.Run(phase+"/"+tc.name, func(b *testing.B) {
				if b.N > 100 {
					b.Skip("use -benchtime=20x")
				}
				b.StopTimer()
				b.ResetTimer()
				for range b.N {
					dir := b.TempDir()
					if phase == "Cold" {
						b.StartTimer()
					}
					g, err := prepareGeneration(b, tc.mode, dir)
					if err != nil {
						b.Fatal(err)
					}
					if phase == "Cold" {
						b.StopTimer()
					} else {
						b.StartTimer()
					}
					g.stop(b)
					b.StopTimer()
				}
			})
		}
		for _, n := range []int{16, maxText} {
			b.Run("Warm/"+tc.name+"/"+strconv.Itoa(n)+"B", func(b *testing.B) {
				if b.N > 10000 {
					b.Skip("use -benchtime=1000x")
				}
				text := strings.Repeat("x", n)
				h := isolationHost{active: readyGeneration(b, tc.mode)}
				h.echo(b, text)
				b.ResetTimer()
				for range b.N {
					h.echo(b, text)
				}
				b.StopTimer()
				h.active.stop(b)
			})
		}
	}
}
