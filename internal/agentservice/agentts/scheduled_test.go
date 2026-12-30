//go:build plugins

package agentts

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

func TestScheduledAction(t *testing.T) {
	for _, tc := range []struct {
		wire  string
		valid bool
	}{
		{`{"output":"forecast"}`, true},
		{`{"silent":true}`, true},
		{`{"query":[{"ID":"a","Function":{"Name":"forecast","Arguments":"{}"}}],"state":{"step":1}}`, true},
		{`null`, false}, {`[]`, false}, {`{}`, false}, {`{"output":null}`, false},
		{`{"output":"forecast","usage":1}`, false}, {`{"output":"x","model":"other"}`, false},
		{`{"silent":false}`, false}, {`{"silent":true,"output":"partial"}`, false},
		{`{"query":[{}]}`, false}, {`{"query":[],"state":null}`, false},
		{`{"query":[{"ID":"x","Function":{"Name":"q","Authorized":true}}],"state":null}`, false},
		{`{"query":[{}],"state":{},"silent":true}`, false},
	} {
		var value any
		if err := json.Unmarshal([]byte(tc.wire), &value); err != nil {
			t.Fatal(err)
		}
		if _, err := decodeAction(value); (err == nil) != tc.valid {
			t.Errorf("action %s: %v", tc.wire, err)
		}
	}
}

func TestScheduledBindingRejectsForeignRun(t *testing.T) {
	activate := func() (*pluginlife.Manager, *pluginlife.Run) {
		graph := pluginlife.New(t.Context(), nil)
		t.Cleanup(func() { _ = graph.Close() })
		var active atomic.Pointer[pluginlife.Run]
		err := graph.Register(t.Context(), pluginlife.Definition{
			ID: "same-agent", Version: "test", Source: pluginlife.Native,
			Activate: func(_ context.Context, r *pluginlife.Run) error { active.Store(r); return nil },
		}, true)
		if err != nil || active.Load() == nil {
			t.Fatalf("register: %v", err)
		}
		return graph, active.Load()
	}
	graph, owner := activate()
	_, other := activate()
	if owner.Generation != other.Generation || owner.ID() != other.ID() {
		t.Fatal("need identical generation counters")
	}
	call, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := &turn{run: owner, live: func() error {
		if !owner.Active() {
			return pluginlife.ErrRetired
		}
		return call.Err()
	}}
	ctx := context.WithValue(t.Context(), turnKey{}, original)
	if client, err := BindDependency(ctx, owner, modelservice.Name); err != nil || client != original {
		t.Fatalf("own call: %v", err)
	}
	deny := func(ctx context.Context, run *pluginlife.Run) {
		t.Helper()
		if c, err := BindDependency(ctx, run, modelservice.Name); c != nil || !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("accepted foreign turn: %v", err)
		}
	}
	deny(t.Context(), owner)
	deny(ctx, other)
	canceled, stop := context.WithCancel(ctx)
	stop()
	deny(canceled, owner)
	if err := graph.Disable(owner.ID()); err != nil {
		t.Fatal(err)
	}
	deny(ctx, owner)
}

func TestScheduledModelRejectsGuestAuthority(t *testing.T) {
	for _, raw := range []string{
		`{"workload":"vision","request":{}}`,
		`{"workload":"dialogue","request":{"UsageModule":"other"}}`,
		`{"workload":"dialogue","request":{"Model":"other"}}`,
		`{"workload":"dialogue","request":{"TraceID":"private"}}`,
		`{"workload":"dialogue","request":{"Route":{"GroupID":"other"}}}`,
		`{"workload":"dialogue","request":{"Messages":[{"provider_state":{}}]}}`,
		`{"workload":"dialogue","request":{"Endpoint":"untrusted"}}`,
	} {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			t.Fatal(err)
		}
		client := turn{snapshot: &modelservice.Snapshot{}, live: func() error { return nil }}
		if _, err := client.Call(t.Context(), "chat", value); !errors.Is(err, pluginpoc.ErrInvalid) || client.called {
			t.Errorf("accepted %s: %v", raw, err)
		}
	}
}
