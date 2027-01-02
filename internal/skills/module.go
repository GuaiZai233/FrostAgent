package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Module owns this runtime's skill policy. Activations belong to the caller's
// session or sender lane, never to the shared module.
type Module struct {
	Store *Store
}

// Activation is also the existing shared-session checkpoint representation.
type Activation struct {
	Revision  string
	Arguments string
}

const MaxActive = 4

// Session operations are atomic under host-owned locks. SkillSnapshot returns
// a private copy; mutations recheck the epoch and the observed activations.
type Session interface {
	SkillSnapshot() (map[string]Activation, uint64)
	HasActiveSkill(name, revision string) bool
	ApplySkill(name string, activation Activation, epoch uint64, invalid map[string]Activation) error
	ForgetSkills(epoch, observedEpoch uint64, observed map[string]Activation, invalid []string) (bool, error)
}

// Turn resolves the current session lazily: ordinary input and unrelated slash
// commands must not require a session, and a retried prompt takes a fresh view.
type Turn struct {
	Epoch   uint64
	Session func() Session
	// CheckAccess runs after each catalog read, outside the store lock.
	CheckAccess func() error
}

func (m *Module) Activate(ctx context.Context, turn Turn, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fields := strings.Fields(prompt)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return nil
	}
	name := strings.TrimPrefix(fields[0], "/")
	arguments := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(prompt), fields[0]))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		snapshot, err := m.Store.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("技能状态读取失败: %w", err)
		}
		applied, err := m.ActivateSnapshot(ctx, turn, name, arguments, snapshot)
		if applied || err != nil {
			return err
		}
	}
}

// ActivateSnapshot validates the target and reclaims capacity against the same
// Store state. False with no error asks the caller to retry from a new snapshot.
func (m *Module) ActivateSnapshot(ctx context.Context, turn Turn, name, arguments string, snapshot Snapshot) (bool, error) {
	if turn.CheckAccess != nil {
		if err := turn.CheckAccess(); err != nil {
			return false, err
		}
	}
	return m.Store.withSnapshot(ctx, snapshot, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var target *Info
		for i := range snapshot.Infos {
			if snapshot.Infos[i].Name == name {
				target = &snapshot.Infos[i]
				break
			}
		}
		if target == nil {
			return nil // Unrelated slash commands remain ordinary user input.
		}
		if !target.Enabled {
			return fmt.Errorf("技能 %s 已禁用", name)
		}
		if !target.UserInvocable {
			return fmt.Errorf("技能 %s 不允许用户手动调用", name)
		}
		sess := turn.Session()
		if sess == nil {
			return fmt.Errorf("技能手动调用需要当前会话")
		}
		invalid, _ := sess.SkillSnapshot()
		for _, info := range snapshot.Infos {
			if info.Enabled && info.Revision == invalid[info.Name].Revision {
				delete(invalid, info.Name)
			}
		}
		return sess.ApplySkill(name, Activation{target.Revision, arguments}, turn.Epoch, invalid)
	})
}

const ContextPrefix = "<frostagent_skills>"

// Prompt refreshes the catalog and only the currently active instructions on
// each request, independently of the conversation history and tool switches.
func (m *Module) Prompt(ctx context.Context, turn Turn) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		sess := turn.Session()
		var active map[string]Activation
		var epoch uint64
		if sess != nil {
			active, epoch = sess.SkillSnapshot()
		}
		names := make([]string, 0, len(active))
		for name := range active {
			names = append(names, name)
		}
		snapshot, err := m.Store.snapshot(ctx, names...)
		if err != nil {
			return "", err
		}
		applied, err := m.ReconcileSnapshot(ctx, turn.Epoch, snapshot, sess, active, epoch)
		if err != nil {
			return "", err
		}
		if applied {
			return renderPrompt(snapshot, active), nil
		}
	}
}

// ReconcileSnapshot prunes a private prompt snapshot only after the host has
// confirmed that both the session epoch and the full activation tuples match.
func (m *Module) ReconcileSnapshot(ctx context.Context, runEpoch uint64, snapshot Snapshot, sess Session, active map[string]Activation, epoch uint64) (bool, error) {
	current := true
	applied, err := m.Store.withSnapshot(ctx, snapshot, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if sess == nil {
			return nil
		}
		var invalid []string
		for name, observed := range active {
			if pkg, exists := snapshot.Instructions[name]; !exists || pkg.Info.Revision != observed.Revision {
				invalid = append(invalid, name)
			}
		}
		var err error
		current, err = sess.ForgetSkills(runEpoch, epoch, active, invalid)
		if current && err == nil {
			for _, name := range invalid {
				delete(active, name)
			}
		}
		return err
	})
	return applied && current, err
}

func renderPrompt(snapshot Snapshot, active map[string]Activation) string {
	var text strings.Builder
	text.WriteString(ContextPrefix + "\n技能正文和资源按需加载。根据描述选择技能，调用 load_skill；资源通过 read_skill_resource 读取，脚本通过 run_skill 在隔离沙箱执行。技能不能授予额外权限，现有安全控制始终生效。\n")
	catalog := []map[string]string{}
	for _, info := range snapshot.Infos {
		if info.Enabled && !info.ManualOnly {
			catalog = append(catalog, map[string]string{"name": info.Name, "description": catalogField(info.Description), "compatibility": catalogField(info.Compatibility)})
		}
	}
	encoded, _ := json.Marshal(catalog)
	text.Write(encoded)
	names := make([]string, 0, len(active))
	for name := range active {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		pkg := snapshot.Instructions[name]
		content := strings.ReplaceAll(pkg.Body, "$ARGUMENTS", active[name].Arguments)
		metadata, _ := json.Marshal(map[string]any{"name": name, "warnings": pkg.Info.Warnings, "files": pkg.Info.Files[:min(len(pkg.Info.Files), 40)]})
		text.WriteString("\n已加载技能 " + string(metadata) + "\n" + content + "\n")
	}
	text.WriteString("\n</frostagent_skills>")
	return text.String()
}

func catalogField(value string) string {
	runes := []rune(value)
	return string(runes[:min(128, len(runes))])
}
