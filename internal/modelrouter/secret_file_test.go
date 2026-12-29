package modelrouter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func checkCredentialPipe(t *testing.T, path string) {
	t.Helper()
	server, calls := completeStream(t)
	db := seedStreamingModel(t, server)
	graph, client := registerModel(t, db, nil)
	if _, err := db.SQL.Exec(`UPDATE provider_endpoints SET api_key_source='secret_file',api_key_ref=?`, path); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.Provider(WorkloadDialogue, 250*time.Millisecond).Chat(t.Context(), core.ChatRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || calls.Load() != 0 {
			t.Fatal("accepted pipe as a key file")
		}
	case <-time.After(time.Second):
		t.Error("credential read blocked past request deadline")
	}
	drained := make(chan error, 1)
	go func() { drained <- graph.Disable("reader") }()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("credential read blocked retirement")
	}
}

func TestModelServiceSecretFile(t *testing.T) {
	backend := &SecretBackend{}
	endpoint := Endpoint{APIKeySource: APIKeyStorageSecretFile, APIKeyRef: filepath.Join(t.TempDir(), "synthetic-file")}
	if _, err := backend.Resolve(endpoint); err == nil || strings.Contains(err.Error(), endpoint.APIKeyRef) {
		t.Fatal("missing file error disclosed path")
	}
	if err := os.WriteFile(endpoint.APIKeyRef, []byte(" synthetic-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := backend.Resolve(endpoint)
	if err != nil || key != "synthetic-key" {
		t.Fatal("failed to read a regular key file")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := backend.resolve(ctx, endpoint); err != context.Canceled {
		t.Fatal("ignored cancellation")
	}
}
