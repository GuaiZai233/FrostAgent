//go:build pluginpoc

package pluginpoc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestLiveBudgetAcrossCalls(t *testing.T) {
	for _, tc := range []struct{ name, src string }{
		{"global", `const retained=[]; (async()=>{retained.push(new Uint8Array(1024*1024));` + completed + `})`},
		// No global binding: only the dispatch value held by Go roots retained.
		{"dispatch-closure", `(()=>{const retained=[];return async()=>{retained.push(new Uint8Array(1024*1024));` + completed + `}})()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := controlledVM(t, tc.src)
			for i := 1; i <= 40; i++ {
				before := v.rt.Stats()
				data, err := v.call(t.Context(), request{1, "test", "invoke", ""}, nil)
				after := v.rt.Stats()
				charged := after.AllocatedBytes - before.AllocatedBytes
				if charged >= 2<<20 {
					t.Fatalf("not a small request: %d", charged)
				}
				// A paced rebase between calls must already see the retained
				// buffers, even when no interpreter frame roots the closure.
				if i == 16 && after.LiveBytes < 16<<20 {
					t.Fatalf("retained state missed by rebase: %+v", after)
				}
				if err != nil {
					t.Logf("call=%d charged=%d live=%d hits=%d err=%v", i, charged, after.LiveBytes, after.MemoryLimitHits, err)
					if i != 32 || !errors.Is(err, ErrQuota) || data != "" || after.MemoryLimitHits <= before.MemoryLimitHits || after.LiveBytes < 16<<20 {
						t.Fatal("missing engine live charge")
					}
					return
				}
				if data != "end" {
					t.Fatal("missing response")
				}
			}
			t.Fatalf("40 retained MiB accepted: %+v", v.rt.Stats())
		})
	}
}

func TestCumulativeBudgetAtInitialization(t *testing.T) {
	if v, err := newVM(t.Context(), transient+receiptScript); err != ErrQuota || v != nil {
		t.Fatalf("published over-budget startup: %v", err)
	}
}

func TestCumulativeBudgetCommitAndReturn(t *testing.T) {
	// Request one reaches the bridge after transient overage, request two is
	// under quota. If the boundary rejects, JS still produces a valid output
	// so the independent result gate must reject that as well.
	const body = `if(r.payload==='over') {
	 ` + transient + `
	 const result=JSON.parse(send(JSON.stringify(r)));
	 if(result.error?.code!=='quota_exceeded')throw Error();
	 return JSON.stringify({protocolVersion:1,requestId:r.requestId,ok:true,data:'end'});
	}
	if(r.payload==='twice') {
	 const first=send(JSON.stringify(r));
	 if(JSON.parse(send(JSON.stringify(r))).error?.code!=='quota_exceeded')throw Error();
	 return first;
	}`
	src := strings.Replace(receiptScript, `r.method='demo.receipt';`, `r.method='demo.receipt';`+body, 1)
	var registry toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	ctx := scopeContext(t.Context(), s)
	r := load(t, &registry, config(s), Permissions{true, true}, src)
	if out, err := invoke(ctx, &registry, nil, `{"text":"over"}`); err != ErrQuota || out != "" || len(r.receipts) != 0 {
		t.Fatalf("overage: %q err=%v receipts=%d", out, err, len(r.receipts))
	}
	for i, input := range []string{`{"text":"ok"}`, `{"text":"twice"}`} {
		if out, err := invoke(ctx, &registry, nil, input); err != nil || out == "" || len(r.receipts) != i+1 {
			t.Fatalf("%s: %q err=%v receipts=%d", input, out, err, len(r.receipts))
		}
	}
}

func TestDefaultExecutionLimit(t *testing.T) {
	v := controlledVM(t, `(async()=>{await new Promise(()=>{});})`)
	start := time.Now()
	_, err := v.call(t.Context(), request{1, "test", "invoke", ""}, nil)
	elapsed := time.Since(start)
	t.Logf("default deadline: elapsed=%v err=%v", elapsed, err)
	if !errors.Is(err, context.DeadlineExceeded) || callLimit != 3*time.Second || elapsed < callLimit-10*time.Millisecond || elapsed > callLimit+time.Second || v.rt.Stats().PendingJobs != 0 {
		t.Fatal("default timeout failed")
	}
}
