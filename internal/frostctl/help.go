package frostctl

import (
	"fmt"
	"io"
	"strings"
)

var helpSections = []struct {
	title string
	names []string
}{
	{"Operations", []string{"instance", "status", "config", "backup"}},
	{"Diagnostics", []string{"doctor", "logs", "trace", "session", "storage", "support"}},
	{"Integrations and access", []string{"adapter", "model", "mcp", "remote", "bootstrap", "security", "billing"}},
	{"CLI commands", []string{"help", "schema", "version"}},
}

// Groups are implicit in Commands. Keep group summaries and any prose-only
// overrides here so the published machine-readable definitions do not change.
var helpDescriptions = map[string]string{
	"instance":              "Manage instance lifecycle and settings",
	"instance config":       "Copy settings between instances",
	"instance delete":       "Prepare, cancel, or confirm instance deletion",
	"config":                "Read, validate, and update configuration",
	"config secret":         "Manage configuration secrets",
	"backup":                "Create, verify, and restore instance backups",
	"logs":                  "Read, stream, or export retained logs",
	"logs list":             "List retained log entries",
	"logs tail":             "Show recent entries or follow new ones",
	"logs show":             "Show a log entry by error UUID",
	"logs stats":            "Show retained log statistics",
	"logs export":           "Export retained logs to a JSONL file",
	"logs clear":            "Clear retained logs for the selected scope",
	"trace":                 "Find and inspect processing traces",
	"session":               "Inspect sessions, history, and tool calls",
	"session summary":       "Manage group session summaries",
	"session tool":          "Inspect an archived session tool call",
	"storage":               "Check database health and compatibility",
	"support":               "Collect a redacted diagnostic package",
	"adapter":               "Inspect OneBot adapter state",
	"model":                 "Manage model endpoints and routes",
	"model endpoint":        "Manage shared model endpoints",
	"model endpoint secret": "Manage model endpoint credentials",
	"model route":           "Manage instance model routes",
	"mcp":                   "Manage MCP servers and tools",
	"mcp server":            "Manage MCP server definitions and tool lists",
	"mcp tool":              "List, enable, or disable MCP tools",
	"remote":                "Manage saved HTTPS connections",
	"remote token":          "Manage credentials for saved connections",
	"bootstrap":             "Initialize management access",
	"security":              "Inspect security audit records",
	"security audit":        "Read recorded security events",
	"billing":               "Inspect billing configuration",
	"version":               "Show the CLI or server version",
}

var helpExamples = map[string][]string{
	"": {
		"frostctl instance list",
		"frostctl status --instance INSTANCE_ID",
		"frostctl logs list --instance INSTANCE_ID --level error --limit 20",
	},
	"backup restore": {"frostctl backup restore --file instance.zip --name Restored --dry-run"},
	"doctor":         {"frostctl doctor --check management --check storage"},
	"logs tail":      {"frostctl logs tail --scope control-plane --follow --output jsonl"},
}

type helpRow struct{ label, description string }

func writeHelpRows(out io.Writer, title string, rows []helpRow) {
	if len(rows) == 0 {
		return
	}
	width := 0
	for _, row := range rows {
		width = max(width, len(row.label))
	}
	fmt.Fprintf(out, "\n%s:\n", title)
	for _, row := range rows {
		fmt.Fprintf(out, "  %-*s  %s\n", width, row.label, row.description)
	}
}

func writeHelp(out io.Writer, path string, commands []Command) {
	for _, c := range commands {
		if c.Name == path {
			writeCommandHelp(out, c)
			return
		}
	}

	prefix := "frostctl"
	if path == "" {
		fmt.Fprintln(out, "Manage and diagnose FrostAgent deployments.")
	} else {
		prefix += " " + path
		if description := helpDescriptions[path]; description != "" {
			fmt.Fprintln(out, description)
		} else {
			fmt.Fprintln(out, prefix)
		}
	}
	fmt.Fprintf(out, "\nUsage:\n  %s <command> [flags]\n", prefix)

	// SelectSchema returns sorted leaves. Collapse descendants to their first
	// component relative to this page, not to the full executable path.
	var children []helpRow
	seen := map[string]bool{}
	for _, c := range commands {
		relative := c.Name
		if path != "" {
			relative = strings.TrimPrefix(relative, path+" ")
		}
		name, _, group := strings.Cut(relative, " ")
		if seen[name] {
			continue
		}
		seen[name] = true
		childPath := name
		if path != "" {
			childPath = path + " " + name
		}
		description := helpDescriptions[childPath]
		if description == "" {
			if group {
				description = "Explore " + name + " commands"
			} else {
				description = c.Description
			}
		}
		children = append(children, helpRow{name, description})
	}
	if path == "" {
		byName := map[string]helpRow{}
		for _, row := range children {
			byName[row.label] = row
		}
		for _, section := range helpSections {
			var rows []helpRow
			for _, name := range section.names {
				if row, ok := byName[name]; ok {
					rows = append(rows, row)
					delete(byName, name)
				}
			}
			writeHelpRows(out, section.title, rows)
		}
		var other []helpRow
		for _, row := range children {
			if _, ok := byName[row.label]; ok {
				other = append(other, row)
			}
		}
		writeHelpRows(out, "Other commands", other)
		writeHelpExamples(out, path)
		fmt.Fprint(out, "\nLearn more:\nRead the manual at https://frostagent.guaitech.org/docs/frostctl\nFrostAgent repo: https://github.com/GuaiZai233/FrostAgent\n")
	} else {
		writeHelpRows(out, "Commands", children)
	}
	helpPrefix := "frostctl help"
	if path != "" {
		helpPrefix += " " + path
	}
	fmt.Fprintf(out, "\nFor command help, run `%s <command> --help` or `%s <command>`.\n", prefix, helpPrefix)
}

func writeCommandHelp(out io.Writer, c Command) {
	description := c.Description
	if override := helpDescriptions[c.Name]; override != "" {
		description = override
	}
	fmt.Fprintln(out, description)
	usage := []string{"frostctl", c.Name}
	var arguments, required, conditional, optional, common []helpRow
	for i, arg := range c.Arguments {
		name, variadic := strings.CutSuffix(arg, "...")
		label := "<" + name + ">"
		if variadic {
			label += "..."
		}
		if i < c.MinArgs {
			arguments = append(arguments, helpRow{label, "required"})
		} else {
			arguments = append(arguments, helpRow{label, "optional"})
			label = "[" + label + "]"
		}
		usage = append(usage, label)
	}

	flags := make(map[string]Flag, len(c.Flags))
	for _, f := range c.Flags {
		flags[f.Name] = f
	}
	mandatory := map[string]string{}
	conditionalFlags := map[string]bool{}
	var alternatives []string
	for _, rule := range c.Constraints {
		if len(rule.When) == 0 && len(rule.Any) == 1 {
			condition := rule.Any[0]
			mandatory[condition.Flag] = condition.Value
			continue
		}
		var labels []string
		for _, condition := range rule.Any {
			conditionalFlags[condition.Flag] = true
			labels = append(labels, helpFlagLabel(flags[condition.Flag], condition.Value))
		}
		if len(rule.When) == 0 && len(labels) > 1 {
			alternatives = append(alternatives, "("+strings.Join(labels, " | ")+")")
		}
	}
	for _, f := range c.Flags {
		value, requiredByRule := mandatory[f.Name]
		label := helpFlagLabel(f, value)
		row := helpRow{label, helpFlagDescription(c, f)}
		switch {
		case f.Required || requiredByRule:
			required = append(required, row)
			usage = append(usage, label)
		case f.Name == "remote" || f.Name == "timeout" || f.Name == "output":
			common = append(common, row)
		case conditionalFlags[f.Name]:
			conditional = append(conditional, row)
		default:
			optional = append(optional, row)
		}
	}
	usage = append(usage, alternatives...)
	if len(optional)+len(common) > 0 {
		usage = append(usage, "[flags]")
	}
	fmt.Fprintf(out, "\nUsage:\n  %s\n", strings.Join(usage, " "))
	writeHelpRows(out, "Positional arguments", arguments)
	writeHelpRows(out, "Required flags", required)
	writeHelpRows(out, "Conditional flags", conditional)
	writeHelpRows(out, "Optional flags", optional)
	writeHelpRows(out, "Connection and output flags (optional)", common)
	writeHelpConstraints(out, c)
	writeHelpExamples(out, c.Name)
}

func helpFlagLabel(f Flag, value string) string {
	label := "--" + f.Name
	if f.Type == "bool" {
		return label
	}
	if value != "" {
		return label + " " + value
	}
	placeholder := f.Type
	switch f.Name {
	case "instance":
		placeholder = "id"
	case "remote":
		placeholder = "alias"
	case "scope":
		placeholder = "scope"
	case "output":
		placeholder = "format"
	case "file":
		placeholder = "path"
	}
	return label + " <" + placeholder + ">"
}

func helpFlagDescription(c Command, f Flag) string {
	description := f.Description
	switch f.Name {
	case "output":
		description = strings.Join(c.Outputs, ", ") + " (default: table)"
	case "remote":
		if c.Scope != "local" {
			description = "target a saved HTTPS remote (default: local IPC)"
		}
	case "timeout":
		description += "; positive duration (e.g. 10s)"
	case "scope":
		description = "resource scope: " + strings.Join(resourceScopes(c.Scope), ", ")
	case "check":
		description += " (default: all checks)"
	}
	if c.Scope == "logs" {
		switch f.Name {
		case "level":
			description = "minimum log level: debug, info, warn, error"
		case "since":
			description = "inclusive lower bound (RFC3339); at or before --until"
		case "until":
			description = "inclusive upper bound (RFC3339)"
		}
	}
	if f.Type == "int" {
		min, max := intFlagBounds(c.Name, f.Name)
		bounds := fmt.Sprintf("%d-%d", min, max)
		if f.Name == "limit" {
			// These RPCs accept the CLI's broader range but clamp the results.
			switch c.Name {
			case "session history":
				return "requested page size (CLI accepts " + bounds + "; server returns at most 50 messages per page)"
			case "session tools":
				return "requested limit (CLI accepts " + bounds + "; server returns at most 500 tool calls)"
			}
		}
		if !strings.Contains(description, bounds) {
			description += " (" + bounds + ")"
		}
	}
	if f.Repeat {
		description += "; repeatable"
	}
	return description
}

func writeHelpConstraints(out io.Writer, c Command) {
	var lines []string
	var instanceChecks []string
	for _, rule := range c.Constraints {
		if len(rule.When) == 0 && len(rule.Any) == 1 {
			// Already shown in Usage and Required flags.
			continue
		}
		if c.Name == "doctor" && len(rule.When) == 1 && rule.When[0].Flag == "check" {
			instanceChecks = append(instanceChecks, rule.When[0].Value)
			continue
		}
		lines = append(lines, rule.Message)
	}
	if len(instanceChecks) > 0 {
		lines = append(lines, "--instance is required for the default checks or any of:", "  "+strings.Join(instanceChecks, ", "))
	}
	if c.Scope == "config" || c.Scope == "logs" {
		lines = append(lines, "--instance conflicts with any --scope other than instance")
	}
	if len(lines) > 0 {
		fmt.Fprintln(out, "\nConstraints:")
		for _, line := range lines {
			fmt.Fprintln(out, "  "+line)
		}
	}
}

func writeHelpExamples(out io.Writer, path string) {
	if examples := helpExamples[path]; len(examples) > 0 {
		fmt.Fprintln(out, "\nExamples:")
		for _, example := range examples {
			fmt.Fprintln(out, "  "+example)
		}
	}
}
