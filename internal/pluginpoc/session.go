package pluginpoc

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"regexp"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const maxDispatchPayload = 96 << 10

type dispatchLimits struct{ wire, result int }

// Dispatch checks run inside the session gate and under its cancelable
// context. Completion runs after the VM timeout context has been released.
type dispatchChecks struct {
	admit, complete func(context.Context) error
	fault           func(error)
}

var (
	demoLimits       = dispatchLimits{maxWire, maxText}
	sessionLimits    = dispatchLimits{256 << 10, 32 << 10}
	localToolName    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	subscriptionName = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)
)

// Declaration describes local tool names and subscriptions. The host adapter
// governs public names, subscriptions and the interpretation of any metadata.
type Declaration struct {
	Tools         []core.Tool
	Subscriptions []string
	Metadata      json.RawMessage
}

// Bridge is a request-private host callback, reachable only during an invoke
// dispatch and only for a granted operation.
type Bridge func(context.Context, string, string) (string, error)

// Session owns one serialized VM. Startup, invocation, subscriptions and
// disposal use the same gate; subscriptions never have a capability bridge.
type Session struct {
	*resourceMonitor
	vm      *vm // guarded by gate
	gate    chan struct{}
	stopped chan struct{}
	next    uint64 // guarded by gate

	tools, subscriptions, grants map[string]struct{} // immutable after startup
	mu                           sync.Mutex
	cancel                       context.CancelFunc // guarded by mu
	once                         sync.Once
	closeErr                     error
}

func openSession(ctx context.Context, source string, limits dispatchLimits) (*Session, string, error) {
	v, err := newVM(ctx, source)
	if err != nil {
		return nil, "", err
	}
	s := &Session{resourceMonitor: v.resourceMonitor, vm: v, gate: make(chan struct{}, 1), stopped: make(chan struct{})}
	start, err := s.dispatch(ctx, "start", "", limits, dispatchChecks{}, nil)
	if err != nil {
		return nil, "", err
	}
	return s, start, nil
}

func openDeclaredSession(ctx context.Context, source string, grants []string) (*Session, Declaration, error) {
	s, raw, err := openSession(ctx, source, sessionLimits)
	if err != nil {
		return nil, Declaration{}, err
	}
	d, err := s.declare(raw, grants)
	if err != nil {
		return nil, Declaration{}, errors.Join(err, s.Close())
	}
	return s, d, nil
}

func (s *Session) declare(raw string, grants []string) (Declaration, error) {
	var wire struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"tools"`
		Subscriptions []string        `json:"subscriptions"`
		Metadata      json.RawMessage `json:"metadata"`
	}
	if jsonv2.Unmarshal([]byte(raw), &wire, jsonv2.RejectUnknownMembers(true)) != nil || wire.Tools == nil || wire.Subscriptions == nil ||
		len(wire.Tools)+len(wire.Subscriptions) == 0 || (wire.Metadata != nil && !isJSONObject(wire.Metadata)) {
		return Declaration{}, ErrRuntime
	}
	d := Declaration{Tools: make([]core.Tool, 0, len(wire.Tools)), Subscriptions: wire.Subscriptions, Metadata: wire.Metadata}
	s.tools = make(map[string]struct{}, len(wire.Tools))
	for _, t := range wire.Tools {
		if _, duplicate := s.tools[t.Name]; duplicate || !localToolName.MatchString(t.Name) || t.Description == "" {
			return Declaration{}, ErrRuntime
		}
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader(t.Parameters))
		dec.UseNumber()
		if dec.Decode(&schema) != nil || schema["type"] != "object" {
			return Declaration{}, ErrRuntime
		}
		s.tools[t.Name] = struct{}{}
		d.Tools = append(d.Tools, core.Tool{Name: t.Name, Description: t.Description, Parameters: schema})
	}
	s.subscriptions = make(map[string]struct{}, len(wire.Subscriptions))
	for _, name := range wire.Subscriptions {
		if _, duplicate := s.subscriptions[name]; duplicate || name == "invoke" || !subscriptionName.MatchString(name) {
			return Declaration{}, ErrRuntime
		}
		s.subscriptions[name] = struct{}{}
	}
	s.grants = make(map[string]struct{}, len(grants))
	for _, grant := range grants {
		s.grants[grant] = struct{}{}
	}
	return d, nil
}

func isJSONObject(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) != 0 && data[0] == '{' && utf8.Valid(data) && json.Valid(data)
}

func (s *Session) Call(ctx context.Context, method, payload string, bridge Bridge) (string, error) {
	if method == "invoke" {
		return s.invoke(ctx, payload, sessionLimits, dispatchChecks{}, bridge, true)
	}
	if _, declared := s.subscriptions[method]; !declared {
		return "", ErrInvalid
	}
	if bridge != nil {
		return "", ErrDenied
	}
	if len(payload) > maxDispatchPayload {
		return "", ErrQuota
	}
	if !isJSONObject([]byte(payload)) {
		return "", ErrInvalid
	}
	return s.dispatch(ctx, "subscribe", `{"name":`+encode(method)+`,"event":`+payload+`}`, sessionLimits, dispatchChecks{}, nil)
}

func (s *Session) invoke(ctx context.Context, payload string, limits dispatchLimits, checks dispatchChecks, bridge Bridge, reportBridgeError bool) (string, error) {
	if bridge == nil {
		return "", ErrDenied
	}
	if len(payload) > maxDispatchPayload {
		return "", ErrQuota
	}
	var input struct {
		Name string  `json:"name"`
		Args *string `json:"args"`
	}
	// Package-specific fields (e.g. sticker confirmation) stay opaque here.
	if jsonv2.Unmarshal([]byte(payload), &input) != nil || input.Args == nil {
		return "", ErrInvalid
	}
	if _, declared := s.tools[input.Name]; !declared {
		return "", ErrDenied
	}
	var rejected error
	if fault := checks.fault; fault != nil {
		checks.fault = func(err error) {
			// A bridge rejection belongs to this request. A VM failure after
			// commit must retire the generation and never repeat the operation.
			if rejected == nil {
				fault(err)
			}
		}
	}
	out, err := s.dispatch(ctx, "invoke", payload, limits, checks, func(ctx context.Context, req request) (string, error) {
		if ctx.Err() != nil || rejected != nil {
			return "", ErrDenied
		}
		if _, granted := s.grants[req.Method]; !granted {
			rejected = ErrDenied
			return "", rejected
		}
		data, err := bridge(ctx, req.Method, req.Payload)
		rejected = err
		return data, err
	})
	if reportBridgeError {
		// Sticker calls preserve host rejections rather than treating them as
		// VM failures. A guest cannot turn a rejected capability into success.
		if rejected != nil && err == nil {
			return "", rejected
		}
		return out, err
	}
	if rejected != nil {
		// Managed calls preserve safe host outcomes such as cancellation and
		// denial even when guest code catches the rejection and converts it to
		// its generic runtime_failed response. Other host details (for example
		// database failures) are redacted as a generic runtime failure. A real
		// VM failure without a bridge rejection stays untouched and retires.
		safe, ok := safeBridgeRejection(rejected)
		if ok && (err == nil || errors.Is(err, ErrRuntime)) {
			return "", safe
		}
		if err == nil {
			return "", ErrRuntime
		}
	}
	return out, err
}

func safeBridgeRejection(err error) (error, bool) {
	switch {
	case errors.Is(err, ErrDenied):
		return ErrDenied, true
	case errors.Is(err, ErrQuota):
		return ErrQuota, true
	case errors.Is(err, ErrInvalid):
		return ErrInvalid, true
	case errors.Is(err, context.Canceled):
		return context.Canceled, true
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded, true
	default:
		return nil, false
	}
}

// Managed tools recheck authority after waiting for the VM gate and again
// before output admission. Close cancels either check without waiting for it.
func (s *Session) dispatch(ctx context.Context, method, payload string, limits dispatchLimits, checks dispatchChecks, serve service) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.stopped:
		return "", ErrDenied
	case s.gate <- struct{}{}:
	}
	defer func() { <-s.gate }()
	s.mu.Lock()
	select {
	case <-s.stopped:
		s.mu.Unlock()
		return "", ErrDenied
	default:
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		cancel()
		s.cancel = nil
		s.mu.Unlock()
	}()
	if checks.admit != nil {
		if err := checks.admit(ctx); err != nil {
			return "", err
		}
	}
	id := "start"
	if method != "start" {
		s.next++
		id = strconv.FormatUint(s.next, 10)
	}
	out, err := s.vm.callBounded(ctx, request{1, id, method, payload}, serve, limits.wire, limits.result)
	// Revoke before the serialized VM gate admits another invocation.
	if checks.fault != nil && ctx.Err() == nil && (errors.Is(err, ErrRuntime) || errors.Is(err, context.DeadlineExceeded)) {
		checks.fault(err)
	}
	if err == nil && checks.complete != nil {
		if err := checks.complete(ctx); err != nil {
			return "", err
		}
	}
	return out, err
}

func (s *Session) Close() error {
	if err := s.close(nil); err != nil {
		return ErrRuntime
	}
	return nil
}

func (s *Session) close(retire func()) error {
	s.once.Do(func() {
		s.mu.Lock()
		if s.cancel != nil {
			s.cancel()
		}
		close(s.stopped)
		s.mu.Unlock()
		s.gate <- struct{}{}
		defer func() { <-s.gate }()
		if retire != nil {
			retire()
		}
		data, err := s.vm.call(context.Background(), request{1, "stop", "stop", ""}, nil)
		s.vm = nil
		if err != nil {
			s.closeErr = err
		} else if data != "disposed" {
			s.closeErr = ErrRuntime
		}
	})
	return s.closeErr
}
