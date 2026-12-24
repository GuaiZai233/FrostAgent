# Settings lifecycle audit

Issue: #339. Baseline: main `68597a6` (includes #341 hot behavior fixes and #344 AstrBot removal).

## Inventory and checks

The inventory contains 95 keys, including 93 catalog entries, two internal global
keys, and all 45 new-instance template entries. Each entry records its scope,
catalog `RequiresRestart`, instance and Control Plane restart metadata, SQL hot
classification, frontend field classification, and seed. A `null` seed means no
seeded SQL row. `""` means a stored empty string.

The inventory is test data. Changes require reviewing the owning consumers and
updating the affected assertions. Runtime classification uses its own SQL hot
tables.

| Check | Coverage |
| --- | --- |
| `TestSettingsLifecycleCatalogScopesAndDefaults` | Exact catalog membership and flags, Config Schema rebuild flags, global/instance/shared membership, both restart tables, actual service store routing, template values and absent versus empty defaults. New unclassified keys fail. |
| `TestSettingsLifecycleSQLClassification` | Every inventoried key on insert, replace and delete, including empty values. Checks both save scopes for shared keys, exact SQL hot tables, scope conflicts, no-op, unknown-key fallback and hot/cold mixed negative controls. |
| `settings-lifecycle.test.ts` | Checks exact field registration, visibility, hot/reload flags and Control Plane hints against the inventory and rendered groups. New unclassified frontend keys fail. |
| `TestSQLLifecycleExplicitEmptyHotSettings` | Both save and clear entry points preserve the runtime for absent/empty hot settings and distinguish SQL row presence; global constructor keys with empty values still rebuild |
| `TestSQLLifecycleInitializedDefaults` | Newly created SQL instance contains exactly the inventoried seeded values |
| `TestSQLLifecycleManagerApplyAndClear` | Both single-key and draft HTTP entry points, deletion/clear, runtime identity/cancellation, reopened SQL rows, peer isolation, live global controller mode, shared timeout override and inheritance, constructor iteration limit |
| `TestSQLLifecycleMixedDraftSaveClearAndNoop` | Hot instance + global + constructor key in one save; repeated no-op; combined hot update and cold/global clear; code defaults restored |
| `TestSQLLifecycleDedicatedToolWrites` | The dedicated BotStatus tool toggle and balance save/clear RPCs replace the runtime and cancel its old scope on a changed write. Repeating each request preserves the running runtime. |

These tests run through the existing `go test ./...` and web test discovery in
`make ci`; no separate CI target is needed. Key and conflicting layer appear in
failure messages. The earlier behavior, group probability, ActionsCat and scoped
service tests remain complementary consumer-level checks.

## Consumer boundaries

| Family | Owning consumers and boundary |
| --- | --- |
| Thinking / poke / names / reply switches / quote trace / bot loop | Adapters use the runtime scope at ingress or reply time; `internal/adapter/thinking/status.go` rechecks its enabled callback; `internal/poke/poke.go` reads cooldown per use. The #341 manager regression checks runtime identity and retained poke cooldown. |
| Raw group context / memory extraction batch / compact whitelist | `internal/llm/group_raw_config.go`, `Engine.EnqueueExtractionTurnAtEpoch` in `internal/llm/agent.go`, and `internal/llm/group_compactor.go` consult the scope during use. |
| Chat history / QQ target groups | Recorder and tool permission checks retain getters supplied in `internal/instance/runtime.go`; scope updates are observed on subsequent operations. |
| ActionsCat | `internal/actionscat/client.go` retains a getter for enabled state, endpoint and tokens; request/tool operations read it. Existing manager tests exercise the dynamic tool visibility. |
| Awareness (all nine keys) | `internal/llm/awareness.go` and `internal/proactive/{awareness,quiet_hours}.go` read engine getters while selecting/triggering targets. SQL settings saves currently reconstruct the runtime because these keys are absent from the hot table. |
| Multi-segment reply (two keys) | `internal/llm/msg_guidance.go`, awareness reply formatting and adapters use `replyformat` with a live getter; SQL settings saves currently reconstruct the runtime. |
| Tool switches / balance query / sleep timeout / rich image theme | Tool visibility, balance queries, `time_sleep` and image rendering consult live settings. The manager rebuilds the instance after a changed Settings RPC write or a changed dedicated tool toggle or balance query write. The overview timeout dialog uses the Settings RPC. |
| Compact batch/max/interval, reflection timeout, agent iterations | `internal/instance/runtime.go` reads these while building the compactor, reflector/provider and engine. A settings change rebuilds the runtime. |
| Billing configuration (including both prices and receipt visibility), embedding, connections | Runtime construction captures billing config and embedding wiring. `wsclient.Load` captures connection settings. A settings change rebuilds the runtime. |
| Sandbox / security mode / control authentication / origins | SQL `ApplyGlobalSettings` refreshes the sandbox and security managers. Auth and origin checks use getters. Global security timeout writes also rebuild instance runtimes because those have constructor-time providers. |
| Listeners / Alcyone / internal dialogue template | `cmd/app/main.go` rebinds listener addresses on global apply. `internal/instance/sql_settings.go` refreshes the billing client before rebuilding instances for Alcyone changes. `DEFAULT_DIALOGUE_TEMPLATE` has no active consumer and still follows the SQL global rebuild fallback. |

## What happens when settings are saved

For a changed value saved or cleared through the SQL Settings RPC, catalog
`RequiresRestart` and Config Schema `restart_required` describe **instance runtime
rebuilds**. `InstanceRestartKeys` describes those rebuilds for instance-scoped
writes. A changed global value outside the SQL hot table rebuilds all applicable
instance runtimes. A mixed draft rebuilds the applicable runtime when any changed
key requires it. A no-op save preserves runtime identity.

| Keys | Instance behavior |
| --- | --- |
| `ACTIONSCAT_ENDPOINT`, `ACTIONSCAT_MANAGEMENT_TOKEN`, `ACTIONSCAT_DISPATCH_TOKEN` | Preserve the runtime. ActionsCat reads the current settings when handling requests and tools. |
| `WS_ALLOWED_ORIGINS` | Preserves the runtime. The next WebSocket handshake reads the current origin policy. |
| `BILLING_PROMPT_PRICE_PER_MILLION`, `BILLING_COMPLETION_PRICE_PER_MILLION`, `GROUP_COMPACT_MAX_BUFFER_SIZE`, `ENABLE_EMBEDDING` | Rebuild the runtime because construction captures their values. |
| Nine awareness keys, two segmentation keys, `DISABLED_TOOLS`, `BALANCE_QUERY_CONFIG`, `TIME_SLEEP_TIMEOUT_SECONDS`, `RICH_IMAGE_THEME_MODE` | A changed Settings RPC write rebuilds the runtime. A dedicated tool toggle, balance save or balance clear also rebuilds the runtime when it changes the stored settings, cancelling the old scope. A no-op write preserves the runtime. |
| `DEFAULT_DIALOGUE_TEMPLATE` | The internal global key stays outside the catalog and UI. Changes follow the global rebuild fallback. |

`ControlPlaneRestartKeys` retains the legacy Control Plane classification.
The application applies the relevant Control Plane changes within the running
process. The eight keys also present in the SQL global hot table all preserve
instance runtime identity on a save limited to those keys:

| Keys in both tables | Control Plane effect |
| --- | --- |
| `LISTEN_ADDR` | Rebinds the management listener. Clients can connect at the new address after the save. |
| `HTTP_ALLOWED_ORIGINS` | Reads the updated CORS policy on subsequent HTTP requests. |
| `CONTROL_TOKEN` | Reads the updated management token on subsequent HTTP management requests. |
| `SANDBOX_BASE_URL`, `SANDBOX_AUTH_TOKEN`, `SANDBOX_SESSION_NAMESPACE` | SQL global apply publishes a new sandbox configuration snapshot. A single-field write through the standalone file-backed service updates only the file and process environment. The active sandbox keeps its previous snapshot until the next publish, such as a raw-file update. |
| `ALLOW_REMOTE_MCP_MANAGEMENT`, `MCP_ENFORCE_LOCAL_TOKEN` | Retains the values for compatibility. HTTP management requests always require the management token. |

`WS_LISTEN_ADDR` rebinds the adapter listener and rebuilds instance runtimes that
capture the adapter address. Alcyone global changes refresh the billing client
and rebuild instance runtimes. A shared security timeout saved at global scope
updates the controller's effective timeout and rebuilds instance runtimes. Saving
an instance override only rebuilds that instance.

The lifecycle descriptions now match the SQL settings behavior. Save and clear
continue to distinguish an absent key from a stored empty value.

## Coverage limits

- The inventory checks the 45 seeded defaults, and manager regressions exercise
  cleared iteration defaults and shared inheritance. It does not prove every code
  fallback or every reset-hint string matches its consumer. For example,
  `MAX_CONTEXT_MESSAGES` seeds 20 while its reset hint/code fallback is 50; these
  are separate lifecycle states.
- Dedicated frontend cards are checked for key coverage. The backend settings
  page test checks listener and `time_sleep` hints. The inventory also checks
  the existing form groups so registered ActionsCat and log-budget fields stay
  classified as hidden. A real browser session is outside this audit.
- Manager regressions use SQLite. Existing PostgreSQL draft/rollback CI coverage
  is complementary; this change adds no PostgreSQL lifecycle matrix, actual QQ /
  LLM conversation, socket-rebind or process-restart test.
- `BALANCE_QUERY_CONFIG` is catalog-managed. The default unscoped, unredacted
  `ListEnvVars` response omits the entry. The instance-scoped redacted response
  returns the entry with an empty value and a `SecretConfigured` flag indicating
  whether a value is configured. Manager lifecycle tests access it through its
  dedicated configuration API.
- The internal global keys `ALLOW_REMOTE_MCP_MANAGEMENT` and
  `DEFAULT_DIALOGUE_TEMPLATE` remain hidden from the settings catalog/UI.
- `MCP_ENFORCE_LOCAL_TOKEN` is retained in the catalog for saved-config compatibility
  but hidden from the UI. Neither it nor `ALLOW_REMOTE_MCP_MANAGEMENT` controls
  authentication: all HTTP management requests require the management token.
