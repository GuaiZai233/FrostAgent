//go:build pluginpoc

package pluginpoc

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// One outstanding request per pipe. Use P6's bounded DTO for both directions;
// the method distinguishes the synchronous callback from a terminal result.
type isolationPipe struct {
	in  *bufio.Reader
	out io.Writer
}

func (p isolationPipe) send(r request) error {
	wire := encode(r)
	if len(wire) > maxWire || len(r.Payload) > maxText {
		return ErrInvalid
	}
	_, err := io.WriteString(p.out, wire+"\n")
	return err
}

func (p isolationPipe) read(id string) (request, error) {
	line, err := p.in.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) || len(line) != 0 {
			return request{}, ErrInvalid
		}
		return request{}, err
	}
	var r request
	if !decode(string(line[:len(line)-1]), &r) || r.Version != 1 || r.ID != id || len(r.Payload) > maxText {
		return request{}, ErrInvalid
	}
	return r, nil
}

func (p isolationPipe) result(id string) (string, error) {
	r, err := p.read(id)
	if err != nil {
		return "", err
	}
	switch r.Method {
	case "ok":
		return r.Payload, nil
	case "failed":
		return "", ErrRuntime
	default:
		return "", ErrInvalid
	}
}

const isolationChild = "FROSTAGENT_P9_TEST_WORKER"

// Only the current test binary runs here. Faults are fixed injection points,
// not plugin capabilities. No code, path or host authority comes over stdin.
func TestProcessIsolationWorker(t *testing.T) {
	mode := os.Getenv(isolationChild)
	switch mode {
	case "normal", "init-failure", "before", "after", "stall":
	default:
		t.Skip("subprocess helper only")
	}
	p := isolationPipe{bufio.NewReaderSize(os.Stdin, maxWire+1), os.Stdout}
	start, err := p.read("0")
	if err != nil || start.Method != "start" || start.Payload != "" {
		t.Fatal(ErrInvalid)
	}
	ctx := t.Context()
	if mode == "init-failure" {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		ctx = canceled
	}
	v, err := newVM(ctx, example())
	if err != nil {
		if mode != "init-failure" || !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := p.send(request{1, start.ID, "failed", ""}); err != nil {
			t.Fatal(err)
		}
		return
	}
	bridge := func(_ context.Context, r request) (string, error) {
		switch mode {
		case "before":
			os.Exit(41)
		case "stall":
			time.Sleep(time.Minute) // deliberately ignore the VM's cancellation
		}
		if err := p.send(r); err != nil {
			return "", err
		}
		out, err := p.result(r.ID)
		if mode == "after" && err == nil {
			os.Exit(42) // host acknowledged the commit; no invocation result
		}
		return out, err
	}
	r := start
	for n := 1; ; n++ {
		var serve service
		if r.Method == "invoke" {
			serve = bridge
		}
		out, err := v.call(ctx, r, serve)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.send(request{1, r.ID, "ok", out}); err != nil {
			t.Fatal(err)
		}
		if r.Method == "stop" {
			return
		}
		r, err = p.read(strconv.Itoa(n))
		if err != nil || (r.Method != "invoke" && !(r.Method == "stop" && r.Payload == "")) {
			t.Fatal(ErrInvalid)
		}
	}
}

type isolationWorker struct {
	isolationPipe
	cmd *exec.Cmd
}

func launchWorker(t testing.TB, dir, mode string) *isolationWorker {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProcessIsolationWorker$", "-test.timeout=2m")
	cmd.Dir = dir
	cmd.Env = []string{isolationChild + "=" + mode, "GORACE=atexit_sleep_ms=0"}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return &isolationWorker{isolationPipe{bufio.NewReaderSize(stdout, maxWire+1), stdin}, cmd}
}

func (w *isolationWorker) call(parent context.Context, r request, serve service) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// Closing the other ends by killing this child interrupts either a blocked
	// read or a blocked write. Keep the watchdog armed through Wait, which
	// closes the parent pipe ends. Never retry, even after an acknowledged echo.
	disarm := context.AfterFunc(ctx, func() { _ = w.cmd.Process.Kill() })
	defer disarm()
	out, err := w.exchange(ctx, r, serve)
	if err == nil && r.Method != "stop" && disarm() {
		return out, nil
	}
	// EOF and the explicit initialization failure are terminal: preserve the
	// worker's own exit status. Break a peer still waiting on a rejected frame.
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrRuntime) {
		_ = w.cmd.Process.Kill()
	}
	err = errors.Join(err, w.cmd.Wait())
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return out, err
}

func (w *isolationWorker) exchange(ctx context.Context, r request, serve service) (string, error) {
	if err := w.send(r); err != nil {
		return "", err
	}
	if serve != nil {
		callback, err := w.read(r.ID)
		if err != nil {
			return "", err
		}
		out, err := serve(ctx, callback)
		if err != nil {
			return "", err
		}
		if err := w.send(request{1, r.ID, "ok", out}); err != nil {
			return "", err
		}
	}
	return w.result(r.ID)
}
