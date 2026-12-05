package subagent

import "testing"

func TestLookupIgnoresCaseAndSpaces(t *testing.T) {
	for _, name := range []string{"Coder", "coder", " CODER "} {
		def, ok := Lookup(name)
		if !ok || def.Name != "Coder" {
			t.Fatalf("Lookup(%q) = %q, %v; want Coder", name, def.Name, ok)
		}
	}
	if _, ok := Lookup("Reviewer"); ok {
		t.Fatal("unknown subagent must not resolve")
	}
}

func TestDefinitionsAreComplete(t *testing.T) {
	defs := All()
	if len(defs) == 0 {
		t.Fatal("no subagents registered")
	}
	for _, def := range defs {
		if def.Name == "" || def.Description == "" || def.SystemPrompt == "" || def.NoSandboxPrompt == "" {
			t.Fatalf("definition %q is missing required text", def.Name)
		}
		if def.MaxIterations < 0 {
			t.Fatalf("definition %q has negative MaxIterations", def.Name)
		}
	}
	names := Names()
	if len(names) != len(defs) || names[0] != defs[0].Name {
		t.Fatalf("Names() = %v, inconsistent with All()", names)
	}
}
