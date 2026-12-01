package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type listenFailTransport struct{}

func (listenFailTransport) Connect(context.Context) (officialmcp.Connection, error) {
	return nil, errors.New("opening subscriptions/listen: session not found")
}

func TestStartFallsBackWhenSubscriptionsListenRejected(t *testing.T) {
	server := officialmcp.NewServer(&officialmcp.Implementation{Name: "stateful", Version: "1.0"}, nil)
	server.AddTool(&officialmcp.Tool{
		Name:        "ping",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *officialmcp.CallToolRequest) (*officialmcp.CallToolResult, error) {
		return &officialmcp.CallToolResult{}, nil
	})

	var calls atomic.Int32
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		if calls.Add(1) == 1 {
			return listenFailTransport{}, nil
		}
		serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
		if _, err := server.Connect(context.Background(), serverTransport, nil); err != nil {
			return nil, err
		}
		return clientTransport, nil
	}

	manager := newManager(NewConfigStore(filepath.Join(t.TempDir(), "mcp.json")), nil, factory, false)
	t.Cleanup(func() { _ = manager.Close() })

	if err := manager.AddServer(context.Background(), ServerConfig{
		ID:        "stateful",
		Name:      "stateful",
		Enabled:   true,
		Transport: TransportConfig{Type: TransportStdio, Command: "stateful"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := manager.SetRuntimeActive(true); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		srv, ok := manager.GetServer("stateful")
		if ok && srv.Status() == StatusConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not connect after fallback: status=%s err=%s", srv.Status(), srv.LastError())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("transport factory calls = %d, want 2", got)
	}
}
