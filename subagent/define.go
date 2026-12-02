// Package subagent declares the subagents the main model can delegate to.
// It only holds static definitions; the run loop lives in internal/llm.
package subagent

import (
	"sort"
	"strings"
)

// Definition describes one subagent.
type Definition struct {
	// Name is the identifier the main model uses in use_subagent.
	Name string
	// Description tells the main model when to delegate to this subagent.
	Description string
	// SystemPrompt is used when the sandbox is available.
	SystemPrompt string
	// NoSandboxPrompt replaces SystemPrompt when no sandbox is available and
	// the subagent can only answer in text.
	NoSandboxPrompt string
	// Tools lists the tool names the subagent may call. Tools that are not
	// registered or are disabled are left out at run time.
	Tools []string
	// MaxIterations caps model calls per run. Zero uses the runner default.
	MaxIterations int
}

var registry = map[string]Definition{}

func register(def Definition) {
	registry[strings.ToLower(def.Name)] = def
}

// Lookup finds a definition by name, ignoring case and surrounding spaces.
func Lookup(name string) (Definition, bool) {
	def, ok := registry[strings.ToLower(strings.TrimSpace(name))]
	return def, ok
}

// All returns every definition sorted by name.
func All() []Definition {
	defs := make([]Definition, 0, len(registry))
	for _, def := range registry {
		defs = append(defs, def)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}

// Names returns every subagent name, sorted.
func Names() []string {
	defs := All()
	names := make([]string, len(defs))
	for i, def := range defs {
		names[i] = def.Name
	}
	return names
}
