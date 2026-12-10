package onebot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/testutil/sqlfault"
)

func qqCrossSessionSQLPolicy(t *testing.T, key, value, method string) (*runtimescope.Scope, func() error) {
	t.Helper()
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	const instanceID = "synthetic-qq-instance"
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: instanceID, Name: "Synthetic", CreatedAt: time.Now()}, 1); err != nil {
		t.Fatal(err)
	}
	config, err := instanceconfig.OpenDatabase(db, instanceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Update(key, value, false); err != nil {
		t.Fatal(err)
	}
	persisted := db.SQL
	fault := sqlfault.Install(t, db, filepath.Join(root, "frostagent.db"))
	fault.FailReadback = true
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	return scope, func() error {
		var err error
		switch method {
		case "batch":
			err = instanceconfig.ApplyDatabaseChanges(ctx, []instanceconfig.DatabaseChange{{Store: config, Key: key}})
		case "update":
			err = config.Update(key, "", false)
		case "delete":
			err = config.Update(key, "", true)
		default:
			return fmt.Errorf("invalid policy mutation %q", method)
		}
		if !errors.Is(err, instanceconfig.ErrOutcomeUnknown) || !errors.Is(err, instanceconfig.ErrStateUnavailable) || fault.Commits.Load() != 1 {
			return fmt.Errorf("expected one ambiguous commit with failed readback, got %v (commits=%d)", err, fault.Commits.Load())
		}
		var actual string
		err = persisted.QueryRow(`SELECT value FROM settings WHERE scope = 'instance' AND instance_id = ? AND key = ?`, instanceID, key).Scan(&actual)
		if method == "delete" {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("expected a persisted deletion, got %q (%v)", actual, err)
			}
		} else if err != nil || actual != "" {
			return fmt.Errorf("expected a persisted revocation, got %q (%v)", actual, err)
		}
		if got := config.Get(key); got != value {
			return fmt.Errorf("expected the prior policy in the cache, got %q", got)
		}
		return nil
	}
}

func TestQQCrossSessionUnconfirmedSettingsPreflight(t *testing.T) {
	for _, tc := range []struct {
		name, key, value, targetArgument string
		admin                            bool
	}{
		{"admin", admincmd.AdminQQIDsEnv, strconv.FormatInt(testUserID, 10), "target_group_id", true},
		{"group allowlist", qqextend.TargetGroupsKey, "42", "target_group_id", false},
		{"private allowlist", qqextend.TargetUsersKey, "42", "target_user_id", false},
	} {
		for _, method := range []string{"batch", "update", "delete"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				scope, revoke := qqCrossSessionSQLPolicy(t, tc.key, tc.value, method)
				actions := make(chan model.OneBotAction, 2)
				c := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
					actions <- action
					return qqOK(201)
				})
				c.Scope = scope
				engine := newTestEngine(nil)
				engine.Scope = scope
				event := model.OneBotEvent{SelfID: testBotID, UserID: testUserID, MessageType: "private", MessageID: 101, IsAdmin: tc.admin}
				if err := revoke(); err != nil {
					t.Fatal(err)
				}
				hook := c.qqActionHook(event, nil, nil, engine)
				const requestFormat = `{"action":"send","arguments":{%q:%q,"messages":[{"type":"plain","text":"fixture"}]}}`
				if _, err := hook(context.Background(), fmt.Sprintf(requestFormat, tc.targetArgument, "42")); !errors.Is(err, instanceconfig.ErrStateUnavailable) || len(actions) != 0 {
					t.Fatalf("preflight err=%v writes=%d", err, len(actions))
				}
				sameSession := fmt.Sprintf(requestFormat, "target_user_id", strconv.FormatInt(testUserID, 10))
				result, err := hook(context.Background(), sameSession)
				if err != nil || result.MessagesSent != 1 || result.ExternalMessagesSent != 0 || len(actions) != 1 {
					t.Fatalf("same-session result=%+v err=%v writes=%d", result, err, len(actions))
				}
				if action := <-actions; action.Action != "send_private_msg" || fmt.Sprint(action.Params.(map[string]any)["user_id"]) != strconv.FormatInt(testUserID, 10) {
					t.Fatalf("unexpected same-session action: %+v", action)
				}
			})
		}
	}
}

func TestQQCrossSessionUnconfirmedSettingsRejectQueuedWrite(t *testing.T) {
	scope, revoke := qqCrossSessionSQLPolicy(t, qqextend.TargetUsersKey, "42", "update")
	actions := make(chan model.OneBotAction, 1)
	c := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
		actions <- action
		return qqOK(201)
	})
	c.Scope = scope
	engine := newTestEngine(nil)
	engine.Scope = scope
	event := model.OneBotEvent{SelfID: testBotID, UserID: testUserID, MessageType: "private", MessageID: 101}
	const request = `{"action":"send","arguments":{"target_user_id":"42","messages":[{"type":"plain","text":"queued"}]}}`
	var result core.PlatformActionResult
	var sendErr error
	done := make(chan struct{})
	func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		go func() {
			defer close(done)
			result, sendErr = c.qqActionHook(event, nil, nil, engine)(context.Background(), request)
		}()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		for {
			c.messageMu.Lock()
			registered := len(c.pendingMessage) == 1
			c.messageMu.Unlock()
			if registered {
				break // The request passed the authorization check before acquiring writeMu.
			}
			select {
			case <-ticker.C:
			case <-done:
				t.Fatalf("send finished before the socket was released: %+v, %v", result, sendErr)
			case <-deadline.C:
				t.Fatal("send did not queue at the socket")
			}
		}
		if err := revoke(); err != nil {
			t.Fatal(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("queued send did not finish")
	}
	if sendErr != nil || result.MessagesSent != 0 || len(actions) != 0 {
		t.Fatalf("queued result=%+v err=%v writes=%d", result, sendErr, len(actions))
	}
	if item := qqItems(t, result.Content)[0]; item.Status != "rejected" || !strings.Contains(item.Error, instanceconfig.ErrStateUnavailable.Error()) {
		t.Fatal(result.Content)
	}
}

func TestQQCrossSessionUnconfirmedSettingsStopSplitSend(t *testing.T) {
	scope, revoke := qqCrossSessionSQLPolicy(t, admincmd.AdminQQIDsEnv, strconv.FormatInt(testUserID, 10), "batch")
	actions := make(chan string, 3)
	c := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
		actions <- action.Action
		if len(actions) == 1 {
			// Change the SQL state after the first write, before the next part can start.
			if err := revoke(); err != nil {
				t.Error(err)
			}
		}
		return qqOK(201)
	})
	c.Scope = scope
	engine := newTestEngine(nil)
	engine.Scope = scope
	event := model.OneBotEvent{SelfID: testBotID, UserID: testUserID, MessageType: "private", MessageID: 101, IsAdmin: true}
	const request = `{"action":"send","arguments":{"target_group_id":"42","messages":[{"type":"plain","text":"first"},{"type":"file","url":"https://example.invalid/file"},{"type":"plain","text":"last"}]}}`
	result, err := c.qqActionHook(event, nil, nil, engine)(context.Background(), request)
	if err != nil || result.ExternalMessagesSent != 1 || len(actions) != 1 || <-actions != "send_group_msg" {
		t.Fatalf("split result=%+v err=%v", result, err)
	}
	items := qqItems(t, result.Content)
	if items[0].Status != "confirmed" || items[1].Status != "rejected" || !strings.Contains(items[1].Error, instanceconfig.ErrStateUnavailable.Error()) || items[2].Status != "not_sent" {
		t.Fatal(result.Content)
	}
}
