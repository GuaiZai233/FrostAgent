package frostctl

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/service/settings"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestBootstrapInit(t *testing.T) {
	for _, existing := range []string{"", "CONTROL_TOKEN"} {
		t.Run("existing_"+existing, func(t *testing.T) {
			db, err := storage.Open(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			global, err := instanceconfig.OpenDatabase(db, "", true)
			if err != nil {
				t.Fatal(err)
			}
			const original = "synthetic-existing-credential"
			if existing != "" {
				if err := global.Update(existing, original, false); err != nil {
					t.Fatal(err)
				}
			}
			_, handler := pbconnect.NewSettingsServiceHandler(settings.NewScoped(nil, global, nil))
			server := httptest.NewServer(handler)
			defer server.Close()
			before := global.Get("CONTROL_TOKEN")
			if existing == "" {
				code, out, diag := runAgainst(t, server, "bootstrap", "init")
				before = global.Get("CONTROL_TOKEN")
				_, err := hex.DecodeString(before)
				if err != nil || len(before) != 64 || code != 0 || diag != "" || out != "FrostAgent token initialization complete. You can now enter this token into the Web Dashboard.\nYour token is shown below (displayed only once):\n"+before+"\n" {
					t.Fatal("first initialization did not display the persisted token exactly once")
				}
			}
			code, out, diag := runAgainst(t, server, "bootstrap", "init", "--output", "json")
			var result Result
			if code != 1 || diag != "" || json.Unmarshal([]byte(out), &result) != nil || result.Status != "failed" || result.Error == nil || result.Error.Code != "already_configured" || result.Data != nil || !strings.Contains(result.Error.Message, "config secret set CONTROL_TOKEN --scope global --stdin") {
				t.Fatal("configured result missing failure status or reset guidance")
			}
			if global.Get("CONTROL_TOKEN") != before || existing != "" && global.Get(existing) != original || strings.Contains(out, original) || before != "" && strings.Contains(out, before) {
				t.Fatal("configured credential changed or was disclosed")
			}
		})
	}
}

func TestBootstrapNeverFallsBackOrPrintsAnUnconfirmedToken(t *testing.T) {
	const synthetic = "synthetic-sensitive-response"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		exit   int
	}{
		{"old backend", 404, `{}`, 1}, {"unauthorized remote", 401, `{}`, 1}, {"incomplete", 200, `{}`, 3},
		{"invalid token", 200, `{"token":"` + synthetic + `"}`, 3}, {"ambiguous", 200, `{"alreadyConfigured":true,"token":"` + synthetic + `"}`, 3},
		{"unknown write", 503, `{"state":"unknown","requestId":"` + synthetic + `","error":"` + synthetic + `"}`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path != pbconnect.SettingsServiceInitializeControlTokenProcedure {
					t.Error("unexpected fallback request")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			code, out, diag := runAgainst(t, server, "bootstrap", "init", "--remote", "example", "--output", "json")
			var result Result
			if code != tc.exit || requests != 1 || strings.Contains(out+diag, synthetic) || json.Unmarshal([]byte(out), &result) != nil || result.Data != nil || result.Error == nil {
				t.Fatal("failure was not reported safely")
			}
		})
	}
}

func TestConcurrentBootstrapHasOneWinner(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	global, err := instanceconfig.OpenDatabase(db, "", true)
	if err != nil {
		t.Fatal(err)
	}
	_, handler := pbconnect.NewSettingsServiceHandler(settings.NewScoped(nil, global, nil))
	server := httptest.NewServer(handler)
	defer server.Close()
	inv, err := Parse([]string{"bootstrap", "init", "--remote", "example"})
	if err != nil {
		t.Fatal(err)
	}
	const clients = 8
	type outcome struct {
		data any
		err  error
	}
	results := make(chan outcome, clients)
	start := make(chan struct{})
	for range clients {
		go func() {
			<-start
			data, err := execute(context.Background(), &client{base: server.URL, http: server.Client()}, inv, nil, io.Discard)
			results <- outcome{data, err}
		}()
	}
	close(start)
	winners := 0
	for range clients {
		r := <-results
		if r.err == nil {
			winners++
			if r.data.(bootstrapInitResult).Token != global.Get("CONTROL_TOKEN") {
				t.Fatal("winner's token was overwritten")
			}
			continue
		}
		failure, ok := r.err.(*commandError)
		if !ok || failure.Code != "already_configured" || r.data != nil {
			t.Fatal("unexpected concurrent outcome")
		}
	}
	if winners != 1 {
		t.Fatalf("got %d successful initializations", winners)
	}
}

func TestBootstrapInitIgnoresRetiredTokenKeys(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const legacy = "synthetic-retired-credential"
	for _, key := range []string{"MCP_CONTROL_TOKEN", "ADMIN_TOKEN"} {
		if _, err := db.SQL.ExecContext(context.Background(), db.Bind(`INSERT INTO settings(scope, instance_id, key, value) VALUES (?, ?, ?, ?)`), "global", "", key, legacy); err != nil {
			t.Fatal(err)
		}
	}
	global, err := instanceconfig.OpenDatabase(db, "", true)
	if err != nil {
		t.Fatal(err)
	}
	_, handler := pbconnect.NewSettingsServiceHandler(settings.NewScoped(nil, global, nil))
	server := httptest.NewServer(handler)
	defer server.Close()
	code, out, diag := runAgainst(t, server, "bootstrap", "init")
	token := global.Get("CONTROL_TOKEN")
	if _, herr := hex.DecodeString(token); herr != nil || code != 0 || diag != "" || len(token) != 64 || !strings.Contains(out, token) {
		t.Fatal("legacy keys blocked initialization or the token was not persisted to CONTROL_TOKEN")
	}
	var kept int
	if err := db.SQL.QueryRowContext(context.Background(), db.Bind(`SELECT COUNT(*) FROM settings WHERE scope = ? AND instance_id = ? AND key IN (?, ?) AND value = ?`), "global", "", "MCP_CONTROL_TOKEN", "ADMIN_TOKEN", legacy).Scan(&kept); err != nil || kept != 2 {
		t.Fatal("retired keys were modified during initialization")
	}
}
