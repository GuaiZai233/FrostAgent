package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
)

func TestBootstrapIPCUnlocksHTTPOnlyAfterSuccessfulApply(t *testing.T) {
	gateway, err := newStorageGateway(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	mux := managementMux(gateway)
	manager, _, _ := gateway.snapshot()
	call := func(local bool, bearer string) *httptest.ResponseRecorder {
		path := pbconnect.SettingsServiceInitializeControlTokenProcedure
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		if local {
			r = localManagementRequest(http.MethodPost, path, strings.NewReader("{}"))
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := call(false, ""); w.Code != http.StatusUnauthorized || manager.GlobalConfig().Get("CONTROL_TOKEN") != "" {
		t.Fatal("unauthenticated HTTP was allowed to initialize")
	}
	var attempted string
	manager.SetGlobalApplyHook(func(func() error) error {
		if token := manager.GlobalConfig().Get("CONTROL_TOKEN"); token != "" {
			attempted = token
			return errors.New("synthetic apply failure: " + token)
		}
		return nil
	})
	if w := call(true, ""); w.Code == http.StatusOK || attempted == "" || strings.Contains(w.Body.String(), attempted) || manager.GlobalConfig().Get("CONTROL_TOKEN") != "" {
		t.Fatal("apply failure did not roll back without disclosing the token")
	}
	manager.SetGlobalApplyHook(func(func() error) error { return nil })
	w := call(true, "")
	var success struct{ Token string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &success) != nil || len(success.Token) != 64 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("local IPC identity did not receive a one-time credential")
	}
	w = call(false, success.Token)
	var repeat struct{ AlreadyConfigured bool }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &repeat) != nil || !repeat.AlreadyConfigured || strings.Contains(w.Body.String(), success.Token) {
		t.Fatal("new bearer token could not authenticate, or was disclosed again")
	}
}
