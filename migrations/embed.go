// Package migrations loads the released YAML schema migration guides.
package migrations

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed *.yaml
var FS embed.FS

type Manifest struct {
	Version                int    `yaml:"version"`
	FromVersion            int    `yaml:"from_version"`
	ID                     string `yaml:"id"`
	Summary                string `yaml:"summary"`
	RequiresConfirmation   bool   `yaml:"-"`
	PreservesCompatibility bool   `yaml:"-"`
	Reversible             bool   `yaml:"-"`
	Steps                  []Step `yaml:"steps"`
	Checksum               string `yaml:"-"`
}

type Step struct {
	Type           string   `yaml:"type"`
	Description    string   `yaml:"description"`
	Scope          string   `yaml:"scope"`
	From           string   `yaml:"from"`
	AlsoFrom       string   `yaml:"also_from"`
	To             string   `yaml:"to"`
	OnConflict     string   `yaml:"on_conflict"`
	Key            string   `yaml:"key"`
	Value          *string  `yaml:"value"`
	Statements     []string `yaml:"statements"`
	SQLite         []string `yaml:"sqlite"`
	Postgres       []string `yaml:"postgres"`
	DownStatements []string `yaml:"down_statements"`
	DownSQLite     []string `yaml:"down_sqlite"`
	DownPostgres   []string `yaml:"down_postgres"`
	Hook           string   `yaml:"hook"`
}

func (s *Step) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: migration step must be a mapping", node.Line)
	}
	type fields Step
	var decoded fields
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	var stepFields []string
	switch decoded.Type {
	case "rename_setting":
		stepFields = []string{"scope", "from", "also_from", "to", "on_conflict"}
	case "delete_setting":
		stepFields = []string{"scope", "key"}
	case "set_setting_default":
		stepFields = []string{"scope", "key", "value"}
	case "sql":
		stepFields = []string{"statements", "sqlite", "postgres", "down_statements", "down_sqlite", "down_postgres"}
	case "hook":
		stepFields = []string{"hook"}
	default:
		return fmt.Errorf("line %d: unknown step type %q", node.Line, decoded.Type)
	}
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Value != "type" && key.Value != "description" && !slices.Contains(stepFields, key.Value) {
			return fmt.Errorf("line %d: field %s not found in %s step", key.Line, key.Value, decoded.Type)
		}
	}
	*s = Step(decoded)
	return nil
}

type Sequence []Manifest

// HookAvailability reports whether the named hook has registered Up and Down implementations.
type HookAvailability func(name string) (up, down bool)

// Load validates a complete sequence from baseline+1 through latest. Released
// manifests are immutable because their checksums are recorded in the database.
func Load(source fs.FS, baseline, latest int, hooks HookAvailability) (Sequence, error) {
	paths, err := fs.Glob(source, "*.yaml")
	if err != nil {
		return nil, err
	}
	var sequence Sequence
	ids := make(map[string]bool)
	for _, path := range paths {
		data, err := fs.ReadFile(source, path)
		if err != nil {
			return nil, err
		}
		manifest, err := decode(data, hooks)
		if err != nil {
			return nil, fmt.Errorf("migration %s: %w", path, err)
		}
		if ids[manifest.ID] {
			return nil, fmt.Errorf("duplicate migration ID %q", manifest.ID)
		}
		ids[manifest.ID] = true
		sequence = append(sequence, manifest)
	}
	slices.SortFunc(sequence, func(a, b Manifest) int { return a.Version - b.Version })
	version := baseline
	for _, manifest := range sequence {
		if manifest.FromVersion != version || manifest.Version != version+1 {
			return nil, fmt.Errorf("migration %s: expected v%d to v%d, got v%d to v%d", manifest.ID, version, version+1, manifest.FromVersion, manifest.Version)
		}
		version = manifest.Version
	}
	if version != latest {
		return nil, fmt.Errorf("latest migration version %d does not match SchemaVersion %d", version, latest)
	}
	return sequence, nil
}

func decode(data []byte, hooks HookAvailability) (Manifest, error) {
	// Use the same checksum on checkouts with LF or CRLF line endings.
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	var file struct {
		Manifest              `yaml:",inline"`
		Confirmation          *bool `yaml:"requires_confirmation"`
		PreserveCompatibility *bool `yaml:"preserves_compatibility"`
		CanReverse            *bool `yaml:"reversible"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return Manifest{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Manifest{}, fmt.Errorf("expected one YAML document")
	}
	if strings.TrimSpace(file.ID) == "" || strings.TrimSpace(file.Summary) == "" || len(file.Steps) == 0 {
		return Manifest{}, fmt.Errorf("id, summary, and steps are required")
	}
	if file.Confirmation == nil || file.PreserveCompatibility == nil || file.CanReverse == nil {
		return Manifest{}, fmt.Errorf("requires_confirmation, preserves_compatibility, and reversible must be explicit")
	}
	manifest := file.Manifest
	manifest.RequiresConfirmation = *file.Confirmation
	manifest.PreservesCompatibility = *file.PreserveCompatibility
	manifest.Reversible = *file.CanReverse
	manifest.Checksum = fmt.Sprintf("%x", sha256.Sum256(data))
	if !manifest.PreservesCompatibility && !manifest.RequiresConfirmation {
		return Manifest{}, fmt.Errorf("breaking migrations require confirmation")
	}
	for i, step := range manifest.Steps {
		if err := step.validate(manifest, hooks); err != nil {
			return Manifest{}, fmt.Errorf("step %d (%s): %w", i+1, step.Type, err)
		}
	}
	return manifest, nil
}

func (s Step) validate(manifest Manifest, hooks HookAvailability) error {
	if strings.TrimSpace(s.Description) == "" {
		return fmt.Errorf("description is required")
	}
	switch s.Type {
	case "rename_setting", "delete_setting", "set_setting_default":
		if s.Scope != "global" && s.Scope != "instance" {
			return fmt.Errorf("scope must be global or instance")
		}
	case "sql", "hook":
	default:
		return fmt.Errorf("unknown step type %q", s.Type)
	}
	switch s.Type {
	case "rename_setting":
		if strings.TrimSpace(s.From) == "" || strings.TrimSpace(s.To) == "" || s.From == s.To {
			return fmt.Errorf("distinct from and to keys are required")
		}
		if !manifest.RequiresConfirmation {
			return fmt.Errorf("renaming a setting requires confirmation")
		}
		switch s.OnConflict {
		case "error", "keep_target", "overwrite":
		default:
			return fmt.Errorf("invalid on_conflict policy %q", s.OnConflict)
		}
		if s.AlsoFrom != "" && (s.Scope != "global" || s.OnConflict != "error" || strings.TrimSpace(s.AlsoFrom) == "" || s.AlsoFrom == s.From || s.AlsoFrom == s.To) {
			return fmt.Errorf("also_from requires a distinct legacy key, global scope, and on_conflict: error")
		}
		if manifest.Reversible && s.OnConflict != "error" {
			return fmt.Errorf("rename_setting with on_conflict %q is irreversible", s.OnConflict)
		}
	case "delete_setting", "set_setting_default":
		if strings.TrimSpace(s.Key) == "" {
			return fmt.Errorf("key is required")
		}
		if s.Type == "delete_setting" && !manifest.RequiresConfirmation {
			return fmt.Errorf("deleting a setting requires confirmation")
		}
		if s.Type == "set_setting_default" && s.Value == nil {
			return fmt.Errorf("value is required")
		}
		if manifest.Reversible {
			return fmt.Errorf("%s is irreversible", s.Type)
		}
	case "sql":
		if len(s.Statements)+len(s.SQLite)+len(s.Postgres) == 0 {
			return fmt.Errorf("SQL statements are required")
		}
		for _, pair := range []struct {
			field    string
			up, down []string
		}{
			{"statements", s.Statements, s.DownStatements},
			{"sqlite", s.SQLite, s.DownSQLite},
			{"postgres", s.Postgres, s.DownPostgres},
		} {
			if manifest.Reversible && (len(pair.up) > 0) != (len(pair.down) > 0) {
				return fmt.Errorf("%s and down_%s must match for reversible SQL", pair.field, pair.field)
			}
			if err := validateSQLGroup(pair.field, pair.up); err != nil {
				return err
			}
			if err := validateSQLGroup("down_"+pair.field, pair.down); err != nil {
				return err
			}
		}
	case "hook":
		if hooks == nil {
			return fmt.Errorf("unregistered hook %q", s.Hook)
		}
		up, down := hooks(s.Hook)
		if !up || strings.TrimSpace(s.Hook) == "" {
			return fmt.Errorf("unregistered Up hook %q", s.Hook)
		}
		if manifest.Reversible && !down {
			return fmt.Errorf("reversible hook %q requires Down", s.Hook)
		}
	}
	return nil
}

func validateSQLGroup(field string, statements []string) error {
	dialect := strings.TrimPrefix(field, "down_")
	for _, statement := range statements {
		if strings.TrimSpace(statement) == "" {
			return fmt.Errorf("empty SQL statement in %s", field)
		}
		if dialect != "postgres" {
			if err := validateSQL(statement, false); err != nil {
				return fmt.Errorf("%s (SQLite): %w", field, err)
			}
		}
		if dialect != "sqlite" {
			if err := validateSQL(statement, true); err != nil {
				return fmt.Errorf("%s (PostgreSQL): %w", field, err)
			}
		}
	}
	return nil
}

// LegacySettingAliases maps retired keys to the final name in migration order.
func (sequence Sequence) LegacySettingAliases(scope string) map[string]string {
	aliases := make(map[string]string)
	for _, manifest := range sequence {
		for _, step := range manifest.Steps {
			if step.Type != "rename_setting" || step.Scope != scope {
				continue
			}
			for legacy, target := range aliases {
				if target == step.From || target == step.AlsoFrom {
					aliases[legacy] = step.To
				}
			}
			delete(aliases, step.To)
			aliases[step.From] = step.To
			if step.AlsoFrom != "" {
				aliases[step.AlsoFrom] = step.To
			}
		}
	}
	return aliases
}
