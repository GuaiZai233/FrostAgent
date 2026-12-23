package instance

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/gorilla/websocket"
	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type failingCloseTransport struct {
	officialmcp.Transport
	err error
}

func (t failingCloseTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return failingCloseConn{Connection: conn, err: t.err}, nil
}

type failingCloseConn struct {
	officialmcp.Connection
	err error
}

func (c failingCloseConn) Close() error {
	_ = c.Connection.Close()
	return c.err
}

func newFailingStopMCPManager(t *testing.T, stopErr error) *mcp.Manager {
	t.Helper()
	store := mcp.NewConfigStore(filepath.Join(t.TempDir(), "mcp.json"))
	manager := mcp.NewManagerWithFactory(store, nil, func(mcp.TransportConfig) (officialmcp.Transport, error) {
		server := officialmcp.NewServer(&officialmcp.Implementation{Name: "synthetic-mcp", Version: "1.0"}, nil)
		serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
		if _, err := server.Connect(context.Background(), serverTransport, nil); err != nil {
			return nil, err
		}
		return failingCloseTransport{Transport: clientTransport, err: stopErr}, nil
	})
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.AddServer(context.Background(), mcp.ServerConfig{
		ID: "synthetic-close-failure", Name: "Synthetic close failure", Enabled: true,
		Transport: mcp.TransportConfig{Type: mcp.TransportStdio, Command: "synthetic-mcp"},
	}); err != nil {
		t.Fatal(err)
	}
	server, ok := manager.GetServer("synthetic-close-failure")
	if !ok {
		t.Fatal("synthetic MCP server was not registered")
	}
	deadline := time.Now().Add(5 * time.Second)
	for server.Status() != mcp.StatusConnected {
		if time.Now().After(deadline) {
			t.Fatalf("synthetic MCP server did not connect: %s (%s)", server.Status(), server.LastError())
		}
		time.Sleep(5 * time.Millisecond)
	}
	return manager
}

func TestImportMemoriesMCPStopErrorKeepsRuntimeAdmittingRegression(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "memory-import-admission")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[info.ID]
	sentinel := errors.New("synthetic MCP stop failure")
	manager := newFailingStopMCPManager(t, sentinel)
	item.mu.Lock()
	originalMCP := item.mcp
	item.mcp = manager
	item.mu.Unlock()
	t.Cleanup(func() {
		item.mu.Lock()
		if item.mcp == manager {
			item.mcp = originalMCP
		}
		item.mu.Unlock()
	})
	if _, err := m.ImportMemories(info.ID, backup.Memories{}); !errors.Is(err, sentinel) {
		t.Fatalf("ImportMemories error = %v, want synthetic MCP stop failure", err)
	}

	server := httptest.NewServer(m)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/instances/" + info.ID + "/ws/onebot"
	conn, resp, dialErr := websocket.DefaultDialer.Dial(wsURL, nil)
	if conn != nil {
		_ = conn.Close()
	}
	if dialErr != nil {
		t.Fatalf("failed memory import closed runtime admission: %v (response %#v)", dialErr, resp)
	}
}
