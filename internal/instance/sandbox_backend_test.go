package instance

import "testing"

func TestSandboxBackendKeepsMissingSandboxNil(t *testing.T) {
	if backend := sandboxBackend(nil); backend != nil {
		t.Fatalf("missing sandbox became a non-nil backend: %#v", backend)
	}
}
