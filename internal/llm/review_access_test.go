package llm

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestModelAdmissionRevokedDuringReview(t *testing.T) {
	for _, mode := range []string{"lock", "retire", "reset and retire", "interrupt"} {
		for _, target := range []string{"free reply", "paid reply", "tool", "report"} {
			if target == "report" && mode == "interrupt" || target != "report" && mode == "reset and retire" {
				continue
			}
			t.Run(mode+"/"+target, func(t *testing.T) {
				s := new(admissionSession)
				models, life := admissionModels(t, s)
				e, _ := newSubagentTestEngine(models.Subagent(), nil)
				e.Models, e.Provider, e.MaxIterations = models, models.Dialogue(time.Second), 1
				e.Security = security.NewController(t.TempDir())
				e.Security.SetMode(security.ControlModeAggressive)
				session := e.SessionManager.GetOrCreate("private:fixture")
				run := RunContext{SessionID: session.ID(), ActorPlatform: "fixture", ActorUserID: "actor"}
				var ledger *forwardLedger
				if target != "free reply" {
					ledger = trackForward(t, e, nil)
					run.Billing = ledger.state
				}
				stage := security.StageModelOutput
				var executed atomic.Int32
				switch target {
				case "tool":
					stage = security.StageToolArgument
					e.ToolRegistry = map[string]ToolExecutor{"probe": injectionTool{"probe", func() (string, error) { executed.Add(1); return "executed", nil }}}
				case "report":
					stage = security.StageToolResult
				}
				s.respond = func(out *core.ChatResponse) {
					if target == "tool" {
						out.Message = injectionCalls("probe").Message
					} else {
						out.Message.Content = "private draft"
					}
				}
				entered, release := make(chan struct{}), make(chan struct{})
				resume := sync.OnceFunc(func() { close(release) })
				defer resume()
				e.Security.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
					if in.Stage == stage {
						close(entered)
						select {
						case <-ctx.Done():
						case <-release:
						}
					}
					return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
				}})
				done := make(chan struct{})
				var result AgentRunResult
				var report SubagentReport
				var err error
				go func() {
					defer close(done)
					if target == "report" {
						report, err = e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "task"})
						return
					}
					turn := session.ReserveSequenceTurn("sender", true, false)
					turn.Wait()
					defer turn.Done()
					messages, _, _ := session.PrepareTurnMessages(turn, "input", "input", run.Billing)
					run.Turn, run.Epoch = turn, turn.Epoch()
					result = e.RunMessagesWithContext(messages, run)
				}()
				receiveInjection(t, entered)
				switch mode {
				case "lock":
					if err := e.Security.Access.Lock(runActor(run), "fixture"); err != nil {
						t.Fatal(err)
					}
				case "retire", "reset and retire":
					if mode == "reset and retire" {
						if err := e.SessionManager.ResetSession(run.SessionID); err != nil {
							t.Fatal(err)
						}
					}
					if err := life.Disable("fixture-provider"); err != nil {
						t.Fatal(err)
					}
					if err := life.Enable(t.Context(), "fixture-provider"); err != nil {
						t.Fatal(err)
					}
				case "interrupt":
					next := session.ReserveSequenceTurn("sender", true, false)
					defer next.Done()
					select {
					case <-done:
					case <-time.After(time.Second):
						t.Error("classifier missed cancellation")
					}
				}
				resume()
				receiveInjection(t, done)
				if s.calls.Load() != 1 || executed.Load() != 0 || ledger != nil && (ledger.commits.Load() != 1 || ledger.releases.Load() != 0 || ledger.state.Usage().TotalTokens != 3) {
					t.Errorf("calls=%d executions=%d", s.calls.Load(), executed.Load())
				}
				if target == "report" {
					if err != nil || report.Resumable || report.TotalTokens != 3 || report.Iterations != 1 || report.Status != SubagentStatusFailed || strings.Contains(report.Report, "private draft") {
						t.Errorf("invalidated report=%+v err=%v", report, err)
					}
				} else if strings.Contains(result.Content, "private draft") || result.finalMessage != nil || mode == "interrupt" && (!result.Silent || !errors.Is(result.Error, context.Canceled)) || mode != "interrupt" && result.Usage.TotalTokens != 3 {
					t.Errorf("invalidated reply: blocked=%t silent=%t final=%t usage=%v err=%v", result.OutputBlocked, result.Silent, result.finalMessage != nil, result.Usage, result.Error)
				}
			})
		}
	}
}

func TestInterruptedSkillWriter(t *testing.T) {
	for _, stage := range []string{"activate", "prompt", "apply", "reconcile"} {
		t.Run(stage, func(t *testing.T) {
			db := openSkillDB(t)
			e, session, writer, parent := skillFixtureWithDB(t, db)
			module := e.SkillPolicy.(*skills.Module)
			snapshot, err := module.Store.Snapshot("alpha")
			if err != nil {
				t.Fatal(err)
			}
			before, epoch := session.SkillSnapshot()
			turn := e.skillTurn(parent)
			pool := db.SQL.(*sql.DB)
			pool.SetMaxOpenConns(1)
			conn, err := pool.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			waits := pool.Stats().WaitCount
			written := make(chan error, 1)
			go func() { written <- writer.SetEnabled("echo", false) }()
			deadline := time.Now().Add(2 * time.Second)
			for pool.Stats().WaitCount == waits {
				if time.Now().After(deadline) {
					t.Fatal("writer did not acquire the shared state")
				}
				time.Sleep(time.Millisecond)
			}
			ctx, cancel := context.WithCancel(parent)
			defer cancel()
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				var err error
				switch stage {
				case "activate":
					err = module.Activate(ctx, turn, "/alpha late")
				case "prompt":
					_, err = module.Prompt(ctx, turn)
				case "apply":
					_, err = module.ActivateSnapshot(ctx, turn, "alpha", "late", snapshot)
				case "reconcile":
					_, err = module.ReconcileSnapshot(ctx, epoch, snapshot, session, before, epoch)
				}
				done <- err
			}()
			receiveInjection(t, started)
			select {
			case err := <-done:
				t.Fatal("reader bypassed writer", err)
			case <-time.After(20 * time.Millisecond):
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			case <-time.After(time.Second):
				t.Error("canceled read blocked on writer")
			}
			_ = conn.Close()
			if err := receiveInjection(t, written); err != nil {
				t.Fatal(err)
			}
			if after, _ := session.SkillSnapshot(); len(after) != 4 || after["alpha"].Arguments != "synthetic arguments" {
				t.Error("late snapshot changed the session")
			}
			if ok, err := module.ActivateSnapshot(parent, turn, "alpha", "stale", snapshot); ok || err != nil {
				t.Error("stale snapshot accepted", err)
			}
		})
	}
}
