//go:build plugins

package plugins

import (
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestFullRecordCanStillRetire(t *testing.T) {
	if testing.Short() {
		t.Skip("32 MiB record boundary")
	}
	ctx := t.Context()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "full", Name: "full"}, 2); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("artifacts/local-upgrade.json")
	if err != nil {
		t.Fatal(err)
	}
	e := Entry{id: Local}
	change := func(cmd Command) {
		t.Helper()
		cmd.ID = Local
		cmd.Revision = e.data.Revision
		e, err = e.Change(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Save(ctx, db, "full"); err != nil {
			t.Fatal(err)
		}
	}
	change(Command{Action: "install", Artifact: string(raw)})
	change(Command{Action: "grant", Confirm: true, Access: Access{[]string{Echo, Count}, []string{}, true}})
	change(Command{Action: "enable"})
	e.data.Audit = append(e.data.Audit, "")
	base, err := json.Marshal(e.data)
	if err != nil {
		t.Fatal(err)
	}
	padding := strings.Repeat("x", storage.MaxModulePayloadBytes-len(base)-1)
	e.data.Audit[len(e.data.Audit)-1] = padding
	if err := e.Save(ctx, db, "full"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Increment(ctx, db, "full", "session"); err == nil || e.data.Count != 0 {
		t.Fatal("counter admitted at quota")
	}
	change(Command{Action: "disable"})
	change(Command{Action: "grant", Confirm: true, Access: Access{[]string{}, []string{}, false}})
	change(Command{Action: "uninstall"})
	list, err := Read(ctx, db, "full")
	if err != nil {
		t.Fatal(err)
	}
	if s := list[1].Status(); s.Installed || s.Enabled || s.Count != 0 || len(s.Grants) > 0 || !slices.Contains(s.Audit, padding) {
		t.Fatal("retirement or audit lost")
	}
}

func TestModuleAuthorizationAndRecovery(t *testing.T) {
	ctx := t.Context()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"source", "restored", "future"} {
		if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: id, Name: id}, 2); err != nil {
			t.Fatal(err)
		}
	}
	read := func(instance string) Entry {
		t.Helper()
		list, err := Read(ctx, db, instance)
		if err != nil {
			t.Fatal(err)
		}
		return list[1]
	}
	load := func(name string) string {
		raw, err := os.ReadFile("artifacts/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	file, upgrade := load("local"), load("local-upgrade")
	instance := "source"
	e := read(instance)
	if permissions := e.Status().Permissions; permissions == nil || len(permissions) != 0 {
		t.Fatalf("uninstalled permissions must be an empty array, got %#v", permissions)
	}
	change := func(cmd Command) {
		t.Helper()
		cmd.ID = Local
		cmd.Revision = e.Status().Revision
		next, err := e.Change(cmd)
		if err != nil {
			t.Fatal(cmd.Action, err)
		}
		if err := next.Save(ctx, db, instance); err != nil {
			t.Fatal(err)
		}
		e = read(instance)
		if s := e.Status(); s.Error != "" {
			t.Fatal(s.Error)
		}
	}
	deny := func(cmd Command) {
		t.Helper()
		cmd.ID = Local
		cmd.Revision = e.Status().Revision
		if _, err := e.Change(cmd); err == nil {
			t.Fatalf("unexpectedly allowed %s", cmd.Action)
		}
	}
	change(Command{Action: "install", Artifact: file})
	deny(Command{Action: "enable"})
	deny(Command{Action: "install", Artifact: upgrade})
	deny(Command{Action: "upgrade", Artifact: file})
	for _, a := range []Access{
		{[]string{Echo}, []string{}, false}, {[]string{Echo}, []string{"a"}, true}, {[]string{Echo}, []string{""}, false},
		{[]string{Echo}, []string{"a", "a"}, false}, {[]string{Echo}, []string{"a\nb"}, false}, {[]string{Echo, Echo}, []string{"a"}, false},
		{[]string{Count}, []string{}, true}, {[]string{"process.exec"}, []string{}, true},
	} {
		deny(Command{Action: "grant", Confirm: true, Access: a})
	}
	grant := Command{Action: "grant", Confirm: true, Access: Access{[]string{Echo}, []string{"a"}, false}}
	change(grant)
	change(Command{Action: "enable"})
	if !e.Allows("a") || e.Allows("b") {
		t.Fatal("scope")
	}
	if _, err := e.Increment(ctx, db, instance, "a"); err == nil {
		t.Fatal("undeclared count")
	}
	grant.Sessions = []string{}
	grant.AllSessions = true
	grant.Confirm = false
	deny(grant)
	change(Command{Action: "upgrade", Artifact: upgrade})
	if e.Status().Enabled || len(e.Status().Grants) != 0 {
		t.Fatal("inherited grant")
	}
	grant.Confirm = true
	change(grant)
	deny(Command{Action: "enable"})
	grant.Grants = []string{Count, Echo}
	change(grant)
	change(Command{Action: "enable"})
	stale := e
	if n, err := e.Increment(ctx, db, instance, "b"); err != nil || n != "1" {
		t.Fatal(n, err)
	}
	if _, err := stale.Increment(ctx, db, instance, "b"); !errors.Is(err, storage.ErrModulePayloadConflict) {
		t.Fatal("stale count accepted", err)
	}
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RestoreModulePayloads(ctx, "restored", rows); err != nil {
		t.Fatal(err)
	}
	instance = "restored"
	e = read(instance)
	if s := e.Status(); !s.RequiresRebind || s.Installed || s.Enabled || s.Count != 1 || len(s.Grants) > 0 {
		t.Fatal(s)
	}
	deny(Command{Action: "enable"})
	deny(grant)
	change(Command{Action: "install", Artifact: upgrade})
	deny(Command{Action: "enable"})
	if e.Status().RequiresRebind {
		t.Fatal("fresh install not verified")
	}
	change(grant)
	change(Command{Action: "enable"})
	change(Command{Action: "uninstall"})
	if e.Status().Count != 1 || e.Status().Enabled || e.Status().Installed {
		t.Fatal(e.Status())
	}
	before := e.Status().Audit
	deny(Command{Action: "purge"})
	change(Command{Action: "purge", Confirm: true})
	if e.Status().Count != 0 || !slices.Equal(e.Status().Audit[:len(before)], before) {
		t.Fatal("lost audit")
	}
	if !read("source").Status().Enabled {
		t.Fatal("source affected")
	}
	rows[0].FormatVersion++
	if err := db.RestoreModulePayloads(ctx, "future", rows); err != nil {
		t.Fatal(err)
	}
	e = read("future")
	if e.Status().Error == "" {
		t.Fatal("accepted future format")
	}
	deny(Command{Action: "install", Artifact: file})
}
