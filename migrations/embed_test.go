package migrations

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

const sampleGuide = `version: 23
from_version: 22
id: fixture-23
summary: change a setting
requires_confirmation: true
preserves_compatibility: false
reversible: true
steps:
  - type: rename_setting
    description: rename the setting
    scope: global
    from: A
    to: B
    on_conflict: error
`

func TestLoadSequence(t *testing.T) {
	next := strings.NewReplacer("version: 23", "version: 24", "from_version: 22", "from_version: 23", "fixture-23", "fixture-24", "from: A", "from: B", "to: B", "to: C").Replace(sampleGuide)
	for _, tc := range []struct {
		name   string
		files  fstest.MapFS
		latest int
		want   string
	}{
		{"ordered by version", fstest.MapFS{"b.yaml": {Data: []byte(sampleGuide)}, "a.yaml": {Data: []byte(next)}}, 24, ""},
		{"empty baseline", fstest.MapFS{}, 22, ""},
		{"gap", fstest.MapFS{"gap.yaml": {Data: []byte(next)}}, 24, "expected v22 to v23"},
		{"incorrect from", fstest.MapFS{"bad.yaml": {Data: []byte(strings.Replace(sampleGuide, "from_version: 22", "from_version: 21", 1))}}, 23, "expected v22 to v23"},
		{"duplicate ID", fstest.MapFS{"a.yaml": {Data: []byte(sampleGuide)}, "b.yaml": {Data: []byte(strings.Replace(next, "fixture-24", "fixture-23", 1))}}, 24, "duplicate migration ID"},
		{"schema constant behind", fstest.MapFS{"a.yaml": {Data: []byte(sampleGuide)}}, 22, "does not match SchemaVersion"},
		{"schema constant ahead", fstest.MapFS{"a.yaml": {Data: []byte(sampleGuide)}}, 24, "does not match SchemaVersion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sequence, err := Load(tc.files, 22, tc.latest, nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Load error = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil || len(sequence) != tc.latest-22 {
				t.Fatalf("Load returned %d guides, error = %v", len(sequence), err)
			}
			if len(sequence) > 0 {
				aliases := sequence.LegacySettingAliases("global")
				if len(aliases) != 2 || aliases["A"] != "C" || aliases["B"] != "C" || len(sequence.LegacySettingAliases("instance")) != 0 {
					t.Fatalf("wrong alias chain or scope: %v", aliases)
				}
			}
		})
	}
}

func TestGuideStrictFieldsAndReversibility(t *testing.T) {
	prefix, _, _ := strings.Cut(sampleGuide, "steps:\n")
	withStep := func(step string) string { return prefix + "steps:\n" + step }
	hooks := func(name string) (bool, bool) { return name == "one-way" || name == "two-way", name == "two-way" }
	for _, tc := range []struct{ name, guide, want string }{
		{"unknown guide field", "typo: false\n" + sampleGuide, "field typo not found"},
		{"unknown step field", sampleGuide + "    typo: false\n", "field typo not found"},
		{"field from another step type", sampleGuide + "    key: C\n", "field key not found in rename_setting step"},
		{"missing flag", strings.Replace(sampleGuide, "reversible: true\n", "", 1), "must be explicit"},
		{"multiple documents", sampleGuide + "---\n" + sampleGuide, "one YAML document"},
		{"delete", withStep("  - {type: delete_setting, description: delete, scope: global, key: A}\n"), "delete_setting is irreversible"},
		{"default", withStep("  - {type: set_setting_default, description: default, scope: global, key: A, value: ''}\n"), "set_setting_default is irreversible"},
		{"additive default", strings.NewReplacer("reversible: true", "reversible: false", "requires_confirmation: true", "requires_confirmation: false", "preserves_compatibility: false", "preserves_compatibility: true").Replace(withStep("  - {type: set_setting_default, description: default, scope: global, key: A, value: ''}\n")), ""},
		{"sql missing reverse", withStep("  - {type: sql, description: change, statements: ['SELECT 1'], sqlite: ['SELECT 2'], down_statements: ['SELECT 3']}\n"), "sqlite and down_sqlite must match"},
		{"sql matched reverse", withStep("  - {type: sql, description: change, postgres: ['SELECT 1'], down_postgres: ['SELECT 2']}\n"), ""},
		{"unregistered hook", withStep("  - {type: hook, description: run, hook: unknown}\n"), "unregistered Up hook"},
		{"hook missing reverse", withStep("  - {type: hook, description: run, hook: one-way}\n"), "requires Down"},
		{"hook with reverse", withStep("  - {type: hook, description: run, hook: two-way}\n"), ""},
		{"rename without confirmation", strings.NewReplacer("requires_confirmation: true", "requires_confirmation: false", "preserves_compatibility: false", "preserves_compatibility: true").Replace(sampleGuide), "renaming a setting requires confirmation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decode([]byte(tc.guide), hooks)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decode error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadRejectsLossyReversibleRenames(t *testing.T) {
	for _, policy := range []string{"keep_target", "overwrite"} {
		t.Run(policy, func(t *testing.T) {
			guide := strings.Replace(sampleGuide, "on_conflict: error", "on_conflict: "+policy, 1)
			files := fstest.MapFS{"test.yaml": {Data: []byte(guide)}}
			if _, err := Load(files, 22, 23, nil); err == nil || !strings.Contains(err.Error(), "is irreversible") {
				t.Fatalf("Load with reversible %s: %v", policy, err)
			}
			guide = strings.Replace(guide, "reversible: true", "reversible: false", 1)
			files["test.yaml"].Data = []byte(guide)
			if _, err := Load(files, 22, 23, nil); err != nil {
				t.Fatalf("Load with irreversible %s: %v", policy, err)
			}
		})
	}
}

func TestLoadRejectsTransactionControlInAllSQLFields(t *testing.T) {
	for _, field := range []string{"statements", "sqlite", "postgres"} {
		for _, down := range []bool{false, true} {
			name := field
			if down {
				name = "down_" + name
			}
			t.Run(name, func(t *testing.T) {
				for _, statement := range []string{
					"COMMIT", "BEGIN", "START TRANSACTION", "ROLLBACK", "END", "SAVEPOINT synthetic",
					"RELEASE SAVEPOINT synthetic", "PREPARE TRANSACTION 'synthetic'", "COMMIT PREPARED 'synthetic'",
					"ROLLBACK PREPARED 'synthetic'", "INSERT INTO settings VALUES ('synthetic'); COMMIT",
					"; -- leading comment\n /* comment */ CoMmIt WORK", "SELECT 1; ROLLBACK", "ABORT",
				} {
					up, reverse := statement, "SELECT 1"
					if down {
						up, reverse = reverse, up
					}
					if err := loadSQLGuide(field, up, reverse); err == nil || !strings.Contains(err.Error(), name+" (") || !strings.Contains(err.Error(), "transaction-control statement") {
						t.Errorf("Load %s with %q: %v", name, statement, err)
					}
				}
			})
		}
	}
}

func TestLoadAcceptsSQLExpressionsAndCompoundBodies(t *testing.T) {
	for _, tc := range []struct{ field, statement string }{
		{"statements", `SELECT CASE WHEN 1=1 THEN 'COMMIT; ''ROLLBACK''' ELSE 'x' END AS "END; BEGIN"; SELECT 1`},
		{"sqlite", "CREATE TEMP TRIGGER example AFTER INSERT ON original BEGIN INSERT INTO copied VALUES (CASE WHEN 1=1 THEN 'new' ELSE 'old' END); END;"},
		{"sqlite", "SELECT [RELEASE; SAVEPOINT], `COMMIT; END`; PRAGMA user_version"},
		{"postgres", `DO $$ BEGIN PERFORM 'COMMIT;'; END $$;`},
		{"postgres", `DO $procedure$ BEGIN PERFORM 'ROLLBACK'; END $procedure$; SELECT E'quote\'; COMMIT';`},
		{"postgres", `/* outer /* nested */ comment */ PREPARE synthetic AS SELECT 1`},
		{"postgres", `CREATE FUNCTION synthetic() RETURNS int LANGUAGE SQL BEGIN ATOMIC SELECT CASE WHEN true THEN 1 ELSE 2 END; END;`},
	} {
		if err := loadSQLGuide(tc.field, tc.statement, "SELECT 1"); err != nil {
			t.Errorf("Load %s with %q: %v", tc.field, tc.statement, err)
		}
	}
}

func TestLoadRejectsTransactionControlAfterCompoundBody(t *testing.T) {
	for _, tc := range []struct{ field, statement string }{
		{"sqlite", "CREATE TRIGGER example AFTER INSERT ON original BEGIN INSERT INTO copied VALUES (1); END; COMMIT"},
		{"postgres", `DO $$ BEGIN PERFORM 1; END $$; ROLLBACK`},
		{"postgres", `CREATE FUNCTION synthetic() RETURNS int LANGUAGE SQL BEGIN ATOMIC SELECT 1; END; COMMIT`},
	} {
		if err := loadSQLGuide(tc.field, tc.statement, "SELECT 1"); err == nil || !strings.Contains(err.Error(), "transaction-control statement") {
			t.Errorf("Load %s with %q: %v", tc.field, tc.statement, err)
		}
	}
}

func loadSQLGuide(field, up, down string) error {
	prefix, _, _ := strings.Cut(sampleGuide, "steps:\n")
	guide := fmt.Sprintf("%ssteps:\n  - type: sql\n    description: run SQL\n    %s: [%q]\n    down_%s: [%q]\n", prefix, field, up, field, down)
	_, err := Load(fstest.MapFS{"test.yaml": {Data: []byte(guide)}}, 22, 23, nil)
	return err
}

func TestGuideChecksumUsesPortableLineEndings(t *testing.T) {
	lf, err := decode([]byte(sampleGuide), nil)
	if err != nil {
		t.Fatal(err)
	}
	crlf, err := decode([]byte(strings.ReplaceAll(sampleGuide, "\n", "\r\n")), nil)
	if err != nil || lf.Checksum == "" || lf.Checksum != crlf.Checksum {
		t.Fatalf("checksums differ across line endings: %s vs %s (%v)", lf.Checksum, crlf.Checksum, err)
	}
}
