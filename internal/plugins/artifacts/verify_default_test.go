//go:build !plugins

package artifacts

import "testing"

func TestOfflineVerificationDoesNotIncludeDispatcher(t *testing.T) {
	v, err := verify(Local, sample, "unknown", pin(sample))
	if err != nil || v.ID() != Local || v.Version() != "1.0.0" {
		t.Fatalf("offline verification failed: %v", err)
	}
	if _, ok := any(&v).(interface{ DispatchScript() string }); ok {
		t.Fatal("default build includes the plugin dispatch adapter")
	}
}
