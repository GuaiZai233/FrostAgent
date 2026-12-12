// Package scheduledtasks persists and runs instance-scoped message schedules.
package scheduledtasks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // Keep explicit IANA zones available on minimal hosts.
	"unicode"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/robfig/cron/v3"
)

const (
	Path             = "/api/v1/scheduled-tasks"
	maxContentBytes  = 16 << 10
	maxOutputBytes   = 64 << 10
	maxMetadataBytes = 1024
	maxTools         = 64

	KindMessage = "message"
	KindAgent   = "agent"

	StatusRunning   = "running"
	StatusSending   = "sending"
	StatusDelivered = "delivered"
	StatusSilent    = "silent"
	StatusFailed    = "failed"
	StatusMissed    = "missed"
	StatusUnknown   = "unknown"
	StatusCanceled  = "canceled"
)

var (
	// ErrDeliveryUnknown means an attempted delivery might have reached its destination.
	// Wrap it when the provider cannot definitively acknowledge or reject the send.
	ErrDeliveryUnknown = errors.New("delivery outcome unknown")
	ErrNotFound        = errors.New("scheduled task or run not found")
	ErrConflict        = errors.New("scheduled task state conflict")
	ErrBusy            = errors.New("scheduled task capacity is busy")
	ErrInvalid         = errors.New("invalid scheduled task request")
	ErrUnavailable     = errors.New("scheduled task worker unavailable")
)

type Task struct {
	ID                  string     `json:"id"`
	Revision            int64      `json:"revision"`
	Name                string     `json:"name"`
	Enabled             bool       `json:"enabled"`
	Kind                string     `json:"kind"`
	Cron                string     `json:"cron,omitempty"`
	RunAt               *time.Time `json:"run_at,omitempty"`
	Timezone            string     `json:"timezone"`
	Platform            string     `json:"platform"`
	AdapterID           string     `json:"adapter_id,omitempty"`
	MessageType         string     `json:"message_type"`
	TargetID            string     `json:"target_id"`
	Content             string     `json:"content"`
	Tools               []string   `json:"tools,omitempty"`
	NextRunAt           *time.Time `json:"next_run_at,omitempty"`
	CreatedAt           *time.Time `json:"created_at,omitempty"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
	LastRunStatus       string     `json:"last_run_status,omitempty"`
	LastScheduledAt     *time.Time `json:"last_scheduled_at,omitempty"`
	ConsecutiveFailures int64      `json:"consecutive_failures"`
}

type Run struct {
	ID          string     `json:"id"`
	ScheduledAt time.Time  `json:"scheduled_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Status      string     `json:"status"`
	Output      string     `json:"output,omitempty"`
	Error       string     `json:"error,omitempty"`
	Model       string     `json:"model,omitempty"`
	Usage       int        `json:"usage,omitempty"`
}

type Result struct {
	Output string `json:"output"`
	Silent bool   `json:"silent"`
	Usage  int    `json:"usage"`
	Model  string `json:"model"`
}

type ToolOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type GenerateFunc func(context.Context, Task, time.Time) (Result, error)
type DeliverFunc func(context.Context, Task, string) error

type Service struct {
	db         *storage.DB
	instanceID string
	generate   GenerateFunc
	deliver    DeliverFunc
	tools      func() []ToolOption
	logError   func(error)
	now        func() time.Time

	wake       chan struct{}
	generation chan struct{}
	delivery   chan struct{}
	running    atomic.Bool
	reconcile  atomic.Bool

	workerMu  sync.Mutex
	workerCtx context.Context // nil outside completed recovery and active worker lifetimes
	resends   sync.WaitGroup
}

func New(db *storage.DB, instanceID string, generate GenerateFunc, deliver DeliverFunc, tools func() []ToolOption, logError func(error)) *Service {
	return &Service{
		db: db, instanceID: instanceID, generate: generate, deliver: deliver, tools: tools, logError: logError,
		now: time.Now, wake: make(chan struct{}, 1), generation: make(chan struct{}, 1), delivery: make(chan struct{}, 1),
	}
}

func (s *Service) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) report(err error) {
	if err != nil && s.logError != nil {
		s.logError(err)
	}
}

func (s *Service) toolOptions() []ToolOption {
	options := []ToolOption{}
	if s.tools != nil {
		options = append(options, s.tools()...)
	}
	return options
}

func invalid(message string) error { return fmt.Errorf("%w: %s", ErrInvalid, message) }

func validText(value string, limit int, multiline bool) bool {
	if len(value) > limit || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) && !(multiline && (r == '\n' || r == '\r' || r == '\t')) {
			return false
		}
	}
	return true
}

func loadZone(zone string) (*time.Location, error) {
	if zone == "" || zone == "Local" || zone == "localtime" || !validText(zone, 128, false) {
		return nil, invalid("timezone must be an explicit IANA timezone")
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, invalid("timezone must be an explicit IANA timezone")
	}
	return loc, nil
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

type schedule struct {
	cron   cron.Schedule
	zone   *time.Location
	onceAt *time.Time
}

func parseCron(expression string, loc *time.Location) (schedule, error) {
	if !validText(expression, 128, false) || len(strings.Fields(expression)) != 5 ||
		strings.Contains(expression, "=") || strings.HasPrefix(strings.TrimSpace(expression), "@") {
		return schedule{}, invalid("cron must have five fields and use the separate timezone")
	}
	parsed, err := cronParser.Parse(expression)
	if err != nil {
		return schedule{}, invalid("invalid five-field cron expression")
	}
	return schedule{cron: parsed, zone: loc}, nil
}

func (sc schedule) next(after time.Time) *time.Time {
	if sc.onceAt != nil {
		if sc.onceAt.After(after) {
			return sc.onceAt
		}
		return nil
	}
	next := sc.cron.Next(after.In(sc.zone))
	if next.IsZero() || next.Year() > 9999 {
		return nil
	}
	return instantPtr(next)
}

func scheduleFor(task Task) (schedule, error) {
	loc, err := loadZone(task.Timezone)
	if err != nil {
		return schedule{}, err
	}
	if (task.Cron == "") == (task.RunAt == nil) {
		return schedule{}, invalid("provide exactly one of cron or run_at")
	}
	if task.RunAt != nil {
		if task.RunAt.IsZero() || task.RunAt.UTC().Year() < 1 || task.RunAt.UTC().Year() > 9999 {
			return schedule{}, invalid("run_at is out of range")
		}
		return schedule{zone: loc, onceAt: instantPtr(*task.RunAt)}, nil
	}
	return parseCron(task.Cron, loc)
}

func (s *Service) validate(task *Task, now time.Time) (schedule, error) {
	return s.validateTask(task, now, false)
}

func (s *Service) validateTask(task *Task, now time.Time, preserveUnavailableTools bool) (schedule, error) {
	if !validText(task.Name, 256, false) || strings.TrimSpace(task.Name) == "" {
		return schedule{}, invalid("name is required and must not exceed 256 bytes or contain control characters")
	}
	task.Name = strings.TrimSpace(task.Name)
	if task.Kind != KindMessage && task.Kind != KindAgent {
		return schedule{}, invalid("kind must be message or agent")
	}
	if task.Platform != "qq" && task.Platform != "onebot" {
		return schedule{}, invalid("platform must be qq or onebot")
	}
	if task.AdapterID != "" && task.AdapterID != "onebot" {
		return schedule{}, invalid("adapter_id must be empty or onebot")
	}
	if task.MessageType != "group" && task.MessageType != "private" {
		return schedule{}, invalid("message_type must be group or private")
	}
	target, err := strconv.ParseInt(task.TargetID, 10, 64)
	if err != nil || target <= 0 || strconv.FormatInt(target, 10) != task.TargetID {
		return schedule{}, invalid("target_id must be a canonical positive int64 string")
	}
	if !validText(task.Content, maxContentBytes, true) || strings.TrimSpace(task.Content) == "" {
		return schedule{}, invalid("content is required and must not exceed 16384 bytes or contain invalid control characters")
	}
	if len(task.Tools) > maxTools || (task.Kind == KindMessage && len(task.Tools) != 0) {
		return schedule{}, invalid("at most 64 tools may be selected, and only for agent tasks")
	}
	if len(task.Tools) > 0 {
		allowed := make(map[string]bool)
		if preserveUnavailableTools {
			for _, id := range task.Tools {
				allowed[id] = true
			}
		} else {
			for _, opt := range s.toolOptions() {
				allowed[opt.ID] = true
			}
		}
		for _, tool := range task.Tools {
			if tool == "" || !validText(tool, 256, false) || !allowed[tool] {
				return schedule{}, invalid("tools must contain distinct, available tool IDs")
			}
			delete(allowed, tool)
		}
	}
	if !validText(task.Cron, 128, false) {
		return schedule{}, invalid("cron contains invalid characters or exceeds 128 bytes")
	}
	task.Cron = strings.Join(strings.Fields(task.Cron), " ")
	sc, err := scheduleFor(*task)
	if err != nil {
		return schedule{}, err
	}
	if sc.cron != nil && sc.next(now) == nil {
		return schedule{}, invalid("cron has no upcoming occurrences")
	}
	task.RunAt = sc.onceAt
	return sc, nil
}

func instant(t time.Time) time.Time     { return t.UTC().Truncate(time.Microsecond) }
func instantPtr(t time.Time) *time.Time { t = instant(t); return &t }
