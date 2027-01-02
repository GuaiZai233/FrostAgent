package llm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
	"github.com/google/uuid"
)

const (
	subagentDispatchMaxBatch = 4
	subagentDispatchWorkers  = 3
	// The instance-wide cap includes waiting, running and delivering jobs. A
	// slow adapter cannot build an unbounded queue of completed reports.
	subagentDispatchMaxPending = 16
)

var (
	ErrSubagentCompletionUnavailable = errors.New("当前会话不支持异步子Agent汇报")
	ErrSubagentQueueFull             = errors.New("子Agent任务队列已满，请稍后再委派")
)

// SubagentDispatchTask names the agent to execute a delegated task.
type SubagentDispatchTask struct {
	Agent string
	SubagentTask
}

// SubagentTicket identifies one accepted dispatch, not a resumable run. A
// resume can keep its previous run ID, which is reported in SubagentReport.
type SubagentTicket struct {
	TaskID string `json:"task_id"`
	Agent  string `json:"agent"`
	// TaskLabel is the reviewed, bounded task excerpt for the completion adapter.
	// It is omitted from JSON ticket serialization and never includes context/files.
	TaskLabel string `json:"-"`
}

type subagentScheduler struct {
	mu      sync.Mutex
	pending int
	workers chan struct{}
}

func (s *subagentScheduler) admit(count int) (chan struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if count > subagentDispatchMaxPending-s.pending {
		return nil, false
	}
	if s.workers == nil {
		s.workers = make(chan struct{}, subagentDispatchWorkers)
	}
	s.pending += count
	return s.workers, true
}

func (s *subagentScheduler) finish() {
	s.mu.Lock()
	s.pending--
	s.mu.Unlock()
}

type subagentJob struct {
	ticket SubagentTicket
	def    subagent.Definition
	task   SubagentTask
}

// DispatchSubagents atomically admits a batch without waiting for any task to
// finish. Only the admission uses ctx; accepted work does not inherit the
// dialogue turn's context or hooks. The adapter may order visible completions
// after the initiating turn using its own session lane.
func (e *Engine) DispatchSubagents(ctx context.Context, tasks []SubagentDispatchTask) ([]SubagentTicket, error) {
	if runCanceled(ctx) {
		return nil, context.Canceled
	}
	run, _ := RunContextFromContext(ctx)
	if run.SubagentCompletion == nil {
		return nil, ErrSubagentCompletionUnavailable
	}
	if e == nil {
		return nil, ErrSubagentUnavailable
	}
	if len(tasks) == 0 || len(tasks) > subagentDispatchMaxBatch {
		return nil, fmt.Errorf("一次须委派 1 到 %d 个子Agent任务", subagentDispatchMaxBatch)
	}
	ctx, leave, ok := e.enterAgent(ctx)
	if !ok {
		return nil, context.Canceled
	}
	defer leave()
	if e.Context().Err() != nil || subagentScopeCanceled(run.SubagentScope) {
		return nil, context.Canceled
	}
	snapshot, _, err := e.resolveSubagentTarget(ctx, run)
	if err != nil {
		if runCanceled(ctx) {
			return nil, context.Canceled
		}
		return nil, err
	}
	if snapshot != nil {
		run.RouteSnapshot = snapshot
	}

	jobs := make([]subagentJob, len(tasks))
	tickets := make([]SubagentTicket, len(tasks))
	for i, task := range tasks {
		def, ok := subagent.Lookup(task.Agent)
		if !ok || strings.TrimSpace(task.Task) == "" {
			return nil, fmt.Errorf("第 %d 个子Agent任务的 agent 或 task 无效", i+1)
		}
		id := "sat_" + uuid.NewString()
		ticket := SubagentTicket{TaskID: id, Agent: def.Name}
		task.Files = slices.Clone(task.Files)
		jobs[i] = subagentJob{ticket: ticket, def: def, task: task.SubagentTask}
		tickets[i] = ticket
	}

	// Capture the original session object and epoch. If an assigned epoch is
	// gone, do not silently attach these tasks to a replacement session.
	if run.Epoch == 0 && run.Turn != nil {
		run.Epoch = run.Turn.Epoch()
	}
	// Keep these contexts private: they are cancellation signals, not a way
	// for child tools to reach values from an adapter-owned context.
	run.subagentLifetime.connection = run.SubagentScope
	if run.SessionID != "" && e.SessionManager != nil {
		found, ok := e.SessionManager.Get(run.SessionID)
		if !ok {
			return nil, context.Canceled
		}
		session := found.(*SessionContext)
		if run.Turn != nil && run.Turn.session != nil && run.Turn.session != session {
			return nil, context.Canceled
		}
		run.subagentLifetime.epoch, run.Epoch = session.SubagentEpochLifetime(run.Epoch)
		if run.subagentLifetime.epoch == nil {
			return nil, context.Canceled
		}
	} else if run.Epoch != 0 {
		return nil, context.Canceled
	}
	if runCanceled(ctx) || run.subagentLifetime.canceled() {
		return nil, context.Canceled
	}
	engineCtx, batchDone, ok := e.enterBackground()
	if !ok {
		return nil, context.Canceled
	}
	workers, ok := e.subagentJobs.admit(len(jobs))
	if !ok {
		batchDone()
		return nil, ErrSubagentQueueFull
	}

	sandboxUse := e.reserveRunSandbox(run)
	var remaining atomic.Int32
	remaining.Store(int32(len(jobs)))
	for _, job := range jobs {
		child := detachedSubagentContext(run, job.ticket.TaskID)
		go func() {
			defer func() {
				e.subagentJobs.finish()
				if remaining.Add(-1) == 0 {
					sandboxUse.Done()
					batchDone()
				}
			}()
			if sandboxUse.Wait(engineCtx) {
				e.runSubagentJob(engineCtx, workers, child, job, run.SubagentCompletion)
			}
		}()
	}
	return tickets, nil
}

type subagentLifetime struct {
	engine     context.Context
	connection context.Context
	epoch      context.Context
}

func (l subagentLifetime) canceled() bool {
	return subagentScopeCanceled(l.engine) || subagentScopeCanceled(l.connection) || subagentScopeCanceled(l.epoch)
}

func subagentScopeCanceled(ctx context.Context) bool {
	return ctx != nil && ctx.Err() != nil
}

func detachedSubagentContext(run RunContext, taskID string) RunContext {
	child := RunContext{
		ToolHistoryRunID: taskID,
		SessionID:        run.SessionID,
		Owner:            run.Owner,
		OwnerType:        run.OwnerType,
		ActorUserID:      run.ActorUserID,
		ActorPlatform:    run.ActorPlatform,
		AdapterID:        run.AdapterID,
		InstanceID:       run.InstanceID,
		MemorySource:     memory.GroupMessage{MessageID: run.MemorySource.MessageID},
		RouteScope:       run.RouteScope,
		RouteSnapshot:    run.RouteSnapshot,
		SecurityNotice:   run.SecurityNotice,
		Mock:             run.Mock,
		Proactive:        run.Proactive,
		Awareness:        run.Awareness,
		Epoch:            run.Epoch,
		SubagentScope:    run.SubagentScope,
		subagentLifetime: run.subagentLifetime,
	}
	if run.TempChat != nil {
		temp := *run.TempChat
		child.TempChat = &temp
	}
	if run.Billing != nil {
		// These identity fields are fixed at creation; do not copy any of the
		// parent's counters, pending holds, or settlement/receipt state.
		child.Billing = &BillingRunState{
			Platform:      run.Billing.Platform,
			ExternalID:    run.Billing.ExternalID,
			DisplayName:   run.Billing.DisplayName,
			TaskID:        taskID,
			BillingActive: run.Billing.BillingActive,
		}
	}
	return child
}

func (e *Engine) runSubagentJob(engineCtx context.Context, workers chan struct{}, child RunContext, job subagentJob, complete func(context.Context, SubagentTicket, SubagentReport, *BillingRunState)) {
	// A sibling can release its worker before parent cancellation has reached
	// this job. Check the original lifetime at all runCanceled gates too.
	child.subagentLifetime.engine = engineCtx
	ctx, cancel := context.WithCancel(engineCtx)
	defer cancel()
	for _, lifetime := range []context.Context{child.subagentLifetime.connection, child.subagentLifetime.epoch} {
		if lifetime != nil {
			stop := context.AfterFunc(lifetime, cancel)
			defer stop()
		}
	}
	ctx = withRunContext(ctx, child)
	select {
	case workers <- struct{}{}:
	case <-ctx.Done():
		return
	}
	report, err := func() (report SubagentReport, err error) {
		defer func() { <-workers }()
		if runCanceled(ctx) {
			return report, context.Canceled
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				report = SubagentReport{
					Agent:  job.ticket.Agent,
					Status: SubagentStatusFailed,
					Report: e.ReportSubagentFailure(child, fmt.Errorf("panic: %v", recovered)),
				}
			}
		}()
		return e.runSubagent(ctx, job.def, job.task)
	}()
	if err != nil || runCanceled(ctx) {
		return
	}

	// RunSubagent's execution deadline must not consume the time needed to
	// deliver a timeout report. Bound delivery independently of execution.
	delivery, stopDelivery := context.WithTimeout(ctx, DefaultSubagentRunTimeout)
	defer stopDelivery()
	if err := e.subagentAccess(delivery, child); err != nil || runCanceled(ctx) || delivery.Err() != nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			e.Log().Error(logs.TOOL, fmt.Sprintf("子Agent汇报处理失败: task=%s: %v", job.ticket.TaskID, recovered))
		}
	}()
	label := truncateUTF8(strings.TrimSpace(job.task.Task), 512, "")
	blocked, decision := e.securityEvaluateContext(delivery, child, security.StageToolResult, security.SourceToolResult, label, SubagentToolName)
	if !blocked && !decision.IsFailure && decision.Action != security.WatchdogFilter {
		job.ticket.TaskLabel = label
		if decision.Action == security.WatchdogWarn {
			report.SecurityNotice = security.MediumRiskWarningNotice
		}
	}
	if e.subagentAccess(delivery, child) == nil && !child.modelRetired() && !runCanceled(delivery) {
		complete(delivery, job.ticket, report, child.Billing)
	}
}

// SubagentEpochLifetime is independent of every dialogue turn. All jobs from
// the same session epoch share its reset signal, not the current lane's signal.
func (s *SessionContext) SubagentEpochLifetime(expected uint64) (context.Context, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subagentEpochRetired || s.RecoveryError() != nil {
		return nil, 0
	}
	if s.epoch == 0 {
		s.epoch = 1
	}
	if expected != 0 && expected != s.epoch {
		return nil, 0
	}
	if s.subagentEpochCtx == nil {
		s.subagentEpochCtx, s.subagentEpochCancel = context.WithCancel(context.Background())
	}
	return s.subagentEpochCtx, s.epoch
}

func (s *SessionContext) cancelSubagentEpochLocked() {
	if s.subagentEpochCancel != nil {
		s.subagentEpochCancel()
		s.subagentEpochCtx, s.subagentEpochCancel = nil, nil
	}
}
