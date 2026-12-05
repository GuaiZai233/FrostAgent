package onebot

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/gorilla/websocket"
)

func singleConnectionTestPool(t *testing.T, db *storage.DB) *sql.DB {
	t.Helper()
	// The SQLite fixture uses *sql.DB even when storage exposes an interface.
	pool, ok := any(db.SQL).(*sql.DB)
	if !ok {
		t.Fatalf("expected a SQLite connection pool, got %T", db.SQL)
	}
	pool.SetMaxOpenConns(1)
	return pool
}

func TestSubagentWriteDuringSQLSettingsUpdate(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := singleConnectionTestPool(t, db)
	config, err := instanceconfig.OpenDatabase(db, "fixture-instance", false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, logs.General)
	defer scope.Cancel()
	engine := newTestEngine(nil)
	engine.Scope = scope
	conn := qqCrossSessionConnection(t, func(model.OneBotAction) oneBotAPIResponse { return qqOK(1) })
	conn.Scope = scope
	event := model.OneBotEvent{MessageType: "private", UserID: 11}
	session := engine.SessionManager.GetOrCreate(conn.historyKey(event))
	dest := newSubagentDestination(conn, engine, session, session.Epoch(), oneBotSenderLane(event.UserID), event, nil)
	job, cancel := context.WithCancel(context.WithValue(ctx, subagentWriteDestinationKey{}, dest))
	defer cancel()
	turn := session.ReserveSubagentCompletionTurn(job, dest.lane, dest.epoch)
	if !turn.WaitForCompletion() {
		t.Fatal("reservation failed")
	}
	defer turn.Done()

	hold, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	before := pool.Stats().WaitCount
	updateDone := make(chan error, 1)
	go func() { updateDone <- config.Update("SILENT_IGNORE_USER_IDS", "11", false) }()
	for pool.Stats().WaitCount == before {
		select {
		case <-ctx.Done():
			hold.Close()
			t.Fatal("settings update did not reach the occupied SQL pool")
		case <-time.After(time.Millisecond):
		}
	}

	completionDone := make(chan error, 1)
	go func() {
		_, _, writeErr := conn.writeTurnMessagePending(websocket.TextMessage, []byte(`{"action":"stale"}`), turn)
		completionDone <- writeErr
	}()
	ordinaryDone := make(chan error, 1)
	go func() { ordinaryDone <- conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"unrelated"}`)) }()
	select {
	case err := <-ordinaryDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		hold.Close()
		t.Fatal("settings lookup blocked unrelated socket write")
	}
	cancel()
	select {
	case err := <-completionDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled completion returned %v", err)
		}
	case <-ctx.Done():
		hold.Close()
		t.Fatal("canceled completion did not return")
	}
	hold.Close()
	select {
	case err := <-updateDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("settings update did not finish after releasing SQL connection")
	}
}

func TestSubagentSettingsCanChangeAfterFrameAdmission(t *testing.T) {
	scope := newTestScopeWithEnv(t, nil)
	defer scope.Cancel()
	engine := newTestEngine(nil)
	engine.Scope = scope
	conn := qqCrossSessionConnection(t, func(model.OneBotAction) oneBotAPIResponse { return qqOK(1) })
	conn.Scope = scope
	event := model.OneBotEvent{MessageType: "private", UserID: 11}
	session := engine.SessionManager.GetOrCreate(conn.historyKey(event))
	dest := newSubagentDestination(conn, engine, session, session.Epoch(), oneBotSenderLane(event.UserID), event, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !dest.admit(ctx, &conn.writeMu) {
		t.Fatal("first frame was not admitted")
	}
	// Keep the admitted frame in flight while the policy changes.
	updated := make(chan error, 1)
	go func() { updated <- scope.Config.Update("SILENT_IGNORE_USER_IDS", "11", false) }()
	select {
	case err := <-updated:
		conn.writeMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		conn.writeMu.Unlock()
		t.Fatal("in-flight frame prevented settings update")
	}
	if dest.admit(ctx, &conn.writeMu) {
		conn.writeMu.Unlock()
		t.Fatal("next frame admitted after policy changed")
	}
}

func TestSubagentWriteDuringAccessLookup(t *testing.T) {
	for _, revoke := range []string{"cancel", "ignore"} {
		t.Run(revoke, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			db, err := storage.Open(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			pool := singleConnectionTestPool(t, db)
			conn := qqCrossSessionConnection(t, func(model.OneBotAction) oneBotAPIResponse { return qqOK(1) })
			engine := newTestEngine(nil)
			engine.Scope = newTestScopeWithEnv(t, nil)
			defer engine.Scope.Cancel()
			conn.Scope = engine.Scope
			engine.Security = security.NewControllerSQL(db)
			event := model.OneBotEvent{MessageType: "private", UserID: 11}
			session := engine.SessionManager.GetOrCreate(conn.historyKey(event))
			dest := newSubagentDestination(conn, engine, session, session.Epoch(), oneBotSenderLane(event.UserID), event, nil)
			job, cancel := context.WithCancel(context.WithValue(ctx, subagentWriteDestinationKey{}, dest))
			defer cancel()
			turn := session.ReserveSubagentCompletionTurn(job, dest.lane, dest.epoch)
			if !turn.WaitForCompletion() {
				t.Fatal("reservation failed")
			}
			defer turn.Done()
			held, err := pool.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			before := pool.Stats().WaitCount
			done := make(chan error, 1)
			go func() {
				_, _, err := conn.writeTurnMessagePending(websocket.TextMessage, []byte(`{"action":"stale"}`), turn)
				done <- err
			}()
			for pool.Stats().WaitCount == before {
				select {
				case <-ctx.Done():
					t.Fatal("completion did not reach access lookup")
				case <-time.After(time.Millisecond):
				}
			}
			other := make(chan error, 1)
			go func() { other <- conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"unrelated"}`)) }()
			select {
			case err := <-other:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("access lookup blocked unrelated socket write")
			}
			switch revoke {
			case "cancel":
				cancel() // query must end while the connection is still held
			case "ignore":
				if err := engine.Scope.Config.Update("SILENT_IGNORE_USER_IDS", "11", false); err != nil {
					t.Fatal(err)
				}
				held.Close()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("revoked write returned %v", err)
				}
			case <-ctx.Done():
				t.Fatal("revoked write did not return")
			}
		})
	}
}
