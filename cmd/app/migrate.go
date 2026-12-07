package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/migrations"
)

type appOptions struct {
	dataDir   string
	migration string
	dryRun    bool
	yes       bool
	target    int
}

func parseAppArgs(args []string, getenv func(string) string, output io.Writer) (appOptions, error) {
	var opts appOptions
	dataDir := getenv("FROSTAGENT_DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	flags := flag.NewFlagSet("frostagent", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.dataDir, "data-dir", dataDir, "application data directory (overrides FROSTAGENT_DATA_DIR)")
	flags.Usage = func() {
		fmt.Fprintln(output, "Usage: frostagent [--data-dir DIR] [migrate [up|status|down] [options]]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return appOptions{}, err
	}
	args = flags.Args()
	if len(args) > 0 {
		if args[0] != "migrate" {
			return appOptions{}, fmt.Errorf("unknown command %q", args[0])
		}
		args = args[1:]
		opts.migration = "up"
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			opts.migration, args = args[0], args[1:]
		}
		if err := opts.parseMigrationArgs(args, output); err != nil {
			return appOptions{}, err
		}
	}
	if opts.dataDir == "" {
		return appOptions{}, fmt.Errorf("--data-dir must not be empty")
	}
	return opts, nil
}

func (opts *appOptions) parseMigrationArgs(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("frostagent migrate "+opts.migration, flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.dataDir, "data-dir", opts.dataDir, "application data directory")
	switch opts.migration {
	case "up", "down":
		flags.BoolVar(&opts.dryRun, "dry-run", false, "preview without modifying the database")
		flags.BoolVar(&opts.yes, "yes", false, "apply without an interactive prompt")
		if opts.migration == "down" {
			flags.IntVar(&opts.target, "to", 0, "target schema version (required)")
		}
	case "status":
	default:
		return fmt.Errorf("unknown migration command %q; use up, status, or down", opts.migration)
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected migration argument %q", flags.Arg(0))
	}
	if opts.migration == "down" && opts.target <= 0 {
		return fmt.Errorf("migrate down requires --to <version>")
	}
	return nil
}

func runMigrationCommand(ctx context.Context, opts appOptions, input io.Reader, interactive bool, output io.Writer) error {
	dataDir, err := filepath.Abs(opts.dataDir)
	if err != nil {
		return fmt.Errorf("resolve data directory: %w", err)
	}
	mutating := opts.migration != "status" && !opts.dryRun
	config, err := loadStorageSelection(ctx, dataDir, mutating)
	if err != nil {
		return fmt.Errorf("read storage selection: %w", err)
	}
	// Status validates the applied history before either displaying it or
	// planning a rollback, including for a read-only dry run.
	state, err := storage.MigrationStatus(ctx, dataDir, config)
	if mutating && config.Backend == storage.SQLite && storage.IsSQLiteReadOnlyRollback(err) {
		if err := storage.RecoverSQLiteHotJournal(ctx, dataDir); err != nil {
			return err
		}
		state, err = storage.MigrationStatus(ctx, dataDir, config)
	}
	if err != nil {
		return err
	}
	printMigrationState(output, state)
	plan := state.Pending
	if opts.migration == "down" {
		plan, err = state.RollbackPlan(opts.target)
		if err != nil {
			return err
		}
	} else if opts.migration == "status" {
		for _, manifest := range state.Applied {
			fmt.Fprintf(output, "Applied: v%d %s\n", manifest.Version, manifest.ID)
		}
	}
	for _, manifest := range plan {
		printMigrationGuide(output, state.Backend, manifest, opts.migration == "down")
	}
	if len(plan) == 0 {
		fmt.Fprintln(output, "No pending YAML migrations.")
	}
	if opts.migration == "status" || opts.dryRun {
		return nil
	}
	if state.MinCompatibleVersion > storage.SupportedSchemaVersion {
		return fmt.Errorf("database requires compatible schema v%d or newer; this build supports v%d", state.MinCompatibleVersion, storage.SupportedSchemaVersion)
	}
	if opts.migration == "up" && len(plan) == 0 && state.Version >= state.BaselineVersion {
		return nil
	}
	if state.Backend == storage.Postgres {
		fmt.Fprintln(output, "Ensure you have a current PostgreSQL backup (pg_dump) before migrating.")
	}
	if !opts.yes {
		confirmed, err := confirmMigration(ctx, input, interactive, output)
		if err != nil || !confirmed {
			return err
		}
	}
	migrationOpts := storage.MigrationOptions{
		BeforeChange: func(current storage.MigrationState) error {
			selected, err := storage.LoadBootstrapConfig(ctx, dataDir)
			if err != nil {
				return err
			}
			if selected != config || current.Version != state.Version || current.MinCompatibleVersion != state.MinCompatibleVersion {
				return fmt.Errorf("storage selection or schema changed after the preview; rerun the migration command")
			}
			return nil
		},
		ReportSQLiteBackup: func(path string) { fmt.Fprintf(output, "SQLite backup: %s\n", path) },
		OnApplied: func(manifest migrations.Manifest) {
			if opts.migration == "down" {
				fmt.Fprintf(output, "Rolled back v%d %s.\n", manifest.Version, manifest.ID)
			} else {
				fmt.Fprintf(output, "Applied v%d %s.\n", manifest.Version, manifest.ID)
			}
		},
	}
	if opts.migration == "down" {
		if err := storage.RollbackMigrations(ctx, dataDir, config, opts.target, migrationOpts); err != nil {
			return err
		}
		fmt.Fprintf(output, "Database is at schema v%d.\n", opts.target)
		return nil
	}
	if err := storage.ApplyPendingMigrations(ctx, dataDir, config, migrationOpts); err != nil {
		return err
	}
	fmt.Fprintf(output, "Database is at schema v%d.\n", storage.SchemaVersion)
	return nil
}

func confirmMigration(ctx context.Context, input io.Reader, interactive bool, output io.Writer) (bool, error) {
	if !interactive {
		return false, fmt.Errorf("migration cancelled: pass --yes when stdin is not interactive")
	}
	fmt.Fprint(output, "Press Enter to confirm or type n to cancel: ")
	type reply struct {
		line string
		err  error
	}
	read := make(chan reply, 1)
	go func() {
		line, err := bufio.NewReader(input).ReadString('\n')
		read <- reply{line, err}
	}()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case result := <-read:
		if result.err != nil {
			return false, fmt.Errorf("migration cancelled: could not read confirmation; use --yes to run without a prompt: %w", result.err)
		}
		if strings.TrimRight(result.line, "\r\n") == "" {
			return true, nil
		}
		fmt.Fprintln(output, "Migration cancelled.")
		return false, nil
	}
}

func printMigrationState(output io.Writer, state storage.MigrationState) {
	fmt.Fprintf(output, "Backend: %s\n", state.Backend)
	fmt.Fprintf(output, "Current version: %d\n", state.Version)
	if state.MinCompatibleVersion == 0 {
		fmt.Fprintln(output, "Minimum compatible version: undeclared")
	} else {
		fmt.Fprintf(output, "Minimum compatible version: %d\n", state.MinCompatibleVersion)
	}
	switch {
	case state.Version == 0:
		fmt.Fprintf(output, "An upgrade will initialize the v%d baseline before applying YAML migrations.\n", state.BaselineVersion)
	case state.Version < state.BaselineVersion:
		fmt.Fprintf(output, "An upgrade will apply legacy migrations through v%d before applying YAML migrations.\n", state.BaselineVersion)
	case state.Version > storage.SchemaVersion:
		fmt.Fprintf(output, "Schema v%d is newer than this build's v%d.\n", state.Version, storage.SchemaVersion)
	}
}

func printMigrationGuide(output io.Writer, backend storage.Backend, manifest migrations.Manifest, down bool) {
	from, to := manifest.FromVersion, manifest.Version
	if down {
		from, to = to, from
	}
	fmt.Fprintf(output, "\nv%d → v%d [%s]\n  %s\n", from, to, manifest.ID, manifest.Summary)
	fmt.Fprintf(output, "  Requires confirmation: %t\n", manifest.RequiresConfirmation)
	fmt.Fprintf(output, "  Preserves compatibility: %t\n", manifest.PreservesCompatibility)
	if down {
		fmt.Fprintln(output, "  Restores the preceding minimum compatible version.")
	} else if !manifest.PreservesCompatibility {
		fmt.Fprintf(output, "  Older binaries supporting schema below v%d cannot open the migrated database.\n", manifest.Version)
	}
	fmt.Fprintf(output, "  Reversible: %t\n", manifest.Reversible)
	for i := range manifest.Steps {
		if down {
			i = len(manifest.Steps) - 1 - i
		}
		printMigrationStep(output, backend, manifest.Steps[i], down)
	}
}

func printMigrationStep(output io.Writer, backend storage.Backend, step migrations.Step, down bool) {
	fmt.Fprintf(output, "  - %s: %s\n", step.Type, step.Description)
	switch step.Type {
	case "rename_setting":
		from, to := step.From, step.To
		if down {
			from, to = to, from
		}
		fmt.Fprintf(output, "    %s %s → %s (on conflict: %s)\n", step.Scope, from, to, step.OnConflict)
		if step.AlsoFrom != "" {
			if down {
				fmt.Fprintf(output, "    %s %s → %s (copy)\n", step.Scope, from, step.AlsoFrom)
			} else {
				fmt.Fprintf(output, "    %s %s → %s (merge equal values)\n", step.Scope, step.AlsoFrom, to)
			}
		}
	case "delete_setting":
		fmt.Fprintf(output, "    %s %s\n", step.Scope, step.Key)
	case "set_setting_default":
		fmt.Fprintf(output, "    %s %s = %q (if absent)\n", step.Scope, step.Key, *step.Value)
	case "hook":
		direction := "Up"
		if down {
			direction = "Down"
		}
		fmt.Fprintf(output, "    %s %s\n", step.Hook, direction)
	case "sql":
		dialect, reverseDialect := step.SQLite, step.DownSQLite
		if backend == storage.Postgres {
			dialect, reverseDialect = step.Postgres, step.DownPostgres
		}
		groups := [][]string{step.Statements, dialect}
		if down {
			groups = [][]string{reverseDialect, step.DownStatements}
		}
		for _, statements := range groups {
			for _, statement := range statements {
				fmt.Fprintf(output, "    %s\n", statement)
			}
		}
	}
}
