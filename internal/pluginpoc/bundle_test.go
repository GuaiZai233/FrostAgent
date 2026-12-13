//go:build pluginpoc

package pluginpoc

import (
	"context"
	"testing"
)

func TestCordisLifecycle(t *testing.T) {
	v, err := newVM(t.Context(), example())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ method, want string }{{"start", "echo"}, {"invoke", "ok"}, {"stop", "disposed"}} {
		got, err := v.call(t.Context(), request{1, "test", step.method, "ok"}, func(_ context.Context, r request) (string, error) {
			if r.Method != "demo.echo" || r.Payload != "ok" {
				t.Fatal("unexpected request")
			}
			return r.Payload, nil
		})
		if err != nil || got != step.want {
			t.Fatalf("%s: %q %v", step.method, got, err)
		}
	}
}
