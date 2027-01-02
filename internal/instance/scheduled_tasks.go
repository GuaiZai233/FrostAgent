package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func newScheduledTasks(db *storage.DB, instanceID string, runAgent agentservice.ScheduledRunner, mcpManager *mcp.Manager, dispatcher *core.DefaultDispatcher, scope *runtimescope.Scope) *scheduledtasks.Service {
	var service *scheduledtasks.Service
	service = scheduledtasks.New(db, instanceID,
		func(ctx context.Context, task scheduledtasks.Task, scheduledAt time.Time) (scheduledtasks.Result, error) {
			ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			location, err := time.LoadLocation(task.Timezone)
			if err != nil {
				return scheduledtasks.Result{}, err
			}
			input := agentservice.ScheduledInput{
				TaskID: task.ID, Instruction: task.Content, Timezone: task.Timezone, Preview: scheduledtasks.IsPreview(ctx),
				LocalTime: scheduledAt.In(location).Format(time.RFC3339),
				Scope:     modelservice.Scope{Platform: "qq"},
			}
			if task.MessageType == "group" {
				input.Scope.GroupID = task.TargetID
			}
			checkRevision := service.RevisionCheck(ctx, task)
			availableRevision := func(ctx context.Context) error {
				if err := checkRevision(ctx); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if errors.Is(err, scheduledtasks.ErrConflict) {
						return err
					}
					return errors.New("无法确认当前定时任务的查询授权")
				}
				return nil
			}
			if err := availableRevision(ctx); err != nil {
				return scheduledtasks.Result{}, err
			}
			if len(task.Tools) > 0 {
				available := make(map[string]mcp.ScheduledTool)
				for _, tool := range mcpManager.ScheduledTools() {
					available[tool.ID] = tool
				}
				for _, id := range task.Tools {
					tool, ok := available[id]
					if !ok {
						return scheduledtasks.Result{}, errors.New("任务选定的只读工具已禁用、不可用或被撤销")
					}
					input.Tools = append(input.Tools, agentservice.ScheduledTool{
						Definition: tool.Definition,
						Call: func(ctx context.Context, args string) (string, error) {
							if err := availableRevision(ctx); err != nil {
								return "", err
							}
							value, callErr := mcpManager.CallScheduledTool(ctx, id, args)
							if err := availableRevision(ctx); err != nil {
								return "", err
							}
							return value, callErr
						},
					})
				}
			}
			result, err := runAgent(runtimescope.WithContext(ctx, scope), input)
			return scheduledtasks.Result{Output: result.Output, Silent: result.Silent, Usage: result.Usage, Model: result.Model}, err
		},
		func(ctx context.Context, task scheduledtasks.Task, text string) error {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			err := dispatcher.DispatchConfirmed(ctx, "onebot", core.OutgoingMessage{
				Platform: task.Platform, TargetID: task.TargetID, MessageType: task.MessageType, Content: text,
			})
			if errors.Is(err, core.ErrDeliveryUnconfirmed) {
				return fmt.Errorf("%w: 未收到 OneBot 投递确认", scheduledtasks.ErrDeliveryUnknown)
			}
			return err
		},
		func() []scheduledtasks.ToolOption {
			var options []scheduledtasks.ToolOption
			for _, tool := range mcpManager.ScheduledTools() {
				options = append(options, scheduledtasks.ToolOption{ID: tool.ID, Label: tool.Label})
			}
			return options
		},
		func(err error) { scope.Log().Error(logs.SYSTEM, "定时任务调度器: "+err.Error()) },
	)
	return service
}

func isScheduledExecution(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	suffix, ok := strings.CutPrefix(path, scheduledtasks.Path+"/")
	if !ok {
		return false
	}
	parts := strings.Split(suffix, "/")
	return (len(parts) == 2 && parts[1] == "preview") ||
		(len(parts) == 4 && parts[1] == "runs" && parts[3] == "resend")
}

func authorizeScheduledTasks(w http.ResponseWriter, r *http.Request, getenv func(string) string) bool {
	w.Header().Set("Cache-Control", "no-store")
	if err := managementauth.Authorize(r.Context(), r.Header, getenv); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return false
	}
	return true
}

func scheduledExecutionUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"error":"实例未运行"}`))
}

func scheduledTasksHandler(service *scheduledtasks.Service, scope *runtimescope.Scope, getenv func(string) string, stopping *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorizeScheduledTasks(w, r, getenv) {
			return
		}
		if !isScheduledExecution(r.Method, r.URL.Path) {
			service.ServeHTTP(w, r)
			return
		}
		if stopping != nil && stopping.Load() {
			scheduledExecutionUnavailable(w)
			return
		}
		done, admitted := scope.Enter()
		if admitted && stopping != nil && stopping.Load() {
			done()
			admitted = false
		}
		if !admitted {
			scheduledExecutionUnavailable(w)
			return
		}
		defer done()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		runtimeCtx := scope.Context()
		stop := context.AfterFunc(runtimeCtx, cancel)
		defer stop()
		if runtimeCtx.Err() != nil {
			cancel()
		}
		service.ServeHTTP(w, r.WithContext(ctx))
	})
}
