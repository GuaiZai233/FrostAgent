//go:build plugins

package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

var (
	ErrCommand  = errors.New("invalid plugin operation or missing confirmation")
	ErrConflict = errors.New("plugin revision changed; refresh before confirming")
)

type Access struct {
	Grants      []string `json:"grants"`
	Sessions    []string `json:"sessions"`
	AllSessions bool     `json:"allSessions"`
}

func (a Access) valid(pkg Verified) bool {
	permissions := pkg.Permissions()
	if len(a.Sessions) > 128 || len(a.Grants) > len(permissions) {
		return false
	}
	if len(a.Grants) == 0 {
		return !a.AllSessions && len(a.Sessions) == 0
	}
	if pkg.ID() == Sticker && (!a.AllSessions || len(a.Grants) != len(permissions)) {
		return false
	}
	if a.AllSessions != (len(a.Sessions) == 0) {
		return false
	}
	for i, name := range a.Grants {
		if !slices.Contains(permissions, name) || slices.Contains(a.Grants[:i], name) {
			return false
		}
	}
	for i, s := range a.Sessions {
		if s == "" || len(s) > 256 || strings.TrimSpace(s) != s || strings.IndexFunc(s, unicode.IsControl) >= 0 || slices.Contains(a.Sessions[:i], s) {
			return false
		}
	}
	return true
}

type Command struct {
	Action   string `json:"action"`
	Version  string `json:"version"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Artifact string `json:"artifact"`
	Confirm  bool   `json:"confirm"`
	// DeleteData opts a single uninstall into explicit purge; omitted/false
	// keeps business data by default.
	DeleteData bool `json:"deleteData,omitempty"`
	Access
}

// The package, its approval, and the demo's business data share one CAS.
// Changes to business data advance the SQL revision but not the approval ID.
type record struct {
	StickerMode    string `json:"stickerMode,omitempty"`
	Revision       string `json:"revision"`
	Artifact       string `json:"artifact"`
	ApprovedDigest string `json:"approvedDigest"`
	Enabled        bool   `json:"enabled"`
	// EnabledIntent records a restored desire to enable a community plugin.
	// It never authorizes execution; a fresh grant plus explicit enable is
	// required after offline restore.
	EnabledIntent bool `json:"enabledIntent,omitempty"`
	// RequiresReauthorization marks restored records until a fresh grant and
	// explicit enable clear it.
	RequiresReauthorization bool `json:"requiresReauthorization,omitempty"`
	Access
	Count   uint64   `json:"count"`
	Audit   []string `json:"audit"`
	Reserve string   `json:"revocationReserve"`
}

type Status struct {
	StickerMode    string   `json:"stickerMode,omitempty"`
	ID             string   `json:"id"`
	Source         string   `json:"source"`
	Version        string   `json:"version"`
	Permissions    []string `json:"permissions"`
	Installed      bool     `json:"installed"`
	Enabled        bool     `json:"enabled"`
	Active         bool     `json:"active"`
	RequiresRebind bool     `json:"requiresRebind"`
	Revision       string   `json:"revision"`
	EnabledIntent  bool     `json:"enabledIntent,omitempty"`
	// RequiresReauthorization flags a restored community installation whose
	// grants were revoked and which cannot execute before explicit approval.
	RequiresReauthorization bool `json:"requiresReauthorization,omitempty"`
	Access
	Count uint64   `json:"count"`
	Audit []string `json:"audit"`
	Error string   `json:"error,omitempty"`
}

// Entry is a detached snapshot. A live VM owns its own copy and serializes
// increments. Administrative writes are serialized by the instance manager.
type Entry struct {
	id       string
	previous *storage.ModulePayloadRevision
	data     record
	pkg      Verified
	problem  error
}

func Read(ctx context.Context, db *storage.DB, instance string) ([]Entry, error) {
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		return nil, err
	}
	entries := []Entry{{id: Bundled}, {id: Local}, {id: Sticker, data: record{StickerMode: GoMode}}}
	for i := range entries {
		e := &entries[i]
		e.data.Revision = "new"
		for _, p := range rows {
			if p.ModuleID != moduleID || p.RecordID != e.id {
				continue
			}
			rev := p.Revision()
			e.previous = &rev
			var data record
			if p.FormatVersion != 1 || json.Unmarshal(p.Data, &data, json.RejectUnknownMembers(true)) != nil || data.Revision == "" {
				e.problem = ErrRecord
				break
			}
			if e.id == Sticker {
				if data.StickerMode != PluginMode && data.StickerMode != GoMode || (data.Enabled && data.StickerMode != PluginMode) {
					e.problem = ErrRecord
					break
				}
			} else if data.StickerMode != "" {
				e.problem = ErrRecord
				break
			}
			e.data = data
			if p.RequiresRebind {
				// An archive cannot convey authority, even if its own payload
				// claims to be a valid, enabled installation.
				e.data = record{Revision: "restore-" + p.SHA256, Count: data.Count, Audit: data.Audit}
				if e.id == Sticker {
					// Never let an imported record implicitly reactivate the legacy provider.
					e.data.StickerMode = PluginMode
				}
				break
			}
			if data.Artifact != "" {
				e.pkg, e.problem = Verify(e.id, data.Artifact)
				if e.problem != nil {
					break
				}
			}
			if !data.Access.valid(e.pkg) || (len(data.Grants) > 0 && data.ApprovedDigest != storage.ModulePayloadDigest([]byte(data.Artifact))) || (data.Enabled && !e.approved()) {
				e.problem = ErrRecord
			}
			break
		}
	}
	return entries, nil
}

func (e Entry) Status() Status {
	d := e.data
	s := Status{ID: e.id, Source: "local", Version: e.pkg.Version(), Installed: d.Artifact != "", Enabled: d.Enabled, Revision: d.Revision,
		RequiresRebind: e.previous != nil && e.previous.RequiresRebind, EnabledIntent: d.EnabledIntent,
		Count: d.Count, Audit: append([]string{}, d.Audit...),
		Permissions: e.pkg.Permissions(), Access: Access{Grants: append([]string{}, d.Grants...), Sessions: append([]string{}, d.Sessions...), AllSessions: d.AllSessions}}
	if s.Permissions == nil {
		s.Permissions = []string{}
	}
	s.RequiresReauthorization = d.RequiresReauthorization && s.Installed && !s.Enabled && !s.RequiresRebind
	if e.id == Sticker {
		s.StickerMode = d.StickerMode
		if e.problem == ErrRecord {
			s.StickerMode = PluginMode
		}
	}
	if e.id == Bundled || e.id == Sticker {
		s.Source = "bundled"
	}
	if e.problem != nil {
		s.Error = e.problem.Error()
	}
	return s
}

func (e Entry) approved() bool {
	return e.pkg.ID() != "" && e.pkg.MatchesPermissions(e.data.Grants)
}

// Activation is intentionally unavailable for unbound or partially granted
// entries. Reverify the original bytes, never an unpacked directory or cache.
func (e Entry) Activation() (Verified, error) {
	if e.problem != nil || !e.data.Enabled || !e.approved() || (e.previous != nil && e.previous.RequiresRebind) {
		return Verified{}, ErrCommand
	}
	return Verify(e.id, e.data.Artifact)
}

// SameApproval compares the immutable activation, not the SQL CAS revision:
// successful counter commits advance that revision without changing authority.
func (e Entry) SameApproval(other Entry) bool {
	a, b := e.data, other.data
	return e.problem == nil && other.problem == nil && e.id == other.id && a.Enabled && b.Enabled &&
		a.Revision == b.Revision && a.Artifact == b.Artifact && a.ApprovedDigest == b.ApprovedDigest &&
		a.StickerMode == b.StickerMode && a.AllSessions == b.AllSessions &&
		slices.Equal(a.Grants, b.Grants) && slices.Equal(a.Sessions, b.Sessions)
}

func (e Entry) Allows(session string) bool {
	return session != "" && e.problem == nil && e.data.Enabled && e.approved() && (e.data.AllSessions || slices.Contains(e.data.Sessions, session))
}

func (e *Entry) audit(action string) {
	e.data.Audit = append(e.data.Audit, time.Now().UTC().Format(time.RFC3339Nano)+" "+action)
}

// Change validates before retiring any running generation. Every installation
// or replacement starts disabled and without a grant, even for the same ID.
func (e Entry) Change(cmd Command) (Entry, error) {
	if cmd.ID != e.id || e.problem == ErrRecord {
		return Entry{}, ErrRecord
	}
	if cmd.Revision != e.data.Revision {
		return Entry{}, ErrConflict
	}
	if cmd.Version != "" && (e.id != Sticker || (cmd.Action != "install" && cmd.Action != "upgrade")) {
		return Entry{}, ErrCommand
	}
	if cmd.Action != "install" && cmd.Action != "upgrade" && cmd.Artifact != "" {
		return Entry{}, ErrCommand
	}
	if cmd.Action != "grant" && (cmd.Grants != nil || cmd.Sessions != nil || cmd.AllSessions) {
		return Entry{}, ErrCommand
	}
	if cmd.DeleteData && cmd.Action != "uninstall" {
		return Entry{}, ErrCommand
	}
	installed := e.data.Artifact != ""
	e.data.Audit = slices.Clone(e.data.Audit)
	detail := cmd.Action
	switch cmd.Action {
	case "install", "upgrade":
		if installed != (cmd.Action == "upgrade") {
			return Entry{}, ErrCommand
		}
		raw := cmd.Artifact
		if e.id == Bundled {
			if raw != "" || installed {
				return Entry{}, ErrCommand
			}
			raw = bundled
		}
		if e.id == Sticker {
			if raw != "" || (installed && cmd.Version == e.pkg.Version()) {
				return Entry{}, ErrCommand
			}
			switch cmd.Version {
			case "1.0.0":
				raw = stickerDefault
			case "1.1.0":
				raw = stickerAlternative
			default:
				return Entry{}, ErrCommand
			}
		}
		pkg, err := Verify(e.id, raw)
		if err != nil {
			return Entry{}, err
		}
		if (e.id == Sticker && pkg.Version() != cmd.Version) || (e.id != Sticker && installed && !pkg.NewerThan(e.pkg.Version())) {
			return Entry{}, ErrCommand
		}
		e.data = record{StickerMode: e.data.StickerMode, Artifact: raw, Count: e.data.Count, Audit: e.data.Audit,
			EnabledIntent: e.data.EnabledIntent, RequiresReauthorization: e.data.RequiresReauthorization}
		e.pkg = pkg
		detail += " " + pkg.Version()
	case "grant":
		if !installed || e.problem != nil || !cmd.Confirm || cmd.Grants == nil || cmd.Sessions == nil || !cmd.Access.valid(e.pkg) {
			return Entry{}, ErrCommand
		}
		e.data.Enabled = false
		e.data.EnabledIntent = false
		e.data.RequiresReauthorization = false
		e.data.Access = Access{Sessions: slices.Clone(cmd.Sessions), AllSessions: cmd.AllSessions}
		// Preserve the declaration order for exact comparison with the manifest.
		for _, name := range e.pkg.Permissions() {
			if slices.Contains(cmd.Grants, name) {
				e.data.Grants = append(e.data.Grants, name)
			}
		}
		e.data.ApprovedDigest = storage.ModulePayloadDigest([]byte(e.data.Artifact))
		detail += " " + strings.Join(e.data.Grants, ",") + " all=" + strconv.FormatBool(cmd.AllSessions) + " sessions=" + strconv.Itoa(len(cmd.Sessions))
	case "enable":
		if e.problem != nil || !e.approved() || e.data.Enabled {
			return Entry{}, ErrCommand
		}
		if e.id == Sticker {
			if !cmd.Confirm {
				return Entry{}, ErrCommand
			}
			e.data.StickerMode = PluginMode
		}
		e.data.Enabled = true
		e.data.EnabledIntent = false
		e.data.RequiresReauthorization = false
	case "rollback":
		if e.id != Sticker || e.data.StickerMode != PluginMode || !cmd.Confirm {
			return Entry{}, ErrCommand
		}
		e.data.StickerMode = GoMode
		e.data.Enabled = false
		e.data.Access = Access{}
		e.data.ApprovedDigest = ""
	case "disable":
		if !installed {
			return Entry{}, ErrCommand
		}
		e.data.Enabled = false
	case "uninstall":
		if !installed {
			return Entry{}, ErrCommand
		}
		e.data = record{StickerMode: e.data.StickerMode, Count: e.data.Count, Audit: e.data.Audit, EnabledIntent: e.data.EnabledIntent, RequiresReauthorization: e.data.RequiresReauthorization}
		e.pkg = Verified{}
	case "purge":
		if e.id == Sticker || installed || !cmd.Confirm {
			return Entry{}, ErrCommand
		}
		e.data.Count = 0
	default:
		return Entry{}, ErrCommand
	}
	e.data.Revision = uuid.NewString()
	e.audit(detail)
	return e, nil
}

func (e *Entry) Save(ctx context.Context, db *storage.DB, instance string) error {
	// Reserve actual bytes, not only a per-record soft limit: unrelated
	// modules may fill the aggregate instance quota after activation. Each
	// step releases more than its bounded audit line without truncating one.
	reserve := 0
	if e.data.StickerMode == PluginMode {
		reserve += 256 // explicit rollback remains possible after uninstall
	}
	if e.data.Enabled {
		reserve += 256
	}
	if len(e.data.Grants) > 0 {
		reserve += 256
	}
	e.data.Reserve = strings.Repeat(" ", reserve)
	raw, err := json.Marshal(e.data)
	if err != nil {
		return err
	}
	p := storage.ModulePayload{ModuleID: moduleID, RecordID: e.id, FormatVersion: 1, Data: raw, SHA256: storage.ModulePayloadDigest(raw)}
	p.RequiresRebind = e.previous != nil && e.previous.RequiresRebind
	if err := db.SaveModulePayload(ctx, instance, p, e.previous); err != nil {
		return err
	}
	if p.RequiresRebind && (e.data.Artifact != "" || e.data.StickerMode == GoMode) {
		// Only a verified disabled installation or explicit Go rollback can rebind.
		// A failed second CAS leaves an inert record and never imports grants.
		if err := db.RebindModulePayload(ctx, instance, moduleID, e.id, p.Revision()); err != nil {
			return err
		}
		p.RequiresRebind = false
	}
	rev := p.Revision()
	e.previous = &rev
	return nil
}

func (e *Entry) Increment(ctx context.Context, db *storage.DB, instance, session string) (string, error) {
	if !e.Allows(session) || !slices.Contains(e.data.Grants, Count) || e.data.Count >= 1<<53-1 {
		return "", ErrCommand
	}
	next := *e
	next.data.Count++
	next.audit(Count)
	if err := next.Save(ctx, db, instance); err != nil {
		return "", err
	}
	*e = next
	return strconv.FormatUint(next.data.Count, 10), nil
}
