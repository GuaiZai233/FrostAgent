//go:build plugins

package instance

import (
	"context"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
)

func TestPluginStickerCollectionCommitAuthority(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "commit-authority").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	enableStickerPlugin(t, m, id)
	item := m.instances[id]
	call := &stickerCall{stickerHost: activeStickerHost(t, item.runtime), run: stickerRun(id)}
	session := item.runtime.Engine.SessionManager.GetOrCreate(call.run.SessionID)
	epoch, _ := session.SubagentEpochLifetime(session.Epoch())
	if epoch == nil {
		t.Fatal("no session epoch")
	}
	update := func(key, value string, want bool) {
		t.Helper()
		if err := item.config.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
		if (call.checkCollection(epoch) == nil) != want {
			t.Fatalf("unexpected collection admission after %s update", key)
		}
	}
	update(admincmd.AdminQQIDsEnv, call.run.ActorUserID, true)
	update(llm.DisabledToolsKey, `["steal_sticker"]`, false)
	update(llm.DisabledToolsKey, `[]`, true)
	update(admincmd.AdminQQIDsEnv, "other-fixture", false)
	update(admincmd.AdminQQIDsEnv, call.run.ActorUserID, true)

	// A settings writer might be waiting on the very SQL transaction doing
	// this recheck. It must cause a denial, not a blocking settings read.
	entered, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- item.config.Transform(t.Context(), llm.DisabledToolsKey, func(string) (string, error) {
			close(entered)
			<-release
			return "", context.Canceled
		})
	}()
	select {
	case <-entered:
	case err := <-finished:
		t.Fatal(err)
	}
	checked := make(chan error, 1)
	go func() { checked <- call.checkCollection(epoch) }()
	select {
	case err := <-checked:
		if err == nil {
			t.Error("pending settings change admitted a commit")
		}
	case <-time.After(3 * time.Second):
		t.Error("collection blocked behind a settings writer")
	}
	close(release)
	if err := <-finished; err != context.Canceled {
		t.Fatal(err)
	}
	if err := session.ResetSession(nil); err != nil {
		t.Fatal(err)
	}
	if call.checkCollection(epoch) == nil {
		t.Fatal("old session epoch admitted after reset")
	}
}
