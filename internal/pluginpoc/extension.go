//go:build plugins

package pluginpoc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

// Experimental, controlled cross-language extension adapter for the Phase 2
// work. It reuses the existing MoeJS VM, Bridge, Session limits and pluginlife
// public services, but deliberately keeps its wire methods private to this
// adapter. It does not define a permanent cross-language protocol and is never
// a verified plugin artifact loader: only digest-pinned, repository-controlled
// fixtures reach it, and every service/event/capability operation is still
// explicitly authorized by the Host.

const (
	maxExtensionScript      = 1 << 20
	extensionDispatchGlobal = "\nFrostExtension.dispatch;"
	extensionPutBytesMethod = "service.putBytes"
	extensionGetBytesMethod = "service.getBytes"
)

var (
	extensionServiceName    = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	extensionOperationName  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	extensionEventName      = regexp.MustCompile(`^[a-z][a-z0-9_./-]{0,63}$`)
	extensionCapabilityName = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
)

func validExtensionIdentityPart(value string) bool {
	if value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return false
	}
	return strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) < 0
}

// ControlledScript is an immutable, digest-checked fixture script. Callers
// must obtain it from a repository fixture or reviewed host artifact; it must
// never be constructed from arbitrary user, network or workspace scripts.
type ControlledScript struct {
	fixture string
	digest  string
	source  string
}

func (s ControlledScript) Fixture() string { return s.fixture }
func (s ControlledScript) Digest() string  { return s.digest }
func (s ControlledScript) valid() bool {
	if !validExtensionIdentityPart(s.fixture) || s.source == "" || len(s.source) > maxExtensionScript || len(s.digest) != 64 {
		return false
	}
	sum := sha256.Sum256([]byte(s.source))
	return hex.EncodeToString(sum[:]) == s.digest
}

// controlledFixtureDigests is the complete allow-list of experimental fixture
// scripts. It is intentionally separate from the production plugins.Verified
// trust list and grants no production authority; callers cannot supply an
// arbitrary source paired with a self-computed digest.
var controlledFixtureDigests = map[string]string{
	"extension-provider":       "f91cf99e6b3cfecb6b4bbce2ce4db4b501bd764351a78e7009952103c2c85ecf",
	"extension-consumer":       "542cb0e53c4af7a1ed75209c7d6454fcbb9a1fc9e9207fa9f2b383d55e1c8410",
	"extension-storage":        "0a9852fbad0ed43170cb38e4f4655b7b64dbd9b7b51986523de0f9a6a779d814",
	"extension-storage-fail":   "20bc8d42d1b4cb25d1c1b8a04502c0127711f1c47d365cecf0bb63cd3028c9b1",
	"extension-resources":      "d009def51349a09f15165b61f45f25f12ac638329e9d4bf6285243c593b0c5fe",
	"extension-model-consumer": "b823fd9b1356c76ebe9cfe3645c013060ad73695195296740ccf17053485d58f",
	"extension-agent":          "744584768c3d490b7c17202ad89aea37649fc6c9b10ae764040397fd9bcc6604",
	"extension-dialogue-agent": "cd052109f7da6a007758bff225938ad60aa3de5f6bb4f20198c39cd78f33c547",
	"extension-model":          "0b03a0147dd2f1b5671cb5bd03357267fdff275c94fa4c5e4261a456c4af9e70",
}

// LoadControlledExtension returns a ControlledScript only for bytes matching
// one of the fixed controlled fixture IDs. Unknown IDs and mismatched bytes
// are denied; there is deliberately no API accepting an arbitrary expected
// digest or an arbitrary fixture identity.
func LoadControlledExtension(fixture string, raw []byte) (ControlledScript, error) {
	expected, ok := controlledFixtureDigests[fixture]
	if !ok || len(raw) == 0 || len(raw) > maxExtensionScript || !utf8.Valid(raw) {
		return ControlledScript{}, ErrDenied
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != expected {
		return ControlledScript{}, ErrDenied
	}
	return ControlledScript{fixture: fixture, digest: expected, source: string(raw)}, nil
}

// ExtensionIdentity is host-owned. Generation is filled from the actual
// pluginlife.Run generation when the candidate activates.
type ExtensionIdentity struct {
	Instance       string
	PluginID       string
	ArtifactID     string
	ArtifactDigest string
	Generation     uint64
}

// ExtensionServiceSpec declares one provided service and its operations.
type ExtensionServiceSpec struct {
	Name       string
	Operations []string
}

// ExtensionEventSpec declares one event listener. Middleware listeners may use
// next() during a waterfall dispatch; prepend registers at the head.
type ExtensionEventSpec struct {
	Name       string
	Middleware bool
	Prepend    bool
}

// ExtensionSpec is the Host-owned declaration checked against what the script
// reports at startup. Hosts still grant capabilities separately.
type ExtensionSpec struct {
	ProvidesServices []ExtensionServiceSpec
	RequiresServices []string
	OptionalServices []string
	Events           []ExtensionEventSpec
	Tools            []string
	Capabilities     []string
	// Storage is the host-owned activation-time storage declaration expected
	// from the script. It is validated and applied by the host before tools or
	// services are published; guest tool inputs cannot invoke migrations.
	Storage *pluginstorage.DeclareRequest
}

// ExtensionClient translates a declared dependency's wire values for a single
// guest dispatch. Its context is canceled when that dispatch leaves the VM.
type ExtensionClient interface {
	Call(context.Context, string, any) (any, error)
	// Scheduling and payload size are independent host decisions. Even a
	// small metadata request may queue behind a provider's network call.
	WaitsForProvider(operation string) bool
	AllowsLargePayload(operation string) bool
}

// DependencyBinder runs in the trusted adapter, after declaration and
// availability checks. Only the binder sees the calling adapter's context.
// The client itself receives the detached VM context. An error denies the
// call, while (nil, nil) selects the ordinary JSON service.
type DependencyBinder func(context.Context, *pluginlife.Run, string) (ExtensionClient, error)

// ExtensionConfig supplies the Host-owned identity, spec, controlled script and
// explicit capability grants. OnStart is a host insertion seam (for example to
// hand Tools/CallTool to an ordinary tool adapter); it is not guest visible.
type ExtensionConfig struct {
	Identity            ExtensionIdentity
	Version             string
	Source              pluginlife.Source
	Spec                ExtensionSpec
	Script              ControlledScript
	Hub                 *events.Hub
	Gate                *CapabilityGate
	GrantedCapabilities []string
	OnStart             func(*Extension)
	// PrepareHost is an optional host-only publication seam called during
	// activation after the declaration is verified. It may prepare host-owned
	// resources (for example ordinary tool registrations) and register their
	// cleanup with Run.Own. The returned commit function runs inside the single
	// Run.Stage publication before the staged capability grant is committed;
	// it must be short, non-blocking and failure-safe.
	PrepareHost func(ctx context.Context, run *pluginlife.Run, ext *Extension) (func(context.Context, *pluginlife.Run) error, error)
	// BindService optionally lets a controlled host adapter publish one declared
	// provided service with a typed host binding instead of the generic JSON
	// guest handler. It runs only for a service declared in Spec, during
	// activation, before the staged service becomes callable. Returning true
	// means the binder called Run.ProvideService itself; false falls through to
	// the generic binding. The callback is never guest visible.
	BindService func(ctx context.Context, run *pluginlife.Run, ext *Extension, service ExtensionServiceSpec) (bool, error)
	// BindDependency is consulted only for declared, available services. Its
	// result lives on this dispatch's bridge. A nil result uses plain JSON.
	BindDependency DependencyBinder
	// AuthorizeCall is an optional host-only guard for controlled adapters. It
	// runs with the host call context before guest code enters the VM, after
	// acquiring the VM gate, before every bridge side effect and before a result
	// is accepted. Operation labels are "tool:<name>", "service:<name>" and
	// "event:<name>". A non-nil error fails closed as ErrDenied. The callback,
	// operation labels and host context values are never exposed to guest code.
	AuthorizeCall func(ctx context.Context, operation string) error
	// MergeBackup optionally supplies a host-trusted pure-data backup merge
	// callback for this fixture's owner. It receives detached JSON owner
	// snapshots and never exposes SQL, host or authority handles to guest code.
	MergeBackup func(context.Context, []byte, []byte) ([]byte, error)
	// MergeBackupVersion optionally declares the supported data version.
	MergeBackupVersion int
}

func cloneExtensionSpec(spec ExtensionSpec) (ExtensionSpec, error) {
	out := ExtensionSpec{
		RequiresServices: slices.Clone(spec.RequiresServices),
		OptionalServices: slices.Clone(spec.OptionalServices),
		Tools:            slices.Clone(spec.Tools),
		Capabilities:     slices.Clone(spec.Capabilities),
	}
	if spec.Storage != nil {
		cloned, err := normalizeStorageDeclaration(spec.Storage)
		if err != nil {
			return ExtensionSpec{}, ErrInvalid
		}
		out.Storage = cloned
	}
	provided := make(map[string]struct{}, len(spec.ProvidesServices))
	for _, service := range spec.ProvidesServices {
		if !extensionServiceName.MatchString(service.Name) {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := provided[service.Name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		provided[service.Name] = struct{}{}
		if len(service.Operations) == 0 {
			return ExtensionSpec{}, ErrInvalid
		}
		operations := make(map[string]struct{}, len(service.Operations))
		for _, operation := range service.Operations {
			if !extensionOperationName.MatchString(operation) {
				return ExtensionSpec{}, ErrInvalid
			}
			if _, duplicate := operations[operation]; duplicate {
				return ExtensionSpec{}, ErrInvalid
			}
			operations[operation] = struct{}{}
		}
		out.ProvidesServices = append(out.ProvidesServices, ExtensionServiceSpec{
			Name: service.Name, Operations: slices.Clone(service.Operations),
		})
	}
	seen := make(map[string]struct{})
	for _, name := range out.RequiresServices {
		if !extensionServiceName.MatchString(name) {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := seen[name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		seen[name] = struct{}{}
	}
	optional := make(map[string]struct{})
	for _, name := range out.OptionalServices {
		if !extensionServiceName.MatchString(name) {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := optional[name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, required := seen[name]; required {
			return ExtensionSpec{}, ErrInvalid
		}
		optional[name] = struct{}{}
	}
	eventsSeen := make(map[string]struct{})
	for _, event := range spec.Events {
		if !extensionEventName.MatchString(event.Name) || event.Name == "invoke" {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := eventsSeen[event.Name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		eventsSeen[event.Name] = struct{}{}
		out.Events = append(out.Events, event)
	}
	toolsSeen := make(map[string]struct{})
	for _, name := range out.Tools {
		if !localToolName.MatchString(name) {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := toolsSeen[name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		toolsSeen[name] = struct{}{}
	}
	capabilitiesSeen := make(map[string]struct{})
	for _, name := range out.Capabilities {
		if !extensionCapabilityName.MatchString(name) {
			return ExtensionSpec{}, ErrInvalid
		}
		if _, duplicate := capabilitiesSeen[name]; duplicate {
			return ExtensionSpec{}, ErrInvalid
		}
		capabilitiesSeen[name] = struct{}{}
	}
	return out, nil
}

// NewExtensionDefinition validates host configuration and returns the
// pluginlife definition that activates one controlled TypeScript fixture. It
// never accepts raw scripts and never authorizes a capability implicitly.
func NewExtensionDefinition(cfg ExtensionConfig) (pluginlife.Definition, error) {
	if !cfg.Script.valid() {
		return pluginlife.Definition{}, ErrDenied
	}
	if !validExtensionIdentityPart(cfg.Identity.Instance) ||
		!validExtensionIdentityPart(cfg.Identity.PluginID) ||
		!validExtensionIdentityPart(cfg.Identity.ArtifactID) ||
		!validExtensionIdentityPart(cfg.Identity.ArtifactDigest) ||
		cfg.Identity.ArtifactID != cfg.Script.fixture ||
		cfg.Identity.ArtifactDigest != cfg.Script.digest {
		return pluginlife.Definition{}, ErrDenied
	}
	spec, err := cloneExtensionSpec(cfg.Spec)
	if err != nil {
		return pluginlife.Definition{}, err
	}
	granted := slices.Clone(cfg.GrantedCapabilities)
	declared := make(map[string]struct{}, len(spec.Capabilities))
	for _, capability := range spec.Capabilities {
		declared[capability] = struct{}{}
	}
	grantSeen := make(map[string]struct{}, len(granted))
	for _, capability := range granted {
		if !extensionCapabilityName.MatchString(capability) {
			return pluginlife.Definition{}, ErrInvalid
		}
		if _, duplicate := grantSeen[capability]; duplicate {
			return pluginlife.Definition{}, ErrInvalid
		}
		grantSeen[capability] = struct{}{}
		if _, ok := declared[capability]; !ok {
			return pluginlife.Definition{}, ErrDenied
		}
	}
	if (len(spec.Capabilities) != 0 || len(granted) != 0) && (cfg.Gate == nil || cfg.Gate.handler == nil) {
		return pluginlife.Definition{}, ErrDenied
	}
	if len(spec.Events) != 0 && cfg.Hub == nil {
		return pluginlife.Definition{}, ErrInvalid
	}
	if spec.Storage != nil {
		if !slices.Contains(spec.RequiresServices, pluginstorage.ServiceName) {
			return pluginlife.Definition{}, ErrInvalid
		}
		if err := pluginstorage.ValidateDeclaration(*spec.Storage); err != nil {
			return pluginlife.Definition{}, ErrInvalid
		}
	}
	source := cfg.Source
	if source == "" {
		source = pluginlife.Local
	}
	if source != pluginlife.Local && source != pluginlife.Bundled {
		return pluginlife.Definition{}, ErrInvalid
	}
	version := cfg.Version
	if version == "" {
		version = "0.0.0-extension-fixture"
	}
	needs := make([]string, 0, len(spec.ProvidesServices))
	for _, service := range spec.ProvidesServices {
		needs = append(needs, service.Name)
	}
	cfg.Spec = spec
	cfg.GrantedCapabilities = granted
	cfg.Source = source
	cfg.Version = version
	return pluginlife.Definition{
		ID: cfg.Identity.PluginID, Version: version, Source: source,
		ProvidesServices: needs,
		RequiresServices: slices.Clone(spec.RequiresServices),
		OptionalServices: slices.Clone(spec.OptionalServices),
		Activate: func(ctx context.Context, run *pluginlife.Run) error {
			return activateExtension(ctx, run, cfg)
		},
		MergeBackup: cfg.MergeBackup, MergeBackupVersion: cfg.MergeBackupVersion,
	}, nil
}

// Extension is one active controlled fixture generation. Its methods are used
// by the host adapter and are safe for concurrent calls (the session gate
// serializes VM admission).
type Extension struct {
	identity       ExtensionIdentity
	spec           ExtensionSpec
	script         ControlledScript
	session        *extensionSession
	run            *pluginlife.Run
	access         *CapabilityAccess
	boundServices  []string
	bindDependency DependencyBinder
	authorizeCall  func(context.Context, string) error
	tools          map[string]core.Tool
	toolList       []core.Tool
	// callMarker is an opaque non-authorizing token carried on the call path
	// through detached event/service boundaries. Reaching this VM with the
	// same marker is a reentrant callback and is rejected instead of waiting
	// on the VM gate. Other callers carry no matching marker and queue.
	callMarker pluginlife.CallPathMarker
}

var extensionCallMarkerSeq atomic.Uint64

func (e *Extension) Identity() ExtensionIdentity {
	if e == nil {
		return ExtensionIdentity{}
	}
	return e.identity
}

func (e *Extension) Resources() *Resources {
	if e == nil || e.session == nil {
		return nil
	}
	return e.session.Resources()
}

// Valid reports whether this exact generation is currently live: its owning
// Run is active, its generation identity matches, and any capability grant is
// committed and not revoked. Candidates, held runs and retired snapshots are
// never valid.
func (e *Extension) Valid() bool {
	if e == nil || e.session == nil || e.run == nil || !e.run.Active() || e.run.Context().Err() != nil {
		return false
	}
	if e.identity.Generation != e.run.Generation {
		return false
	}
	return e.access == nil || e.access.usable()
}

func (e *Extension) admit() error {
	if e == nil || e.session == nil || e.run == nil {
		return ErrDenied
	}
	if e.run.Context().Err() != nil || (e.access != nil && e.access.revokedState()) {
		e.failClosed()
		return ErrDenied
	}
	if !e.Valid() {
		return ErrDenied
	}
	return nil
}

func (e *Extension) recheck() error {
	if e.Valid() {
		return nil
	}
	e.failClosed()
	return ErrDenied
}

func (e *Extension) failClosed() {
	if e == nil {
		return
	}
	if e.access != nil {
		e.access.Revoke()
	}
	if e.session != nil {
		e.session.interrupt()
	}
}

// Tools returns the declared ordinary tool definitions. The next batch can
// wrap each definition in a toolruntime.ExtensionRegistration whose Execute
// calls CallTool and whose Check verifies the live host grant.
func (e *Extension) Tools() []core.Tool {
	if e == nil {
		return nil
	}
	return slices.Clone(e.toolList)
}

// CallTool invokes one declared tool in this generation's VM. Tool-level
// authorization and model visibility remain the host adapter's responsibility;
// this method enforces the declaration and the live session only.
func (e *Extension) CallTool(ctx context.Context, name, args string) (string, error) {
	if e == nil || e.session == nil {
		return "", ErrDenied
	}
	if _, ok := e.tools[name]; !ok {
		return "", ErrDenied
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload := encode(extensionToolPayload{Name: name, Args: args})
	return e.callWithBridge(ctx, "tool", payload, &extensionBridge{ext: e}, "tool:"+name)
}

// CallService invokes one operation declared in the Host specification of a
// provided service. It is a host-only controlled adapter seam, not guest
// authority: the live Run, capability grant and session gate still authorize
// every call, and undeclared services or operations fail closed.
func (e *Extension) CallService(ctx context.Context, service, operation string, input any) (any, error) {
	if e == nil || e.session == nil || e.spec.ProvidesServices == nil {
		return nil, ErrDenied
	}
	declared := false
	for _, provided := range e.spec.ProvidesServices {
		if provided.Name == service && slices.Contains(provided.Operations, operation) {
			declared = true
			break
		}
	}
	if !declared {
		return nil, ErrDenied
	}
	return e.callProvided(ctx, service, operation, input, slices.Contains(e.boundServices, service))
}

// CheckCapability uses the generation's existing grant and expects explicit
// approval before a typed binding performs an operation outside the VM.
func (e *Extension) CheckCapability(ctx context.Context, name, operation string, input any) error {
	if !e.Valid() || !slices.Contains(e.spec.Capabilities, name) {
		return ErrDenied
	}
	ok, err := e.access.Call(ctx, name, operation, input)
	if err != nil {
		return err
	}
	if ok != true || !e.Valid() {
		return ErrDenied
	}
	return nil
}

// BoundTo checks the actual activation, including before publication. It does
// not authorize a call or confer liveness.
func (e *Extension) BoundTo(run *pluginlife.Run) bool {
	return run != nil && e != nil && e.run == run
}

// GrantDone is closed when this generation's capability access is revoked.
func (e *Extension) GrantDone() <-chan struct{} { return e.access.doneChannel() }

func (e *Extension) Close() error {
	if e == nil {
		return nil
	}
	if e.access != nil {
		e.access.Revoke()
	}
	if e.session != nil {
		return e.session.close(nil)
	}
	return nil
}

func extensionCapabilityIdentity(identity ExtensionIdentity) CapabilityIdentity {
	return CapabilityIdentity{
		Instance: identity.Instance, PluginID: identity.PluginID,
		ArtifactID: identity.ArtifactID, ArtifactDigest: identity.ArtifactDigest,
		Generation: identity.Generation,
	}
}

func activateExtension(ctx context.Context, run *pluginlife.Run, cfg ExtensionConfig) error {
	if ctx == nil || run == nil {
		return ErrDenied
	}
	identity := cfg.Identity
	if !validExtensionIdentityPart(identity.PluginID) || run.ID() != identity.PluginID || run.Generation == 0 {
		return ErrDenied
	}
	if identity.Generation != 0 && identity.Generation != run.Generation {
		return ErrDenied
	}
	identity.Generation = run.Generation
	if err := ctx.Err(); err != nil {
		return err
	}
	session, rawDeclaration, err := openExtensionSession(ctx, cfg.Script)
	if err != nil {
		return err
	}
	ext := &Extension{
		identity: identity, spec: cfg.Spec, script: cfg.Script,
		session: session, run: run, tools: make(map[string]core.Tool),
		authorizeCall:  cfg.AuthorizeCall,
		bindDependency: cfg.BindDependency,
		callMarker:     pluginlife.CallPathMarker(extensionCallMarkerSeq.Add(1)),
	}
	session.check = ext.recheck
	if err := run.Own(func() error { return ext.Close() }); err != nil {
		_ = ext.Close()
		return errors.Join(pluginlife.ErrConflict, err)
	}
	parsed, err := parseExtensionDeclaration(rawDeclaration, cfg.Spec)
	if err != nil {
		_ = ext.Close()
		return err
	}
	ext.tools = parsed.tools
	ext.toolList = parsed.toolList
	if parsed.storage != nil {
		// Trusted host bridge: the script only reported a declaration during
		// start (no guest bridge exists there). The host has validated it
		// against its own spec and applies it before any publication.
		service := run.ServiceByName(pluginstorage.ServiceName)
		if !service.Available() {
			_ = ext.Close()
			return ErrDenied
		}
		if _, err := service.CallOperation(ctx, "declare", parsed.storage); err != nil {
			_ = ext.Close()
			return err
		}
	}
	if cfg.Gate != nil && len(cfg.Spec.Capabilities) != 0 {
		// Stage only validates and reserves the grant. The healthy active
		// generation keeps its access until this candidate actually commits.
		access, err := cfg.Gate.Stage(extensionCapabilityIdentity(identity), cfg.GrantedCapabilities)
		if err != nil {
			_ = ext.Close()
			return err
		}
		ext.access = access
	}
	for _, service := range cfg.Spec.ProvidesServices {
		if cfg.BindService != nil {
			bound, err := cfg.BindService(ctx, run, ext, service)
			if err != nil {
				_ = ext.Close()
				return err
			}
			if bound {
				ext.boundServices = append(ext.boundServices, service.Name)
				continue
			}
		}
		serviceName := service.Name
		operations := make(map[string]pluginlife.Handler, len(service.Operations))
		for _, operation := range service.Operations {
			operationName := operation
			operations[operationName] = func(ctx context.Context, input any) (any, error) {
				return ext.callProvided(ctx, serviceName, operationName, input, false)
			}
		}
		if err := run.ProvideService(serviceName, operations); err != nil {
			_ = ext.Close()
			return err
		}
	}
	for _, event := range cfg.Spec.Events {
		listener := ext.eventListener(event)
		if _, err := cfg.Hub.SubscribeRun(run, event.Name, listener, event.Prepend); err != nil {
			_ = ext.Close()
			return err
		}
	}
	var hostCommit func(context.Context, *pluginlife.Run) error
	if cfg.PrepareHost != nil {
		hostCommit, err = cfg.PrepareHost(ctx, run, ext)
		if err != nil {
			_ = ext.Close()
			return err
		}
	}
	if hostCommit != nil || ext.access != nil {
		if err := run.Stage(func(publishCtx context.Context, prior *pluginlife.Run) error {
			if ext.access != nil {
				if err := cfg.Gate.prepareCommit(ext.access); err != nil {
					return err
				}
				// Release the staged reservation on any failure or panic before
				// finishCommit. After a successful finishCommit this is a no-op.
				defer cfg.Gate.abortCommit(ext.access)
			}
			if hostCommit != nil {
				if err := hostCommit(publishCtx, prior); err != nil {
					return err
				}
			}
			if ext.access != nil {
				if err := cfg.Gate.finishCommit(ext.access); err != nil {
					return err
				}
			}
			return nil
		}, nil); err != nil {
			_ = ext.Close()
			return err
		}
	}
	if cfg.OnStart != nil {
		cfg.OnStart(ext)
	}
	return nil
}

type parsedExtension struct {
	tools    map[string]core.Tool
	toolList []core.Tool
	storage  *pluginstorage.DeclareRequest
}

func decodeStorageDeclaration(raw []byte) (*pluginstorage.DeclareRequest, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	var declaration pluginstorage.DeclareRequest
	if err := decoder.Decode(&declaration); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, ErrInvalid
	}
	if err := pluginstorage.ValidateDeclaration(declaration); err != nil {
		return nil, err
	}
	return &declaration, nil
}

func normalizeStorageDeclaration(declaration *pluginstorage.DeclareRequest) (*pluginstorage.DeclareRequest, error) {
	if declaration == nil {
		return nil, nil
	}
	raw, err := json.Marshal(declaration)
	if err != nil {
		return nil, err
	}
	return decodeStorageDeclaration(raw)
}

func parseExtensionDeclaration(raw string, spec ExtensionSpec) (parsedExtension, error) {
	if len(raw) > sessionLimits.result || !utf8.ValidString(raw) {
		return parsedExtension{}, ErrRuntime
	}
	var wire struct {
		Services []struct {
			Name       string   `json:"name"`
			Operations []string `json:"operations"`
		} `json:"services"`
		Requires []struct {
			Name     string `json:"name"`
			Optional bool   `json:"optional"`
		} `json:"requires"`
		Events []struct {
			Name       string `json:"name"`
			Middleware bool   `json:"middleware"`
			Prepend    bool   `json:"prepend"`
		} `json:"events"`
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"tools"`
		Capabilities []string        `json:"capabilities"`
		Storage      json.RawMessage `json:"storage"`
	}
	if jsonv2.Unmarshal([]byte(raw), &wire, jsonv2.RejectUnknownMembers(true)) != nil ||
		wire.Services == nil || wire.Requires == nil || wire.Events == nil ||
		wire.Tools == nil || wire.Capabilities == nil {
		return parsedExtension{}, ErrDenied
	}
	services := make(map[string][]string, len(wire.Services))
	for _, service := range wire.Services {
		if !extensionServiceName.MatchString(service.Name) || len(service.Operations) == 0 {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := services[service.Name]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		seen := make(map[string]struct{}, len(service.Operations))
		for _, operation := range service.Operations {
			if !extensionOperationName.MatchString(operation) {
				return parsedExtension{}, ErrDenied
			}
			if _, duplicate := seen[operation]; duplicate {
				return parsedExtension{}, ErrDenied
			}
			seen[operation] = struct{}{}
		}
		services[service.Name] = service.Operations
	}
	if len(services) != len(spec.ProvidesServices) {
		return parsedExtension{}, ErrDenied
	}
	for _, service := range spec.ProvidesServices {
		declared, ok := services[service.Name]
		if !ok || !slices.Equal(slices.Sorted(slices.Values(declared)), slices.Sorted(slices.Values(service.Operations))) {
			return parsedExtension{}, ErrDenied
		}
	}
	required := make(map[string]struct{})
	optional := make(map[string]struct{})
	for _, require := range wire.Requires {
		if !extensionServiceName.MatchString(require.Name) {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := required[require.Name]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := optional[require.Name]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		if require.Optional {
			optional[require.Name] = struct{}{}
		} else {
			required[require.Name] = struct{}{}
		}
	}
	if len(required) != len(spec.RequiresServices) || len(optional) != len(spec.OptionalServices) {
		return parsedExtension{}, ErrDenied
	}
	for _, name := range spec.RequiresServices {
		if _, ok := required[name]; !ok {
			return parsedExtension{}, ErrDenied
		}
	}
	for _, name := range spec.OptionalServices {
		if _, ok := optional[name]; !ok {
			return parsedExtension{}, ErrDenied
		}
	}
	declaredEvents := make(map[string]ExtensionEventSpec, len(wire.Events))
	for _, event := range wire.Events {
		if !extensionEventName.MatchString(event.Name) || event.Name == "invoke" {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := declaredEvents[event.Name]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		declaredEvents[event.Name] = ExtensionEventSpec{Name: event.Name, Middleware: event.Middleware, Prepend: event.Prepend}
	}
	if len(declaredEvents) != len(spec.Events) {
		return parsedExtension{}, ErrDenied
	}
	for _, event := range spec.Events {
		declared, ok := declaredEvents[event.Name]
		if !ok || declared != event {
			return parsedExtension{}, ErrDenied
		}
	}
	capabilities := make(map[string]struct{}, len(wire.Capabilities))
	for _, capability := range wire.Capabilities {
		if !extensionCapabilityName.MatchString(capability) {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := capabilities[capability]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		capabilities[capability] = struct{}{}
	}
	if len(capabilities) != len(spec.Capabilities) {
		return parsedExtension{}, ErrDenied
	}
	for _, capability := range spec.Capabilities {
		if _, ok := capabilities[capability]; !ok {
			return parsedExtension{}, ErrDenied
		}
	}
	parsed := parsedExtension{tools: make(map[string]core.Tool), toolList: make([]core.Tool, 0, len(wire.Tools))}
	for _, tool := range wire.Tools {
		if !localToolName.MatchString(tool.Name) || tool.Description == "" || len(tool.Parameters) == 0 {
			return parsedExtension{}, ErrDenied
		}
		if _, duplicate := parsed.tools[tool.Name]; duplicate {
			return parsedExtension{}, ErrDenied
		}
		var schema map[string]any
		decoder := json.NewDecoder(bytes.NewReader(tool.Parameters))
		decoder.UseNumber()
		if decoder.Decode(&schema) != nil || schema["type"] != "object" {
			return parsedExtension{}, ErrDenied
		}
		defined := core.Tool{Name: tool.Name, Description: tool.Description, Parameters: schema}
		parsed.tools[tool.Name] = defined
		parsed.toolList = append(parsed.toolList, defined)
	}
	if len(parsed.tools) != len(spec.Tools) {
		return parsedExtension{}, ErrDenied
	}
	for _, name := range spec.Tools {
		if _, ok := parsed.tools[name]; !ok {
			return parsedExtension{}, ErrDenied
		}
	}
	hasStorage := len(wire.Storage) > 0 && string(bytes.TrimSpace(wire.Storage)) != "null"
	if spec.Storage == nil {
		if hasStorage {
			return parsedExtension{}, ErrDenied
		}
	} else {
		if !hasStorage {
			return parsedExtension{}, ErrDenied
		}
		actual, err := decodeStorageDeclaration(wire.Storage)
		if err != nil {
			return parsedExtension{}, ErrDenied
		}
		expected, err := normalizeStorageDeclaration(spec.Storage)
		if err != nil || !reflect.DeepEqual(actual, expected) {
			return parsedExtension{}, ErrDenied
		}
		parsed.storage = actual
	}
	return parsed, nil
}

type extensionServicePayload struct {
	Service   string `json:"service"`
	Operation string `json:"operation"`
	Input     string `json:"input"`
}

type extensionHostCallPayload struct {
	Capability string `json:"capability"`
	Operation  string `json:"operation"`
	Input      string `json:"input"`
}

type extensionToolPayload struct {
	Name string `json:"name"`
	Args string `json:"args"`
}

type extensionEventPayload struct {
	Name    string `json:"name"`
	Event   string `json:"event"`
	Mode    string `json:"mode"`
	CanNext bool   `json:"canNext"`
}

type extensionNextPayload struct {
	Value json.RawMessage `json:"value"`
}

func (e *Extension) callProvided(ctx context.Context, service, operation string, input any, typed bool) (any, error) {
	if e == nil || e.session == nil {
		return nil, ErrDenied
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, ErrInvalid
	}
	payload := encode(extensionServicePayload{Service: service, Operation: operation, Input: string(raw)})
	out, err := e.callWithBridge(ctx, "service", payload, &extensionBridge{ext: e, typed: typed}, "service:"+service)
	if err != nil {
		return nil, err
	}
	if typed {
		return decodeExtensionValue(out, serviceResultLimit)
	}
	return decodeExtensionJSON(out)
}

func (e *Extension) eventListener(event ExtensionEventSpec) events.Handler {
	return func(ctx context.Context, call *events.Call) (any, error) {
		if e == nil || e.session == nil || call == nil {
			return nil, ErrDenied
		}
		var eventValue any
		switch len(call.Args) {
		case 0:
			eventValue = nil
		case 1:
			eventValue = call.Args[0]
		default:
			eventValue = call.Args
		}
		raw, err := json.Marshal(eventValue)
		if err != nil {
			return nil, ErrInvalid
		}
		canNext := event.Middleware && call.Mode == events.ModeWaterfall
		payload := encode(extensionEventPayload{
			Name: event.Name, Event: string(raw), Mode: string(call.Mode), CanNext: canNext,
		})
		bridge := &extensionBridge{ext: e, event: call, allowNext: canNext}
		out, err := e.callWithBridge(ctx, "event", payload, bridge, "event:"+event.Name)
		if err != nil {
			return nil, err
		}
		value, err := decodeExtensionJSON(out)
		if err != nil {
			return nil, err
		}
		return value, nil
	}
}

func (e *Extension) callWithBridge(ctx context.Context, method, payload string, bridge *extensionBridge, operation string) (string, error) {
	if e == nil || e.session == nil || bridge == nil {
		return "", ErrDenied
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limit := maxDispatchPayload
	if bridge.typed {
		limit = serviceInputLimit
	}
	if len(payload) > limit {
		return "", ErrQuota
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if pluginlife.HasCallPathMarker(ctx, e.callMarker) {
		return "", ErrDenied
	}
	if err := e.admit(); err != nil {
		return "", err
	}
	guard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.admit(); err != nil {
			return err
		}
		if e.authorizeCall != nil {
			if err := e.authorizeCall(ctx, operation); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return ErrDenied
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.admit(); err != nil {
			return err
		}
		return nil
	}
	if err := guard(); err != nil {
		return "", err
	}
	callCtx, releaseCall := linkedExtensionContext(pluginlife.WithCallPathMarker(ctx, e.callMarker), e.run.Context())
	defer releaseCall()
	wait := extensionCallWait{runDone: e.run.Context().Done()}
	if e.access != nil {
		wait.retired = e.access.doneChannel()
	}
	bridge.ext = e
	bridge.guard = guard
	if bridge.typed {
		// Only a typed provider may carry its native call state into the
		// dependency binder. Never forward it to the VM or another provider.
		bridge.bindingContext = ctx
	}
	checks := dispatchChecks{
		admit:    func(context.Context) error { return guard() },
		complete: func(context.Context) error { return guard() },
	}
	out, err := e.session.dispatch(callCtx, method, payload, checks, wait, bridge)
	if rejected := bridge.rejection(); rejected != nil {
		if safe, ok := safeBridgeRejection(rejected); ok && (err == nil || errors.Is(err, ErrRuntime)) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", safe
		}
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", ErrRuntime
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	return out, err
}

func linkedExtensionContext(parent, run context.Context) (context.Context, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if run == nil {
		return ctx, cancel
	}
	if run.Err() != nil {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(run, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

type extensionBridge struct {
	typed          bool // host-only provider invocation, never set from guest JSON
	budget         *executionBudget
	bindingContext context.Context
	clients        map[string]ExtensionClient
	ext            *Extension
	event          *events.Call
	allowNext      bool
	guard          func() error

	mu       sync.Mutex
	rejected error
}

func (b *extensionBridge) reject(err error) {
	if err == nil {
		return
	}
	b.mu.Lock()
	if b.rejected == nil {
		b.rejected = err
	}
	b.mu.Unlock()
}

func (b *extensionBridge) rejection() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rejected
}

func (b *extensionBridge) fail(err error) (string, error) {
	b.reject(err)
	return "", err
}

func (b *extensionBridge) serve(ctx context.Context, req request) (string, error) {
	if err := ctx.Err(); err != nil {
		return b.fail(err)
	}
	if b.ext == nil || b.ext.recheck() != nil {
		return b.fail(ErrDenied)
	}
	if b.guard != nil {
		if err := b.guard(); err != nil {
			return b.fail(ErrDenied)
		}
	}
	switch req.Method {
	case "service.call":
		return b.serveService(ctx, req.Payload)
	case "host.call":
		return b.serveHost(ctx, req.ID, req.Payload)
	case "event.next":
		ctx, finish := b.budget.scope(ctx, false)
		defer finish()
		return b.serveNext(ctx, req.Payload)
	default:
		return b.fail(ErrDenied)
	}
}

type extensionServiceCall struct {
	service         pluginlife.Service
	client          ExtensionClient
	large           bool
	name, operation string
	input           any
}

func (b *extensionBridge) serviceCall(payload string) (extensionServiceCall, error) {
	if b.ext == nil || b.ext.run == nil {
		return extensionServiceCall{}, ErrDenied
	}
	limit := maxText
	if b.ext.bindDependency != nil {
		limit = serviceInputLimit
	}
	var request extensionServicePayload
	if !decodeBounded(payload, &request, limit) ||
		!extensionServiceName.MatchString(request.Service) ||
		!extensionOperationName.MatchString(request.Operation) {
		return extensionServiceCall{}, ErrInvalid
	}
	if request.Service == pluginstorage.ServiceName && request.Operation == "declare" {
		// Migrations are only applied by the trusted host activation path,
		// never through a guest service call or tool input.
		return extensionServiceCall{}, ErrDenied
	}
	declared := slices.Contains(b.ext.spec.RequiresServices, request.Service) ||
		slices.Contains(b.ext.spec.OptionalServices, request.Service)
	if !declared {
		return extensionServiceCall{}, ErrDenied
	}
	service := b.ext.run.ServiceByName(request.Service)
	if !service.Available() {
		return extensionServiceCall{}, ErrDenied
	}
	call := extensionServiceCall{service: service, name: request.Service, operation: request.Operation}
	if bind := b.ext.bindDependency; bind != nil {
		client, ok := b.clients[call.name]
		if !ok {
			ctx := b.bindingContext
			if ctx == nil {
				ctx = context.Background()
			}
			var err error
			client, err = bind(ctx, b.ext.run, call.name)
			if err != nil {
				return extensionServiceCall{}, ErrDenied
			}
			if b.clients == nil {
				b.clients = make(map[string]ExtensionClient)
			}
			b.clients[call.name] = client
		}
		call.client = client
		call.large = client != nil && client.AllowsLargePayload(call.operation)
	}
	if !call.large {
		limit = maxText
	}
	if len(payload) > limit {
		return extensionServiceCall{}, ErrQuota
	}
	input, err := decodeExtensionValue(request.Input, limit)
	if err != nil {
		return extensionServiceCall{}, ErrInvalid
	}
	call.input = input
	return call, nil
}

func extensionByteOperation(service, operation string) (upload, ok bool) {
	switch service + "\x00" + operation {
	case "files\x00write", "assets\x00put":
		return true, true
	case "files\x00read", "assets\x00get":
		return false, true
	default:
		return false, false
	}
}

func (b *extensionBridge) serveService(ctx context.Context, payload string) (string, error) {
	call, err := b.serviceCall(payload)
	if err != nil {
		return b.fail(err)
	}
	invoke := call.service.CallOperation
	if call.client != nil {
		invoke = call.client.Call
	}
	value, err := func() (any, error) {
		wait := call.client != nil && call.client.WaitsForProvider(call.operation)
		live, finish := b.budget.scope(ctx, wait)
		defer finish()
		return invoke(live, call.operation, call.input)
	}()
	if err != nil {
		return b.fail(extensionServiceError(err))
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return b.fail(ErrRuntime)
	}
	limit := sessionLimits.result
	if call.large {
		limit = serviceResultLimit
	}
	if len(raw) > limit {
		return b.fail(ErrQuota)
	}
	return string(raw), nil
}

// serveBytes is the narrow call-scoped byte transfer for the public files and
// assets operations. The caller supplies the typed array in the same bridge
// call; no handle, buffer or callback survives the call. Transfers are bounded
// by the existing VM allocation budget and call deadline, with pre-conversion
// size checks so a host Base64 conversion cannot run past that budget.
func (b *extensionBridge) serveBytes(ctx context.Context, req request, data []byte, hasData bool) (out []byte, binary, handled bool, err error) {
	upload := false
	switch req.Method {
	case extensionPutBytesMethod:
		upload = true
	case extensionGetBytesMethod:
		binary = true
	default:
		return nil, false, false, nil
	}
	fail := func(err error) ([]byte, bool, bool, error) {
		b.reject(err)
		return nil, binary, true, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if b.ext == nil || b.ext.recheck() != nil {
		return fail(ErrDenied)
	}
	if b.guard != nil {
		if err := b.guard(); err != nil {
			return fail(ErrDenied)
		}
	}
	ctx, finish := b.budget.scope(ctx, false)
	defer finish()
	if upload != hasData {
		return fail(ErrInvalid)
	}
	call, err := b.serviceCall(req.Payload)
	if err != nil {
		return fail(err)
	}
	isUpload, ok := extensionByteOperation(call.name, call.operation)
	if !ok || isUpload != upload {
		return fail(ErrDenied)
	}
	if upload {
		if len(data) > jsBudget {
			return fail(ErrQuota)
		}
		record, ok := call.input.(map[string]any)
		if !ok {
			return fail(ErrInvalid)
		}
		if _, exists := record["dataBase64"]; exists {
			return fail(ErrInvalid)
		}
		record["dataBase64"] = base64.StdEncoding.EncodeToString(data)
		value, err := call.service.CallOperation(ctx, call.operation, record)
		if err != nil {
			return fail(extensionServiceError(err))
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return fail(ErrRuntime)
		}
		if len(raw) > sessionLimits.result {
			return fail(ErrQuota)
		}
		return raw, false, true, nil
	}
	value, err := call.service.CallOperation(ctx, call.operation, call.input)
	if err != nil {
		return fail(extensionServiceError(err))
	}
	encoded, ok := value.(string)
	if !ok {
		return fail(ErrInvalid)
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(jsBudget) {
		return fail(ErrQuota)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return fail(ErrInvalid)
	}
	if len(decoded) > jsBudget {
		return fail(ErrQuota)
	}
	return decoded, true, true, nil
}

func (b *extensionBridge) serveHost(ctx context.Context, requestID, payload string) (string, error) {
	if b.ext == nil || b.ext.access == nil {
		return b.fail(ErrDenied)
	}
	var request extensionHostCallPayload
	if !decodeBounded(payload, &request, maxText) ||
		!extensionCapabilityName.MatchString(request.Capability) ||
		!extensionOperationName.MatchString(request.Operation) ||
		len(request.Input) > maxText || !json.Valid([]byte(request.Input)) {
		return b.fail(ErrInvalid)
	}
	if !slices.Contains(b.ext.spec.Capabilities, request.Capability) {
		return b.fail(ErrDenied)
	}
	bound := fmt.Sprintf("ext:%s:%d:%s", b.ext.identity.PluginID, b.ext.identity.Generation, requestID)
	wait := b.typed && request.Capability == "network.http" &&
		(request.Operation == "request" || request.Operation == "open" || request.Operation == "read")
	live, finish := b.budget.scope(ctx, wait)
	defer finish()
	output, err := b.ext.access.CallRaw(
		WithCapabilityRequestID(live, bound), request.Capability, request.Operation, request.Input,
	)
	if err != nil {
		return b.fail(extensionBridgeError(err))
	}
	return output, nil
}

func (b *extensionBridge) serveNext(ctx context.Context, payload string) (string, error) {
	if b.event == nil || !b.allowNext || b.event.Mode != events.ModeWaterfall {
		return b.fail(ErrDenied)
	}
	var request extensionNextPayload
	if !decodeBounded(payload, &request, maxText) || len(request.Value) == 0 ||
		len(request.Value) > maxText || !json.Valid(request.Value) {
		return b.fail(ErrInvalid)
	}
	value, err := decodeExtensionJSON(string(request.Value))
	if err != nil {
		return b.fail(ErrInvalid)
	}
	result, err := b.event.Next(ctx, value)
	if err != nil {
		return b.fail(extensionNextError(ctx, err))
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return b.fail(ErrRuntime)
	}
	if len(raw) > sessionLimits.result {
		return b.fail(ErrQuota)
	}
	return string(raw), nil
}

func extensionServiceError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrQuota):
		return ErrQuota
	case errors.Is(err, ErrInvalid):
		return ErrInvalid
	case errors.Is(err, pluginlife.ErrRetired), errors.Is(err, pluginlife.ErrConflict), errors.Is(err, ErrDenied):
		return ErrDenied
	case errors.Is(err, pluginlife.ErrOperation):
		return ErrInvalid
	default:
		return ErrRuntime
	}
}

func extensionNextError(ctx context.Context, err error) error {
	switch {
	case ctx != nil && ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, events.ErrPayload):
		return ErrInvalid
	case errors.Is(err, events.ErrNextRepeated), errors.Is(err, events.ErrNextUnavailable), errors.Is(err, events.ErrDispatchDone):
		return ErrDenied
	default:
		return ErrRuntime
	}
}

func extensionBridgeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrDenied):
		return ErrDenied
	case errors.Is(err, ErrQuota):
		return ErrQuota
	case errors.Is(err, ErrInvalid):
		return ErrInvalid
	default:
		return ErrRuntime
	}
}

func decodeExtensionJSON(raw string) (any, error) {
	return decodeExtensionValue(raw, maxDispatchPayload)
}

func decodeExtensionValue(raw string, limit int) (any, error) {
	if len(raw) > limit || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) {
		return nil, ErrInvalid
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return nil, ErrInvalid
	}
	return value, nil
}

// extensionSession owns one serialized MoeJS VM for the experimental adapter.
// It reuses the existing vm, resource monitor, wire types and dispatch limits,
// but keeps its own declaration and method surface separate from P7/P6.
type extensionSession struct {
	*resourceMonitor
	vm      *vm // guarded by gate
	gate    chan struct{}
	stopped chan struct{}
	next    uint64 // guarded by gate
	limits  dispatchLimits
	// check verifies the owning generation is still valid before entering the
	// VM, after waiting for the gate, and before accepting a result.
	check func() error

	mu       sync.Mutex
	cancel   context.CancelFunc
	once     sync.Once
	closeErr error
}

// extensionCallWait carries lifecycle signals that must wake a call queued on
// the session gate without relying on asynchronous derived contexts.
type extensionCallWait struct {
	retired <-chan struct{}
	runDone <-chan struct{}
}

func openExtensionSession(ctx context.Context, script ControlledScript) (*extensionSession, string, error) {
	if !script.valid() {
		return nil, "", ErrDenied
	}
	value, err := newVM(ctx, script.source+extensionDispatchGlobal)
	if err != nil {
		return nil, "", err
	}
	session := &extensionSession{
		resourceMonitor: value.resourceMonitor, vm: value,
		gate: make(chan struct{}, 1), stopped: make(chan struct{}),
		limits: sessionLimits,
	}
	out, err := session.dispatch(ctx, "start", "", dispatchChecks{}, extensionCallWait{}, nil)
	if err != nil {
		_ = session.close(nil)
		return nil, "", err
	}
	return session, out, nil
}

func (s *extensionSession) dispatch(parent context.Context, method, payload string, checks dispatchChecks, wait extensionCallWait, bridge *extensionBridge) (string, error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return "", err
	}
	// Guest code and bridge handlers must never observe private host context
	// values. Cancellation and deadline still propagate.
	base, releaseBase := detachedCallContext(parent)
	defer releaseBase()
	// The detached context links cancellation asynchronously; check the
	// original parent synchronously at every admission point so a callback
	// that cancels and returns cannot still enter the VM or commit a result.
	interrupted := func() error {
		if err := parent.Err(); err != nil {
			return err
		}
		if wait.retired != nil {
			select {
			case <-wait.retired:
				return ErrDenied
			default:
			}
		}
		if wait.runDone != nil {
			select {
			case <-wait.runDone:
				return ErrDenied
			default:
			}
		}
		return nil
	}
	if err := interrupted(); err != nil {
		return "", err
	}
	if err := base.Err(); err != nil {
		return "", err
	}
	shouldCheck := method != "start" && method != "stop"
	if shouldCheck && s.check != nil {
		if err := s.check(); err != nil {
			return "", err
		}
	}
	select {
	case <-parent.Done():
		return "", parent.Err()
	case <-wait.retired:
		return "", ErrDenied
	case <-wait.runDone:
		return "", ErrDenied
	case <-base.Done():
		return "", base.Err()
	case <-s.stopped:
		return "", ErrDenied
	case s.gate <- struct{}{}:
	}
	defer func() { <-s.gate }()
	if err := interrupted(); err != nil {
		return "", err
	}
	if shouldCheck && s.check != nil {
		if err := s.check(); err != nil {
			return "", err
		}
	}
	if err := interrupted(); err != nil {
		return "", err
	}
	s.mu.Lock()
	select {
	case <-s.stopped:
		s.mu.Unlock()
		return "", ErrDenied
	default:
	}
	ctx, cancel := context.WithCancel(base)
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
	if err := interrupted(); err != nil {
		return "", err
	}
	if shouldCheck && s.check != nil {
		if err := s.check(); err != nil {
			return "", err
		}
	}
	if err := interrupted(); err != nil {
		return "", err
	}
	id := "start"
	if method != "start" {
		s.next++
		id = strconv.FormatUint(s.next, 10)
	}
	out, err := bridge.dispatch(ctx, s.vm, request{1, id, method, payload}, s.limits)
	if shouldCheck && s.check != nil {
		if checkErr := s.check(); checkErr != nil {
			return "", checkErr
		}
	}
	if err := interrupted(); err != nil {
		return "", err
	}
	if checks.fault != nil && ctx.Err() == nil && (errors.Is(err, ErrRuntime) || errors.Is(err, context.DeadlineExceeded)) {
		checks.fault(err)
	}
	if err == nil && checks.complete != nil {
		if err := checks.complete(ctx); err != nil {
			return "", err
		}
	}
	if err := interrupted(); err != nil {
		return "", err
	}
	return out, err
}

// interrupt cancels the in-flight call, if any, without closing the session.
// It is safe while dispatch holds the gate: close releases s.mu before it waits
// for the gate, so interrupt never blocks on gate ownership.
func (s *extensionSession) interrupt() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
}

func (s *extensionSession) close(retire func()) error {
	if s == nil {
		return nil
	}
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
		if s.vm != nil {
			data, err := s.vm.call(context.Background(), request{1, "stop", "stop", ""}, nil)
			s.vm = nil
			if err != nil {
				s.closeErr = err
			} else if data != "disposed" {
				s.closeErr = ErrRuntime
			}
		}
	})
	return s.closeErr
}
