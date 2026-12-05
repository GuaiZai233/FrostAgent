package frostctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func runHelpTest(args []string) (string, string, int) {
	var out, diagnostics bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(""), &out, &diagnostics)
	return out.String(), diagnostics.String(), code
}

func TestTextHelpRoot(t *testing.T) {
	out, diagnostics, code := runHelpTest(nil)
	if code != 0 || diagnostics != "" {
		t.Fatalf("default help: exit %d, diagnostics %q", code, diagnostics)
	}
	if !strings.HasPrefix(out, "Manage and diagnose FrostAgent deployments.\n\nUsage:\n  frostctl <command> [flags]\n") {
		t.Fatalf("unexpected introduction or usage:\n%s", out)
	}
	last := -1
	for _, part := range []string{
		"\nOperations:\n", "\nDiagnostics:\n", "\nIntegrations and access:\n", "\nCLI commands:\n",
		"\nExamples:\n",
		"\nLearn more:\nRead the manual at https://frostagent.guaitech.org/docs/frostctl\nFrostAgent repo: https://github.com/GuaiZai233/FrostAgent\n\n",
		"`frostctl <command> --help` or `frostctl help <command>`",
	} {
		if at := strings.Index(out, part); at <= last {
			t.Fatalf("missing or out-of-order %q:\n%s", part, out)
		} else {
			last = at
		}
	}
	for _, args := range [][]string{{"--help"}, {"help"}} {
		alias, diagnostics, code := runHelpTest(args)
		if alias != out || code != 0 || diagnostics != "" {
			t.Errorf("%q is not equivalent to root help: exit %d, diagnostics %q\n%s", args, code, diagnostics, alias)
		}
	}
}

func TestTextHelpListsOnlyDirectChildren(t *testing.T) {
	groups := map[string]map[string]bool{}
	for _, c := range Commands() {
		parts := strings.Fields(c.Name)
		for depth, name := range parts {
			parent := strings.Join(parts[:depth], " ")
			if groups[parent] == nil {
				groups[parent] = map[string]bool{}
			}
			groups[parent][name] = true
		}
	}
	for path, want := range groups {
		t.Run(path, func(t *testing.T) {
			out, diagnostics, code := runHelpTest(append(strings.Fields(path), "--help"))
			if code != 0 || diagnostics != "" {
				t.Fatalf("exit %d, diagnostics %q", code, diagnostics)
			}
			prefix := strings.TrimSpace("frostctl " + path)
			if !strings.Contains(out, "\nUsage:\n  "+prefix+" <command> [flags]\n") {
				t.Errorf("missing full usage for %q:\n%s", path, out)
			}
			if !strings.Contains(out, "`"+prefix+" <command> --help`") {
				t.Errorf("missing next-level hint for %q:\n%s", path, out)
			}
			active := false
			got := map[string]bool{}
			for _, line := range strings.Split(out, "\n") {
				switch line {
				case "Commands:", "Operations:", "Diagnostics:", "Integrations and access:", "CLI commands:", "Other commands:":
					active = true
				case "":
					active = false
				default:
					if active {
						name, _, ok := strings.Cut(strings.TrimSpace(line), "  ")
						if !ok || got[name] {
							t.Fatalf("malformed or duplicate child row %q", line)
						}
						got[name] = true
					}
				}
			}
			if !maps.Equal(got, want) {
				t.Errorf("direct children: got %v; want %v\n%s", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)), out)
			}
		})
	}
}

func TestTextHelpLeaf(t *testing.T) {
	for _, tt := range []struct {
		path string
		want []string
	}{
		{"session tool show", []string{
			"Usage:\n  frostctl session tool show <id> <call-id> --instance <id> [flags]",
			"Positional arguments:", "<id>       required", "<call-id>  required",
			"Required flags:", "--instance <id>", "Optional flags:", "--include-result", "--offset", "0-2147483647",
			"Connection and output flags (optional):", "--remote <alias>", "local IPC", "--timeout", "positive duration", "table, json (default: table)",
		}},
		{"session history", []string{"--limit", "CLI accepts 1-10000; server returns at most 50 messages per page"}},
		{"session tools", []string{"--limit", "CLI accepts 1-10000; server returns at most 500 tool calls"}},
		{"backup restore", []string{"--file", "--name", "Conditional flags:", "(--dry-run | --confirm)", "select exactly one of --dry-run or --confirm", "Examples:"}},
		{"config schema", []string{"[<key>] (--instance <id> | --scope global)", "<key>  optional", "resource scope: instance, global", "--instance conflicts"}},
		{"logs list", []string{"minimum log level: debug, info, warn, error", "inclusive lower bound (RFC3339); at or before --until", "inclusive upper bound (RFC3339)"}},
		{"logs tail", []string{"(--instance <id> | --scope control-plane)", "resource scope: instance, control-plane", "1-10000", "table, json, jsonl (default: table)", "minimum log level: debug, info, warn, error"}},
		{"logs show", []string{"<error-uuid>", "--include-payload"}},
		{"doctor", []string{"default: all checks", "repeatable", "--instance is required for the default checks", "instance, onebot, model-router, dependencies"}},
		{"security audit list", []string{"1-1000", "0-10000"}},
		{"version", []string{"--remote requires version --server"}},
		{"help", []string{"frostctl help [<command>...] [flags]"}},
		{"remote add", []string{"frostctl remote add <name> --url <string> [flags]", "--url <string>  HTTPS deployment URL"}},
	} {
		t.Run(tt.path, func(t *testing.T) {
			out, diagnostics, code := runHelpTest(append(strings.Fields(tt.path), "--help"))
			if code != 0 || diagnostics != "" {
				t.Fatalf("exit %d, diagnostics %q", code, diagnostics)
			}
			explicit, diagnostics, code := runHelpTest(append([]string{"help"}, strings.Fields(tt.path)...))
			if explicit != out || code != 0 || diagnostics != "" {
				t.Fatalf("explicit and shorthand help differ: exit %d, diagnostics %q\n%s", code, diagnostics, explicit)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q:\n%s", want, out)
				}
			}
			if tt.path == "remote add" && strings.Contains(out, "--remote") {
				t.Errorf("advertises a connection option that is not supported:\n%s", out)
			}
			if tt.path == "logs show" {
				for _, flag := range []string{"--level", "--since", "--until"} {
					if strings.Contains(out, flag) {
						t.Errorf("advertises unsupported filter %s:\n%s", flag, out)
					}
				}
			}
		})
	}
}

func TestSessionLimitsRemainAcceptedByCLI(t *testing.T) {
	for _, command := range []string{"history", "tools"} {
		inv, err := Parse([]string{"session", command, "synthetic-session", "--instance", "synthetic", "--limit", "10000"})
		if err != nil || inv.Value("limit") != "10000" {
			t.Errorf("session %s --limit 10000: parsed value %q, error %v", command, inv.Value("limit"), err)
		}
	}
}

func TestHelpFlagDoesNotChangeActionParsing(t *testing.T) {
	previous := openClient
	openClient = func(_ context.Context, inv Invocation) (*client, error) {
		if inv.Command.Name != "config set" || inv.Value("value") != "--help" {
			t.Fatalf("unexpected invocation: %v", inv)
		}
		return nil, errors.New("synthetic connection failure")
	}
	t.Cleanup(func() { openClient = previous })

	out, diagnostics, code := runHelpTest([]string{"config", "set", "BOT_NAME", "--scope", "global", "--value=--help", "--output=json"})
	var result Result
	if code != 1 || diagnostics != "" || json.Unmarshal([]byte(out), &result) != nil || result.Error == nil || result.Error.Message != "synthetic connection failure" {
		t.Fatalf("literal flag value was not executed: exit %d, stdout %q, diagnostics %q", code, out, diagnostics)
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"config", "set", "BOT_NAME", "--scope", "global", "--value", "--help"}, "--value requires a value"},
		{[]string{"instance", "show", "--", "--help"}, "unsupported option --"},
		{[]string{"logs", "tail", "--scope", "control-plane", "--help"}, "unsupported option --help"},
		{[]string{"version", "--help=true"}, "unsupported option --help"},
		{[]string{"instance", "typo", "--help"}, "unknown command or options"},
	} {
		out, diagnostics, code := runHelpTest(tt.args)
		if code != 2 || out != "  <nil>\n" || !strings.Contains(diagnostics, tt.want) {
			t.Errorf("%q: exit %d, stdout %q, diagnostics %q; want argument error %q", tt.args, code, out, diagnostics, tt.want)
		}
	}
}

func TestJSONHelpAndSchemaKeepTheirContract(t *testing.T) {
	for _, tt := range []struct {
		path string
		code int
	}{
		{"", 0}, {"config secret", 0}, {"logs tail", 0}, {"unknown", 1},
	} {
		t.Run(tt.path, func(t *testing.T) {
			var baseline string
			for _, command := range []string{"schema", "help"} {
				args := append([]string{command}, strings.Fields(tt.path)...)
				out, diagnostics, code := runHelpTest(append(args, "--output", "json"))
				if code != tt.code || diagnostics != "" {
					t.Fatalf("%s: exit %d, diagnostics %q, stdout %q", command, code, diagnostics, out)
				}
				if command == "schema" {
					baseline = out
				} else if out != baseline {
					t.Fatalf("JSON help differs from schema:\n%s", out)
				}
				definitions, err := SelectSchema(strings.Fields(tt.path))
				var value struct {
					Status string          `json:"status"`
					Data   json.RawMessage `json:"data"`
					Error  *Error          `json:"error"`
				}
				if err := json.Unmarshal([]byte(out), &value); err != nil {
					t.Fatal(err)
				}
				if err != nil {
					if value.Status != "failed" || string(value.Data) != "null" || value.Error == nil || value.Error.Code != "operation_failed" || value.Error.Message != "unknown command" {
						t.Fatalf("unexpected error envelope: %s", out)
					}
				} else {
					want, err := json.MarshalIndent(definitions, "  ", "  ")
					if err != nil || value.Status != "success" || value.Error != nil || !bytes.Equal(value.Data, want) {
						t.Fatalf("unexpected command definitions or success envelope: %s", out)
					}
				}
			}
		})
	}
}

func TestHelpExamplesParseAsActions(t *testing.T) {
	for path, examples := range helpExamples {
		for _, example := range examples {
			inv, err := Parse(strings.Fields(example)[1:])
			if err != nil || inv.Command.Name == "help" || path != "" && inv.Command.Name != path {
				t.Errorf("%q example %q: parsed as %q, error %v", path, example, inv.Command.Name, err)
			}
		}
	}
}
