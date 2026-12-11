package security

import (
	"context"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLAccessAndAuditPersistWithoutLegacyFiles(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", filepath.Join(t.TempDir(), "security.db"))
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	principal, err := NewPrincipal("onebot", "test-user")
	if err != nil {
		t.Fatal(err)
	}
	controller := NewControllerSQL(db)
	if err := controller.Access.Lock(principal, "test reason"); err != nil {
		t.Fatal(err)
	}
	if err := controller.Audit.Append(AuditEvent{ID: "event-a", Principal: principal,
		Stage: "test", Source: "test", Action: "block", Hash: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	reopened := NewControllerSQL(db)
	locked, record, err := reopened.Access.IsLocked(principal)
	if err != nil || !locked || record.Reason != "test reason" {
		t.Fatalf("access lock was not recovered: %#v, %v", record, err)
	}
	events, err := reopened.Audit.List(10)
	if err != nil || len(events) != 1 || events[0].ID != "event-a" {
		t.Fatalf("audit event was not recovered: %#v, %v", events, err)
	}
	if err := reopened.Access.Unlock(principal); err != nil {
		t.Fatal(err)
	}
	locked, _, err = controller.Access.IsLocked(principal)
	if err != nil || locked {
		t.Fatalf("SQL unlock did not take effect: %v, %v", locked, err)
	}
}

// TestCancelledEvaluationDoesNotWaitForAccessLookup pins that an evaluation
// cancelled while its LastBlockedHash lookup waits for the single SQL
// connection stops waiting and fails closed: store reads follow the evaluation
// context, so a cancelled turn can never be held by access storage. The
// abandoned audit write must not appear once the connection frees up.
func TestCancelledEvaluationDoesNotWaitForAccessLookup(t *testing.T) {
	logs.Init(100)
	logs.Clear()
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", filepath.Join(t.TempDir(), "security.db"))
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	principal, err := NewPrincipal("onebot", "test-user")
	if err != nil {
		t.Fatal(err)
	}
	controller := NewControllerSQL(db)
	controller.SetMode(ControlModeAggressive)
	classified := 0
	controller.SetClassifier(&callbackClassifier{fn: func(context.Context, ClassificationInput) (ClassificationResult, error) {
		classified++
		return ClassificationResult{Category: RiskCategoryNone, RiskLevel: RiskLevelNone}, nil
	}})
	tx, err := db.SQL.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan WatchdogDecision, 1)
	go func() {
		done <- controller.EvaluateWithContext(ctx, principal, StageToolResult, SourceToolResult,
			"synthetic-receipt-text", AuditEvent{Session: "synthetic-session"})
	}()
	// Let the lookup park on the held connection before cancelling.
	time.Sleep(100 * time.Millisecond)
	cancel()
	var decision WatchdogDecision
	select {
	case decision = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled evaluation waited for the access lookup instead of exiting")
	}
	if decision.Action != WatchdogBlock || !decision.IsFailure {
		t.Fatalf("cancelled lookup must fail closed: %+v", decision)
	}
	if classified != 0 {
		t.Fatalf("stalled lookup must never reach the classifier: %d", classified)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	events, err := controller.Audit.List(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("cancelled evaluation wrote a late audit record: %+v", events)
	}
}
