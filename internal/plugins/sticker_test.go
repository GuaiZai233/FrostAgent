//go:build plugins

package plugins

import (
	"errors"
	"slices"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestStickerProviderAuthorityAndRestore(t *testing.T) {
	ctx := t.Context()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"source", "restore"} {
		if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: id, Name: id}, 2); err != nil {
			t.Fatal(err)
		}
	}
	instance := "source"
	read := func() Entry {
		t.Helper()
		rows, err := Read(ctx, db, instance)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.id == Sticker {
				return row
			}
		}
		t.Fatal("missing sticker status")
		return Entry{}
	}
	change := func(cmd Command, allow bool) Status {
		t.Helper()
		e := read()
		cmd.ID, cmd.Revision = Sticker, e.Status().Revision
		next, err := e.Change(cmd)
		if !allow {
			if !errors.Is(err, ErrCommand) {
				t.Fatalf("allowed %s: %v", cmd.Action, err)
			}
			return e.Status()
		}
		if err != nil {
			t.Fatal(cmd.Action, err)
		}
		if err := next.Save(ctx, db, instance); err != nil {
			t.Fatal(cmd.Action, err)
		}
		s := read().Status()
		if s.Error != "" {
			t.Fatal(cmd.Action, s.Error)
		}
		return s
	}
	if read().Status().StickerMode != GoMode {
		t.Fatal("changed default mode")
	}
	change(Command{Action: "install", Version: "1.2.0"}, false)
	change(Command{Action: "install", Version: "1.0.0", Artifact: stickerDefault}, false)
	s := change(Command{Action: "install", Version: "1.0.0"}, true)
	wantPermissions := []string{"agent.tools.register", "agent.plugin_context.modify", "stickers.read", "stickers.collect", "stickers.summarize", "messages.send"}
	if s.StickerMode != GoMode || !s.Installed || s.Enabled || !slices.Equal(s.Permissions, wantPermissions) {
		t.Fatal(s)
	}
	change(Command{Action: "enable", Confirm: true}, false)
	change(Command{Action: "grant", Confirm: true, Access: Access{s.Permissions, []string{"single"}, false}}, false)
	change(Command{Action: "grant", Confirm: true, Access: Access{s.Permissions[:len(s.Permissions)-1], []string{}, true}}, false)
	grant := Command{Action: "grant", Confirm: true, Access: Access{s.Permissions, []string{}, true}}
	change(grant, true)
	change(Command{Action: "enable"}, false)
	enable := Command{Action: "enable", Confirm: true}
	if s := change(enable, true); s.StickerMode != PluginMode || !s.Enabled || !read().Allows("another-session") {
		t.Fatal(s)
	}
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RestoreModulePayloads(ctx, "restore", rows); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.1.0", "1.0.0"} {
		s := change(Command{Action: "upgrade", Version: version}, true)
		if s.Enabled || s.StickerMode != PluginMode || len(s.Grants) != 0 || s.Version != version {
			t.Fatal(s)
		}
		change(enable, false)
		change(grant, true)
		change(enable, true)
	}
	if s := change(Command{Action: "disable"}, true); s.StickerMode != PluginMode || s.Enabled {
		t.Fatal(s)
	}
	if s := change(Command{Action: "uninstall"}, true); s.StickerMode != PluginMode || s.Installed {
		t.Fatal(s)
	}
	change(Command{Action: "purge", Confirm: true}, false)
	change(Command{Action: "rollback"}, false)
	rollback := Command{Action: "rollback", Confirm: true}
	if s := change(rollback, true); s.StickerMode != GoMode {
		t.Fatal(s)
	}
	instance = "restore"
	if s := read().Status(); !s.RequiresRebind || s.StickerMode != PluginMode || s.Installed || s.Enabled || len(s.Grants) != 0 {
		t.Fatal(s)
	}
	change(enable, false)
	if s := change(rollback, true); s.StickerMode != GoMode || s.RequiresRebind {
		t.Fatal(s)
	}
}
