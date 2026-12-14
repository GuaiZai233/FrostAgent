# P0 现状审计与行为基线

基线为 PR #442 工作树的 `b75d76d6`，其中包含设计提交 `1753f2bc` 和 main 的 `ce558edb`。本文的「当前」指该 Go 实现。「后续」列记录设计要求和迁移时要核实的能力，权限名称以设计为准，未定义的只列能力。P0 的代码交付为回归测试。 [总体设计 §2.1](general_design.md#21-三层各自负责什么) · [P0 交付条款](general_design.md#p0现状审计与行为基线)

> P8 第二项起，内置业务按[原生模块方案](general_design.md#p8内置业务原生模块化与扩展验证)交付。下表的 Core Plugin 列保留原提案，所列权限未随方案变更而开放。

## 1. 当前依赖与迁移矩阵

```text
cmd/app / storageGateway
  └─ instance.Manager ── storage.DB / instanceconfig / security / billing / sandbox.ConfigManager
     ├─ 每实例 managed ── 日志、MCP Manager → SQL 配置 + ServerRuntime → MCP SDK/传输
     └─ buildRuntime ── runtimescope.Scope
        ├─ modelrouter → provider/llm/* / tokenusage
        ├─ llm.Engine → billing / security / mcp / memory / skills / sticker / sandbox
        │  ├─ SessionManager → sessionstate / groupsummary / core.SessionManager
        │  └─ 会话归档、工具归档 → chathistory / toolhistory
        ├─ tools.Tool → core DTO / llm.RunContext（部分构造器持有 Engine）
        │  └─ map[string]tools.Tool → Engine.ToolRegistry（继续在组装期间追加）
        ├─ core.DefaultDispatcher → OneBot Adapter → Engine / RunContext hooks
        └─ HTTP 管理服务、AwarenessService、scheduledtasks.Service
```

`core.ToolRegistry` 和 `tools.Registry` 是现有的另一组接口与实现。生产 `buildRuntime` 走普通 map，MCP 走独立 Manager；`Engine.findToolExecutor` 优先查内置 map。`tools → llm` 与 `llm →` 具体业务实现并存，运行时通过构造器和 RunContext 回调闭合依赖。 [Runtime 组装](../../internal/instance/runtime.go#L204) · [Core 契约](../../internal/core) · [旧 Registry](../../internal/tools/registry.go) · [Engine 查找](../../internal/llm/agent.go#L1767)

| 业务 | 当前策略、旧配置和数据归属 | 后续留在 Host | 后续 Core Plugin 策略及所需权限 |
| --- | --- | --- | --- |
| 表情包 | OneBot 观察素材，`sticker.Stealer` 和汇总队列处理，`llm.Engine` 维护实例级发图节奏与宽限，工具选图。旧实例设置为 `STICKER_ACTIVITY`、`STICKER_ACTIVITY_MODE`、`ENABLE_STICKER_CONFIRM`，显式收集查 `ADMIN_QQ_IDS`。`sticker_entries`、`sticker_keywords` 按实例写 SQL，图片在实例 `sticker/`，观察按连接和会话。 | 可信素材访问、受限图片存储、模型路由/计费、主动回复限制、平台能力与 ACK。 | 收集、去重/选择策略、提示与频率、`send_sticker`/`steal_sticker`。需 `agent.plugin_context.modify`、`agent.tools.register`、受限素材读写；发送另需 `messages.send`。 |
| 记忆与反思 | Engine 编排召回、自动提取，`memory` 维护 Writer、Gateway、Reflector、Embeddings。旧配置含 `MEMORY_EXTRACT_BATCH_MIN/MAX`、`MEMORY_REFLECTION_TIMEOUT`、`ENABLE_EMBEDDING` 和 `GROUP_COMPACT_*`，模型走对应 workload。SQL `memory_entries` / `memory_tags` / `memory_merge_archives`、`memory_catalogs`、`group_profiles` / `group_members`、向量表及 `group_summaries`；区分实例、平台及 user/group scope。 | scope 授权、持久化与失败处理、模型调用与计费、会话边界和快照。 | 选取提取时机、召回排序/呈现、反思和工具策略。需工具注册、插件上下文、受限读、`agent.memory.write` 和受限工作负载模型调用。 |
| Skills | `skills.Store` 和管理接口维护启用状态，Engine 注入清单及激活内容，`tools.SkillTools` 编排激活、读和运行。SQL `skills` 按实例保存技能包，激活态属于会话及 epoch，运行文件属于沙箱。旧配置含 `DISABLED_TOOLS`、全局 `SANDBOX_ENABLED/BASE_URL/AUTH_TOKEN/SESSION_NAMESPACE/ALLOW_NETWORK`。 | 沙箱隔离、命名空间、配额、文件边界、取消和不可用时拒绝，宿主进程执行能力按 §8.4 保持未开放。 | 选择技能、构造提示、编排步骤。需工具注册、插件上下文、技能包受限读及受限沙箱请求，能力与 `process.exec` 分开审定。 |
| 主动感知与主动回复 | `llm.AwarenessService` 定时判断候选，OneBot 另做未唤醒群消息的主动回复条件。旧实例配置 `ENABLE_PROACTIVE_AWARENESS`、`PROACTIVE_AWARENESS_INTERVAL`、`*PROACTIVE_AWARENESS_*WHITELIST*` 和 `*PROACTIVE_AWARENESS_QUIET_HOURS*`，主动回复用 `ENABLE_PROACTIVE_REPLY`、`PROACTIVE_REPLY_PROBABILITY` / `PROACTIVE_REPLY_GROUP_PROBABILITIES` 与群白名单。感知候选和时钟为实例运行态，生效配置在 SQL `settings`，送达/会话沿用 Host 历史。 | 调度与会话排队、取消、访问控制、整批预检、平台交付和审查。 | 何时触发、选择目标上下文和提示。需受限任务调度和会话观察、插件上下文；需发送时另授 `messages.send`。 |
| 普通内置工具 | `balance_query` 读 `BALANCE_QUERY_CONFIG` 或模型端点凭据；历史工具读按实例、会话分区的 `chat_history` / `tool_history`；`actionscat` 读 `ACTIONSCAT_ENABLED/ENDPOINT/MANAGEMENT_TOKEN/DISPATCH_TOKEN`，动作/构建/制品归远端；共享旧开关为实例 SQL `DISABLED_TOOLS`。 | 工具调度、权限、凭据、查询 scope、受限网络，以及 `stay_silent` / `ban_user` / `time_sleep` 等 Run 控制；管理配置写入仍由 Host 持锁执行。 | 普通搜索、查询、外部集成的参数与业务编排。需工具注册；逐工具授受限查询或服务出口，凭据由 Host 使用，外部写权限单列。 |
| 平台工具、计划任务与子代理 | `send_message`、`qq_extend_messages`、`send_rich_image`、收件/图片工具使用可信 OneBot Run hooks；跨会话目标读 `QQ_EXTEND_MESSAGES_TARGET_GROUPS/USERS`，管理员读 `ADMIN_QQ_IDS`。`create_scheduled_task` 仅向符合条件的当前 QQ 管理员轮次开放，执行时复查相同条件；创建写实例 `scheduled_tasks`，到期认领由 worker 写 `scheduled_task_runs`。`use_subagent` 走独立 workload、受限工具和子任务状态，沙箱工作目录随会话/任务。 | 平台身份、目标授权、ACK、写入记录、任务/子代理生存期、限额和调度。 | 这些不是 §2.1 逐项指定的首批迁移策略。普通参数和编排可复用受控能力，至少分别审批交付、平台互动、调度和沙箱能力；计划任务显式授予的 MCP 只读工具仍单独校验。 |

SQL 实例配置通过 `instanceconfig.Store` 读取，表中键名沿用环境式命名。子系统的键列表以读取点为准。迁移时应保持已有实例/会话 scope 以及数据可导出/恢复，插件停用、卸载与删除数据分别处理。 [配置](../../internal/instanceconfig/config.go#L16) · [SQL schema](../../internal/storage/schema.go#L18) · [表情节奏](../../internal/llm/sticker_activity.go) · [Skills](../../internal/tools/skills.go) · [主动感知](../../internal/llm/awareness.go) · [计划任务](../../internal/instance/scheduled_tasks.go)

## 2. Runtime 初始化与资源所有者

| 顺序 | 当前初始化与所有者 | 停止、失败及重建 |
| --- | --- | --- |
| 1 | `cmd/app` 的 storage gateway 选择后端并打开 DB，移交 `instance.Manager`。Manager 读取全局 SQL Settings、建立共享安全 controller、恢复实例和删除状态，再建 billing client、全局 API 和 sandbox ConfigManager。 | Manager 结束日志流、关闭实例 MCP 和 Runtime，最后关闭 DB。沙箱联网策略由全局 ConfigManager 同步远端，启动同步失败记录警告，后续配置变动再重试。 |
| 2 | `buildFresh` 校验实例目录树、打开实例 SQL Settings；`managed` 持有实例 logger 和从 `mcp_servers` / `mcp_tool_policies` 加载的非活跃 Manager。 | MCP 配置/传输跨 Runtime 重建，启停通过 `SetRuntimeActive`，删除或 Manager Close 关闭。每个 `ServerRuntime` 负责 transport/session、catalog、连接代际、重启及回收。MCP 启用配置和已连接状态分开。 |
| 3 | `buildRuntime` 建持久化日志、校验配置/OneBot 连接配置、建 `Scope`，装配 Model Router 快照来源、usage store 和各 workload provider。共享 Controller 登记/移除该实例的 classifier provider。 | 禁用候选的 Scope 立即取消。构建失败 defer 只 `Cancel`/`Wait`。共享 Controller provider 映射和候选期间已做的装配由 Manager 生命周期处理，当前无统一逐资源回滚契约。 |
| 4 | Runtime 建 memory store/reader/writer、group manager、summary store、SessionManager 和 checkpoint 恢复、GroupCompactor、Gateway/Reflector、Skills store。 | 实例 DB 归 Manager；会话、缓存、提取/反思与 compactor timers 归本代 Runtime/Scope。Checkpoint 恢复不完整会告警，具体会话恢复故障会阻断 Run。 |
| 5 | 构建基础工具、按条件建实例 `DynamicBackend`，注入按实例划分的沙箱 namespace；组装 ActionsCat client、sticker store/queue、技能工具；工具复制到 Engine executor map。 | 远程 worker 不等同于本地进程。会话清理/容量回收按会话键处理，配置切换由 DynamicBackend 管；Runtime Stop 没有统一清扫外部 worker 的步骤。启用构建候选在此阶段已 `EnqueueUnsummarized`，应与发布后启动的 worker 区分。 |
| 6 | 装配 Engine、可选 Embeddings、工具与聊天归档，再注册持有 Engine 的工具和管理 API。建 OneBot Adapter 并注册到实例 dispatcher，追加计划任务、Awareness 与运行时说明工具。 | Adapter 拥有 WebSocket 连接、连接级观察/引用/ACK 等待；SessionManager 持有顺序 lane/epoch；重建时读取 SQL/检查点，热设置应用按现有换代/回滚规则。 |
| 7 | Manager 负责串行实例启停、发布 Runtime、更新 MCP active 和设置状态；成功后 `StartBackground` 每代一次，在 Scope 下启动 checkpoints、聊天归档、Embeddings、Awareness、任务 worker 和配置允许的 forward OneBot client。 | `Runtime.Stop` 先取消 Scope，关 storage usage、OneBot connections、group timers，再等 Scope。MCP 由 Manager 单独停用或关闭，禁用保留配置，实例删除另走备份/确认和数据清理。 |

[Storage gateway](../../cmd/app/storage_gateway.go) · [Manager 初始化](../../internal/instance/manager.go#L137) · [实例启停](../../internal/instance/manager.go#L567) · [设置热应用与回滚](../../internal/instance/sql_settings.go) · [Runtime 组装/关闭](../../internal/instance/runtime.go#L67) · [Scope](../../internal/runtimescope/scope.go) · [MCP](../../internal/mcp/manager.go)

## 3. Agent Run 关键路径

```text
OneBot 事件 → 连接/平台识别、入口访问与安全、唤醒、会话 lane + epoch
  → Adapter 建 RunContext、准备用户输入及可信素材/引用、送达回调
  → RunMessagesWithContext（会话恢复检查、访问控制、取消、固定路由快照、
      人设/记忆/Skills 上下文、账务状态）
  → runLoopWithResult（每个模型请求重建工具与临时指令，估算上下文）
    → 适用时预留额度 → Provider.Chat → 统计用量与结算
    ├─ 无调用：模型文本安全审查 → 静默 / 最终文本 / 错误
    └─ 有调用：结算门禁 → 截断整批门禁 → 主动回复整批预检 → 静默冲突检查
         → 逐项查取消/epoch、入参安全、当前执行器可用性
         → 可信 scope 的受限 running 归档 → 执行器（MCP 再查实时状态）
         → 原始结果归档 → 工具结果/待交付 payload 安全 → 交付/终止决策
         → 完成归档 → 工具结果配对，下一模型请求刷新工具
  → Adapter 处理最终发送/静默和结算回执，ACK 后按 epoch 提交相关历史
    → 群上下文维护、记忆提取入批、日志/统计
```

- `RunContext` 的 `ActorPlatform`、`ActorUserID`、`Owner`、`InstanceID`、`SessionID`、`Epoch`、分组及 hooks 来自调用方。OneBot 普通入口具有平台 mappers、可见素材和引用校验。`Engine.Run` / `RunMessages` 等直接入口可以缺少这些能力；不能从模型入参补齐可信身份。 [RunContext](../../internal/llm/run_context.go) · [OneBot RunContext 和 Hook](../../internal/adapter/onebot/ws_server.go#L1198) · [Run 准备](../../internal/llm/agent.go#L333)
- 模型工具每轮组合内置（`DISABLED_TOOLS` + availability）、MCP 有效工具，再过滤主动、临时会话与子代理入口；`send_message` 在主动回复/感知采用专用 Schema。当前保存的是该请求的 catalog 上下文，生产尚无 §4.3 的统一注册身份/不可变 Snapshot。内置分派查 map 与开关，构造器可能另外检查前置条件。MCP `LookupAdapter` 可能仍解析到旧名，`ServerRuntime.callTool` 在发远端 RPC 前检查退役、server/工具开关、catalog、连接及只读策略。 [每轮定义](../../internal/llm/agent.go#L1085) · [分派](../../internal/llm/agent.go#L1767) · [MCP 执行门禁](../../internal/mcp/server.go#L609)
- 贴纸配对、强制提及等待、子代理、主动感知和计划任务各有专门入口。配对走 `deliverStickerPair`，保持文本/贴纸组合的准备和交付检查；`time_sleep` 恢复时刷新 adapter 输入及上下文。子代理走独立执行循环、工具白名单、工作目录和账务，计划任务的 `RunScheduledAgent` 走另一个受限路径。 [配对](../../internal/llm/sticker_pair.go) · [等待](../../internal/llm/forced_sleep.go) · [子代理](../../internal/llm/subagent_run.go) · [计划任务](../../internal/instance/scheduled_tasks.go)

## 4. 工具定义、特殊语义与旧结果识别

本表枚举 `buildRuntime` 的生产入口、子代理单独注册和外部 MCP。`必`是模型 Schema 的 required，执行器的条件必填另记；链接指向 `Parameters()` 的构造来源，包含完整类型、描述、范围、默认值和附加字段规则。对照时应采集实际模型请求中的 Schema，因为主动策略与 Provider 协议还会改变请求的工具表示。 [注册顺序](../../internal/instance/runtime.go#L204) · [追加注册](../../internal/instance/runtime.go#L352) · [工具表示](../../internal/tools/tools.go#L59)

| 模型名 | 当前 Schema 摘要 | 暴露、执行与结果 |
| --- | --- | --- |
| `balance_query` | 空对象，拒绝额外字段。 [定义](../../internal/tools/balance_query.go) | 配置有效才广告；服务端决定请求和凭据，回传文本。 |
| `send_message` | 必 `messages`（含 `type`），可选 `use_frostagent_decoration`、`forcefully_avoid_separation`。消息类型为 plain/image/record/video/file/mention_user/quote/mention_specific，字段按类型校验。 [定义](../../internal/tools/send_message.go) | 基础发送以 `MessagePayload` 走 `SendHook`；符合条件的原生媒体可转 `PlatformActionPayload`。主动分支改为现有引用/感知各自 Schema，并再次检查当前会话和次数。 |
| `qq_extend_messages` | 必 `action`，可选 `capability/arguments`；发现入口说明各子操作参数。 [定义](../../internal/tools/qq.go) | `discover`、`read_forward`、`group_user_count/list/search`、`send`、`forward_bundle/message`、`poke`、`reaction`、`recall`。读/发现不等于发消息；写操作受 adapter、目标和观察 scope 校验。原 `qq` 禁用记录仍作用于新名称。 |
| `send_rich_image` | 必 `format`（markdown/svg）、`content`，可选 `theme`（light/dark）、`width`。 [定义](../../internal/tools/send_rich_image.go) | 沙箱渲染和配额检查后可能产生 `PlatformActionPayload`；可安全回显的失败摘要与内部原因分开。 |
| `stay_silent` | 空对象。 [定义](../../internal/tools/stay_silent.go) | 同响应必须独占；正常成功归档后静默，贴纸强制阶段可继续提示。独立助理静默标记也静默，嵌入文本的同形字符串保留。 |
| `time_sleep` | 必 `seconds`（正数），执行限制受 `TIME_SLEEP_TIMEOUT_SECONDS` 约束。 [定义](../../internal/tools/time_sleep.go) | 等待成功或预期 timeout 后刷新当前输入；强制等待可由可信 OneBot 条件在模型前触发。 |
| `ban_user` | 必 `reason`（执行器对空 reason 有默认值）。 [定义](../../internal/tools/ban_user.go) | Controller 存在时注册。可信 Actor 决定封禁对象；off 无副作用，mock 用 mock principal，主动拒绝；成功 sentinel 让 Engine 提前结束。 |
| `execute_command` | 必 `command`，可选 `cwd/timeout`。 [定义](../../internal/tools/execute_command.go) | DynamicBackend 存在时注册。仅在已隔离的会话沙箱执行；禁用或不可用返回错误/说明，stdout/stderr 有输出预算。 |
| `import_received_file` | 必 `ref`。 [定义](../../internal/tools/import_received_file.go) | 始终注册，当前提示中的 opaque ref、授权、配额与可用 sandbox 由 adapter 复查；普通文本结果。 |
| `actionscat` | 必 `action`，可选 `capability/arguments`。 `discover` 逐项返回原子操作 Schema。 [外层](../../internal/tools/actionscat.go) · [子操作](../../internal/tools/actionscat_tools.go) | `list_actions`、`run_action`、`get_run`、`create_action/version`、`build_version`、`get_build`、`list_builds`、`activate_build`、`deploy_action`、`create/list/delete_schedule`、`create/list/delete_matcher`。旧 `actionscat_*` 为内部路由/禁用键；管理操作查管理员，mock 副作用受限。 |
| `send_sticker` | `query/id` 均未声明 required，按确认模式决定条件必填。 [定义](../../internal/tools/sticker.go) | 关闭时返回说明。确认模式 `query` 返回候选并且无发送 payload，`id` 选图交付；其他模式直接搜索发送。贴纸配对和节奏在 Engine。 |
| `steal_sticker` | 可选 `message_id/sticker_index`，缺省从当前可信上下文选取。 [定义](../../internal/tools/steal_sticker.go) | 管理员、当前会话和连接观察范围；写入或更新贴纸并排队总结，返回普通 JSON。 |
| `load_skill`、`read_skill_resource`、`run_skill` | 共用 Schema，必 `name`，可选 `path/command/timeout`。读资源需要合法 `path`，运行需要命令。 [定义](../../internal/tools/skills.go) | 校验 enabled/revision 和会话 epoch；手动技能仅由用户入口激活。读限文本/大小，运行限沙箱资源、会话目录和时间。 |
| `search_chat_history`、`read_tool_history` | 分别必 `keywords`（可选 `match/after/before/limit`）、`read_target_ref_id`（可选 `offset/limit`）。 [聊天](../../internal/tools/chat_history.go) · [工具](../../internal/tools/tool_history.go) | 作用于可信 scope，受限工具归档的诊断/原文对模型遮蔽。临时会话可按现有授权读工具归档。 |
| `memory` | 必 `action`（write/search/list/reflect/set_member_name），可选 `user_id/scope/preferred_name/content/source_media/evidence/query/tags`；执行按 action 验证。 [定义](../../internal/tools/memory.go) | 用可信运行 scope、素材引用与权限；确认持久化的 write 设置 `MemoryWritten`，其他操作返回自身的读/反思/更新结果。主动批次仍受预检。 |
| `override_frostagent_config` | 必 `action/value/request`；`action` 是实例设置的固定枚举，`value` 字符串，`request` 须摘自当前消息。 [定义](../../internal/tools/override_config.go) | 可信管理员、非主动/临时等限制、写入锁后再验授权；支持追加人设、Bot 防循环、Awareness、ActionsCat 开关及贴纸积极度。 |
| `inspect_message_image` | 必 `message_id`，可选 `image_index`。 [定义](../../internal/tools/inspect_message_image.go) | 仅可信当前/已观察素材，按 Run 配额和模型路由；可以在受限主动回复使用；视觉结果仍受输出审查。 |
| `use_subagent` | 必 `tasks`，每项必 `agent/task`，可选 `context/files/resume_run_id`，`agent` 来自内置 profile 枚举。 [定义](../../internal/tools/subagent.go) | 不适用时从模型目录移除；提交受子代理运行策略/worker、取消和限额约束。子代理只获其 profile 准许的工具。 |
| `sandbox_read_file`、`sandbox_write_file` | 读必 `path`，可选 `max_bytes`；写必 `path/content`。 [定义](../../internal/tools/sandbox_files.go) | DynamicBackend 存在时单独注册在 `SubagentTools`；校验子代理工作目录、读写边界和限额。 |
| `create_scheduled_task` | 必 `name/kind/timezone/content`，可选 `cron/run_at/enabled`；`kind=message/agent`，时间规则由 service 校验。 [定义](../../internal/tools/scheduled_task.go#L18) | 工具可见性与 `ExecuteResult` 共用资格检查。可信 `RunContext` 须来自 OneBot 的真实普通 QQ 用户消息，有 `SessionID`，且 Actor 在实例有效的 `ADMIN_QQ_IDS` 列表中。mock、主动和临时会话均不满足资格。群聊目标取 `RouteScope.GroupID`，私聊取 `ActorUserID`。执行时资格不足返回受限结果，创建只写 `scheduled_tasks`。到期认领由 worker 写 `scheduled_task_runs`；执行须校验 revision、适用的 MCP 只读授权及平台确认。 [创建](../../internal/scheduledtasks/store.go#L98) · [认领](../../internal/scheduledtasks/worker.go#L173) |
| `get_frostagent_info` | 必 `section`（overview/model/features）。 [定义](../../internal/tools/frostagent_info.go) | 即时读取实例基本信息、当前路由和功能。`/tempchat -np` 隐藏人设身份。 |
| `mcp__<server>__<tool>` | MCP 远端 Schema，经 catalog 规范化；兼容名由 Manager 解析，保留内置名冲突规则。 [命名/Schema](../../internal/mcp/adapter.go) · [发现和查找](../../internal/mcp/manager.go#L524) | 连接、server/单工具策略决定模型可见性；执行再查实时状态。计划任务使用独立只读入口。 |

### 旧结果识别注册清单

| 实际注册或路径 | 当前结果识别 | 后续保留条件 |
| --- | --- | --- |
| 生产 `tools.Tool` 的全部内置注册，含 ActionsCat 路由、Skills 与子代理文件工具 | 都实现 `core.StructuredToolExecutor`。`Tool.ExecuteResult` 即便内部只实现了旧 `execute`/`executeContext`，也显式包成纯 `Content`；不会因为普通 JSON 包含 `messages` 就走兼容识别。`send_message`/`send_sticker` 显式设置 `MessagePayload`，`qq_extend_messages`/`send_rich_image` 显式设置适用的 `PlatformActionPayload`；`memory` 显式返回持久化结果。部分媒体的 `send_message` 也可走 `PlatformActionPayload`。 | 保留显式字段与 Host 校验。现有内置注册中没有发现依赖旧文本识别的执行器。 |
| 前台 MCP 动态 `ToolAdapter`，来源可定位到实例、ServerID、RemoteName | 仅实现旧执行接口，是当前生产中可到达文本识别的注册族。`FormatToolResult` 组合文本和 `StructuredContent`，如果合成结果恰为含非空 `messages` 的 JSON 对象，`executeToolResult` 会构造待发送 payload。能否实际送达仍取决于后续审查、Run 和 Hook。源码没有逐 MCP 工具的依赖声明或部署使用证据。`memory.write` 的旧字符串匹配要求精确工具名 `memory`，MCP 暴露名带命名空间。 | 默认作为外部数据。迁移前按实例导出 MCP 注册与工具策略，用测试会话复核实际依赖，再将确认依赖的旧注册逐项列入兼容范围；目前没有确认应保留的外部注册名单。保留时须绑定来源注册与有效调用，提交前再校验撤销、权限与 scope。 |
| 旧 `ToolExecutor` 测试夹具（`memory`、`send_sticker`、普通文本工具） | `executeToolResult` 在成功时识别精确 `memory` + `action=write` + `记忆已写入`，并对任何旧执行器检测 `messages` 形状。测试锁定旧字符串路径，夹具没有生产注册。 | 保留为旧兼容路径的对照用例；结构化执行器和新增外部来源不继承测试夹具的权限。 |
| `tools.Registry` 的 `Execute` / `GetExecutor`，计划任务 MCP 只读 path | 旧 Registry 返回字符串但当前 Runtime 未接入该对象。计划任务直接调用 `CallScheduledTool` 并消费文本，没有前台 `SendHook` 推断。 | 按不同入口各自验收，避免把旧 Registry 或计划任务结果接入前台隐式交付。 |

字段基线为 `Content`（模型结果，可能被过滤/截断或换成交付状态）、`MemoryWritten`（成功写入位；现有取消分支对已开始的 `memory.write` 保守标记，防重复提取）、`MessagePayload` / `PlatformActionPayload`（待提交）、`RawResult`（原始 MCP/protocol 结果，由回调采集）、`HistoryRestricted`（内部诊断与隐藏状态）、`HistoryRefID`（归档分配的引用）。`RawResult.isError` 参与限制可见性；归档按 `running → executed → complete` 推进，可取消的晚到输出保留受限原文，模型结果页只展示允许字段。 [结构](../../internal/core/tool_result.go) · [旧适配](../../internal/llm/tool_execution.go#L21) · [MCP 结果](../../internal/mcp/result.go) · [归档](../../internal/llm/tool_history.go#L67) · [兼容测试](../../internal/llm/tool_execution_test.go#L91)

## 5. 安全门禁与副作用提交点

| 阶段 | 当前检查、授权主体和失败行为 |
| --- | --- |
| 平台入口与 Run 准备 | OneBot 从事件和连接构建 Actor/目标、引用范围和会话 epoch。访问/锁定、安全和唤醒策略在相应入口生效，Engine 再执行 `securityAccess`。管理 API、OneBot 管理员和模型工具的授权分别检查。模态输入、工具参数、工具结果和最终模型文本有各自的安全入口；`off`/`simple`/`aggressive` 策略与日志语义沿用现有 Controller。 |
| 结算与截断 | 适用时先预留额度，再调用模型并结算用量。如果响应含工具与结算错误，前台直接结束，本批不得分派或建工具归档。带工具的截断响应整批跳过，保留可用文本和重试指令；无可见文本的截断按现有错误路径结束。临时会话不免除适用账务或主动预检。 |
| 主动整批预检 | Engine 在任何执行器前检查完整批次。允许的工具含静默、记忆和实现显式 opt-in 的工具，表情包仍拒绝；`send_message` 还受当前可引用消息或感知文本规则、批内/本轮次数限制。任一项拒绝则整批零执行。已有确认送达时终止追加发送并保留该次交付，否则静默。普通主动引用在包含成功送达的合法批次结束后结束 Run；主动感知保留继续下一请求的路径。 |
| 归档与执行前后 | 工具参数审查、取消/epoch 检查、实时查找在前。可信非 mock scope 且装配 ToolHistory 的非临时会话先持久化 `running`、`Restricted=true`，写失败不调用执行器并暂停真实 Scope。临时会话允许按权限读但不写工具归档。工具已启动的晚到结果可能进入受限归档，释放结果给模型及交付仍经过独立门禁。 |
| 工具结果和出站 | Engine 检查输出大小和工具结果，其中包括单独的 `MessagePayload` / `PlatformActionPayload`；过滤、拦截及相关故障可使结果保留受限。贴纸组合先分别准备和审查，再合为一次发送。QQ 扩展还检查平台支持、观察/目标、操作和管理员规则；普通消息 Hook 仍验证引用、格式及取消/epoch。 |

[OneBot 主入口](../../internal/adapter/onebot/adapter.go) · [安全实现](../../internal/llm/security_gate.go) · [结算、截断及整批门禁](../../internal/llm/agent.go#L1282) · [受限归档](../../internal/llm/tool_history.go#L20) · [贴纸配对](../../internal/llm/sticker_pair.go) · [工具交付](../../internal/llm/tool_execution.go#L104)

| 副作用 | 授权及执行者 | 确认、失败及审计 |
| --- | --- | --- |
| 普通 `send_message` / `send_sticker` | Engine 只在适用的审查与有效性检查后调用一次 `SendHook`。OneBot `sendHook` 解析、验证引用与 payload、组装平台消息，临近提交再查 Turn/epoch；平台发送只走这一条 Hook。 | OneBot `SendActionAndWait` 发送并等待对应 echo 的有效 ACK，成功才把公开聊天记录交给 `ChatHistory`。Hook 以 ACK ID 关联会话/消息引用并暂存本轮可见历史，回合收尾按 epoch 提交/去重。Engine 按成功更新计数、返回 `消息已发送` 并维护独立工具归档。拒绝/超时不产出成功记录，超时可能已对外生效，不自动重发。 |
| QQ 原生操作及 `send_rich_image` | Engine 的 `PlatformActionHook` 分支查运行资格/有效性，OneBot 再校验当前连接能力、来源/目标及跨会话 allowlist/admin。读取路径只返回数据。 | 成功及部分成功按各已确认 action 的结果记账；发送动作可逐项确认，跨会话记录归目的地。明确拒绝和未知结果分开，未知时停止并核对，不能把另一条发送当作确认。 |
| 记忆和配置写入 | `memory` 从 Run 取可信 scope，`Writer`/store 负责持久化；`override_frostagent_config` 在当前管理员请求及写锁下更新实例设置。 | 完成持久化才报告相应成功，`memory.write` 正常完成时以 `MemoryWritten` 让适用的 Adapter 跳过自动提取；取消路径保留另述的保守标记。工具和存储错误按现有 Ref_ID/归档暴露，磁盘或 DB 故障需核对状态。 |
| `ban_user` 与 `stay_silent` | 封禁工具从可信 Actor 写入 AccessStore 并关联审计，Engine 识别成功 sentinel。静默由 Engine 显式终止且整批独占。 | `ban_user` 当前按响应顺序执行，成功会阻止后续同批工具，已完成的前序操作不会撤销。失败走普通错误，off 模式不封禁。OneBot 对真实封禁按有效性和主动/系统唤醒条件处理拒绝通知，移除相关会话输入/群暂存；不把封禁或静默等同于会话重置。`stay_silent` 在混合批次中阻止所有工具后续请模型重选，正常独占成功结束；已确认送达仍保留。 |
| 文件、进程与计划任务 | sandbox.Backend 和 adapter 文件钩子控制会话/子代理可访问路径与外部沙箱调用；ActionsCat 远端操作受其客户端、管理权限和实例开关约束；计划任务工具在模型可见性与执行两处检查可信 OneBot QQ 管理员轮次，目标固定为当前会话。 | 文件/命令成功依赖实际远端操作，取消或错误可能留有已产生副作用；输出和诊断限额独立。创建成功以 `scheduled_tasks` 提交为准，`scheduled_task_runs` 由到期调度 worker 认领时创建。到期重新校验目标、revision、适用的只读能力和发送结果。已发出但结果未知的操作需要先核对平台或服务状态。 |

这里的 `SendHook` 兼容接缝是完整交付入口。后续的统一分派、提交服务及收尾阶段应消费这一结果，保持一次平台发送和一份相应成功记录；可见聊天归档、会话历史和内部工具调用归档仍分别承担原职责。后续还须在提交点绑定实际注册 ID、owner、generation、有效调用，复查授权撤销、scope、取消与 epoch；P0 所列 Go 检查没有这套通用注册身份。 [OneBot Hook](../../internal/adapter/onebot/ws_server.go#L1198) · [ACK 与聊天归档](../../internal/adapter/onebot/reply_context.go#L65) · [会话历史归并](../../internal/llm/public_replies.go) · [控制分支](../../internal/llm/agent.go#L1515) · [后续契约](general_design.md#52-副作用提交规则)

## 6. 黄金与回归验证

每个迁移项从基线和候选各采集同一份固定输入的模型请求及结果。保留当前模型名及工具名/完整 Schema、规范化错误和 Ref_ID 的关联、执行次数、可见副作用、实际扣费、会话与归档、epoch/取消、失败恢复。比较时只归一化随机 ID、时间和等价 JSON 对象键序；保留调用顺序、涉及哪次调用与每个计数。测试命令从仓库根运行，干净工作树先 `buf generate` 生成未跟踪的 Go protobuf。

| 验收点 | 已有/本次基线 | 未覆盖项及具体复核 |
| --- | --- | --- |
| 单 Run MCP 热禁用、执行检查、工具可见性 | `TestAgentLoopMCPIntegration_ServerHotDisableAndDoubleCheck` 先见定义后关闭 server、首响应仍调用、远端执行次数为零、次请求关联禁用结果且工具消失。catalog 并发更新、生命周期和单工具双检已有组件测试。 [前台](../../internal/llm/agent_mcp_test.go) · [MCP 组件](../../internal/mcp/mcp_test.go) | 用下面 A 复核单工具禁用的前台跨请求和 Schema。现有组件测试不能覆盖未来注册撤销与插件 reload。 |
| 结算、截断、归档 | `TestAgent_BillingReservationAndCommit` 检查预留与扣费；`TestAgent_BillingCommitFailurePreventsToolBatch` 实际让 commit 失败，验证 executor 和归档均为零；`TestDialogueTruncatedToolBatchIsNotDispatched` 检查截断；`TestToolHistoryStorageFailureDoesNotExecuteTool` 检查 DB 失败阻止执行，`TestToolHistoryInterruptedExecutionRetainsLateOriginal` 在执行器挂起时读取已落库的唯一受限 `running` 记录，并在取消后核对晚到原文仍受限；`TestTempChatReadsToolHistoryButNeverArchives` 覆盖临时读取。 [计费](../../internal/llm/agent_billing_test.go) · [截断](../../internal/llm/subagent_round9_test.go#L20) · [归档](../../internal/llm/tool_history_test.go) · [临时会话](../../internal/llm/tempchat_test.go#L265) | 仍缺同一真实临时会话入口串联结算、整批门禁和零归档的组合。用下面 B 对照，另保留正常采集及故障时的计数。 |
| 主动回复与终止策略 | `TestProactiveSpecificReplyBatchPreflight`、`TestProactiveSpecificReplyBatchAllowsMemoryAndReply`、`TestProactiveSpecificReplyWaitsForACKAndCompletesAtIterationLimit`；`TestBanUserToolLoopShortCircuitAndCancelBatch`、`TestStaySilentAfterReadOnlyToolEndsRunSilently` 和 OneBot epoch 失效测试。 [主动批次](../../internal/tools/specific_reply_test.go) · [封禁](../../internal/llm/ban_user_loop_test.go) · [静默](../../internal/llm/stay_silent_after_tool_test.go) · [epoch](../../internal/adapter/onebot/admin_command_test.go#L502) | 对旧插件兼容仍须验证相同工具顺序、终止后的历史与 scope。手工脚本在一轮的不同响应分别安排先 ACK 后禁用批次、整批失败、已开始/后续未开始工具，见 B。 |
| `send_message` 从 Hook 到 ACK | `TestOneBotSendHookCommitsOnceAfterACK` 走真实 WebSocket 与 SQL recorder，检查恰好一次平台发送，ACK 前零成功引用/公开归档/会话回复，成功时三处各一份，拒绝和超时均为零。已有三个 `TestWS_SendMessage_ACK*` 检查模型可见的成功/失败结果。 [完整路径](../../internal/adapter/onebot/chat_history_test.go) · [模型结果](../../internal/adapter/onebot/ws_server_test.go#L3320) | 普通单条私聊是这条基线的范围。群引用、贴纸配对、跨会话媒体、前向连接及真实平台厂商差异分别核对，不由该测试推断。 |
| 旧结果兼容、权限与数据 | `TestLegacyMemoryAndMessageResultsRemainCompatible`、`TestOrdinaryToolJSONDoesNotBecomeMessagePayload`、`TestStructuredPayloadIsInspectedAndFilteredBeforeDelivery`、`TestQQPlatformActionsPassSecurityAndRunGates`、`TestMemoryResultReportsOnlyCompletedDurableWrite`。另有 Admin、Skills epoch、沙箱隔离和工具错误可见性用例。 [旧/结构化](../../internal/llm/tool_execution_test.go) · [内置结果](../../internal/tools/result_test.go) · [安全](../../internal/llm/security_gate_test.go) · [权限](../../internal/tools/override_config_test.go) · [隔离](../../internal/tools/execute_command_test.go) | 没有实际部署的 MCP 注册兼容清单，也没有全工具 Schema 黄金快照。用 A、C 补证据。新外部结果只作为数据、显式兼容来源、generation 与并发 scope 隔离是后续验收项。 |
| 表情、Skills、主动感知及普通查询 | `TestSendStickerConfirmationMode`、`TestStickerPairFailureDoesNotSendText`、`TestSkillToolsLoadResourceAndRejectDisabledOrManualOnly`、`TestSkillActivationRejectsStaleSessionEpoch`、`TestAwarenessOneBotNativeMentionAndACK`、`TestAwarenessQuietHoursBlockTriggerAndLateReplies`、`TestBalanceQueryModelRoundTripNeverExposesRequestMaterial`。 [表情](../../internal/tools/sticker_test.go) · [Skills](../../internal/tools/skills_test.go) · [感知交付](../../internal/adapter/onebot/awareness_test.go) · [余额查询](../../internal/tools/balance_query_test.go) | 迁移前固定素材候选、技能 revision、感知时钟与查询端点的合成响应，各比较正常、禁用及失败样本；按 A 记录模型可见 Schema，按 D 记录重启后的持久化及运行态变化。 |
| 实例、计划任务和外部进程 | `TestLifecycleBusyBackendAndAutostart`、`TestSQLSettingsDraftRuntimeFailureRestoresGlobalScope`、`TestMCPIsIsolatedPerInstanceAndHasNoRootEndpoint` 与下游包测试。 [实例](../../internal/instance/manager_test.go) · [设置回滚](../../internal/instance/settings_draft_test.go) · [计划任务](../../internal/scheduledtasks) · [沙箱](../../internal/sandbox) | 无覆盖所有构造步骤的逐资源故障注入，也未接真实 sandbox/厂商。用 D 验证禁用/重启、失败复原与实例隔离。 |

### 手工复核步骤

A. **工具目录及单工具热禁用。** 在隔离实例使用本地脚本化模型、MCP fixture 和模拟 OneBot 对端，可将 `agent_mcp_test.go` 的 in-memory MCP fixture 接到测试模型回调。先启用同一 MCP server 的两个无副作用工具，分别返回固定文本；发起一轮并暂停首响应，在已捕获的 `core.ChatRequest.Tools` 中保存两条定义。只禁用其中一个工具（MCP 页面或 `Manager.SetToolEnabled`），再返回调用该工具的首响应。检查被禁用工具远端计数为零，有配对拒绝结果，次请求只保留仍启用的兄弟工具。对内置、主动引用、感知、临时、子代理各使用一个固定输入，分别抓包保存 `Tools` 中的 `name/description/parameters`；迁移后使用同一组输入重跑，再逐个比较。 [现有夹具](../../internal/llm/agent_mcp_test.go) · [工具 Schema 转接](../../internal/core/types.go)

B. **结算、临时会话与主动批次。** 使用临时 DB、脚本化模型和模拟计费端点，记录每次 reserve/commit、工具调用计数、`SELECT COUNT(*) FROM tool_history` 及出站 action。用 `RunMessagesWithContext` 的非 mock 可信 Actor 和 `TempChat` 重放 `TestAgent_BillingCommitFailurePreventsToolBatch` 的失败响应，预期有 commit、零执行、零归档；让 commit 成功后重放同一允许的读工具，预期执行一次且仍零归档。另用主动群引用 fixture，将允许的引用发送与禁止的 `ban_user` 放在同一响应中，检查零发送、零持久化及静默；对照运行普通主动引用，确认合法批次 ACK 后直接结束这一 Run；另用主动感知 fixture，先 ACK 一条合法当前会话文本，再让次请求返回含禁止工具的批次，检查已确认消息仍只有一份，后续批次零执行和零发送。 [前台账务夹具](../../internal/llm/agent_billing_test.go) · [主动批次及引用 fixture](../../internal/tools/specific_reply_test.go)

C. **确认旧 MCP 结果依赖。** 从隔离复制的实例列出 MCP server、remote 工具和启用/只读策略，按实例和注册保存清单。对每个疑似靠旧结果发送的工具，仅用模拟 OneBot 与合成数据重放历史调用，保存原始 MCP envelope、最终 `Content`、被检查的 payload、实际 wire 计数和 ACK 结果。正对照给已知惰性工具返回 `{"messages":[{"type":"plain","text":"fixture"}]}`，另用普通文本及含相同字段的内置结构化 `Content` 为对照。将「旧路径可识别」与「有业务证据要求继续兼容」分别记在注册上。后续用相同输入对比，未授兼容的来源应始终零宿主消息/平台操作；已授权来源应覆盖双实例、双会话并发和提交前撤销。 [结果适配](../../internal/llm/tool_execution.go) · [原始 MCP envelope](../../internal/mcp/server.go#L609)

D. **资源换代与失败恢复。** 在隔离目录建立两个实例，分别接模拟 OneBot/MCP，开启可观察的后台 worker 并保存实例配置、连接计数、工具目录和会话历史。停用 A，并对发出的最后一条消息暂缓 ACK。观察 A 的连接关闭、待交付调用终止、MCP 变为不可用，同时 B 完成一次对话。恢复 A 后核对旧设置和历史可读、工具目录和 ACK 归属正确。 [隔离与生命周期用例](../../internal/instance/manager_test.go) · [Runtime 资源](../../internal/instance/runtime.go#L530)

1. **设置预检。** 在测试实例的设置草稿中同时提交 `ONEBOT_WS_MODE=forward` 和无效的 `ONEBOT_WS_URL`。预期 `validateConnectionChanges` 拒绝草稿，设置和现有连接仍有效。语法合法但不可达的 URL 可以通过此检查，拨号由发布后启动的 forward worker 执行。 [草稿验证](../../internal/service/settings/service.go#L803) · [连接预检](../../internal/service/settings/connections.go#L36) · [发布后启动](../../internal/instance/runtime.go#L530)
2. **构建故障与设置恢复。** 运行 `go test ./internal/instance -run '^TestSQLSettingsDraftRuntimeFailureRestoresGlobalScope$' -count=1`。该测试包装 `m.buildRuntime`，在候选配置读到合法的 `AGENT_MAX_ITERATIONS=42` 时返回合成错误，其余调用委托给原 builder。草稿同时更新 `CONTROL_TOKEN`；现有断言只检查应用失败和实例、全局设置恢复。 [构建故障注入](../../internal/instance/settings_draft_test.go#L653) · [回滚路径](../../internal/instance/sql_settings.go#L210)
3. **观察 worker 恢复。** 临时扩展上述构建故障 fixture。复用 `TestSQLConnectionModesFollowInstanceLifecycle` 的模拟 WebSocket 对端，给 A 配置合法 forward URL，启用 A 并等待初始连接后再安装故障注入。应用草稿后依次等待旧连接断开和恢复配置的 Runtime 连回原对端，确认旧 Scope 已取消、当前 Runtime 已换代、对端当前只有一个 A 连接，并通过该连接完成一次消息和 ACK。记录故障条件命中次数、回滚 builder 读到的设置值，以及连接断开和重新建立的顺序。这一步观察 forward worker，其余后台资源仍需各自的恢复证据。 [模拟连接夹具](../../internal/instance/connections_test.go#L18) · [候选发布前检查](../../internal/instance/connections_test.go#L276)

P0 回滚只涉及本文、索引链接及新增/强化的回归用例。跨实例注册撤销、插件 generation、兼容 Adapter 授权和真实外部集成的验证留在相应迁移阶段。

## 7. P1 迁移与回滚（不改写上述 P0 基线）

- **契约与所有权。** `core.ToolBinding` 只组合原 `Tool` 定义和 `ToolExecutor(context.Context, ToolCall)`，模型 ID/参数不是授权。`internal/toolruntime` 的每个 Registry 归一代 Engine 所有；同名注册失败，不覆盖。`Handle.Dispose` 只撤销本实例中的该次登记。内置保留原名称，MCP 沿用 `SanitizeExposedToolName` 和原配置，预留 `plugin__<namespace>__<tool>`，不启用插件。注册校验对象 Schema、嵌套类型与引用，不加载远程引用；描述上限 64 KiB，Schema 上限 256 KiB，子 Schema 深度上限 64。内置登记失败中止构建；外部无效定义隔离并记日志。参数保留原始串，沿用各工具解析、MCP 对象解码、业务校验和安全审查，不把 Schema 当成权限。
- **请求与分派。** `buildRuntime` 收集完整列表后 `InstallTools` 一次，旧 map 留给管理卡片和显式构造旧 Engine 的调用方；已安装实例不从 map 回退。对话、子代理每次发模型请求都重取独立快照，按主动/临时/工具开关、子代理 profile 和沙箱条件过滤。模型收到的定义是深复制。执行在原有结算、截断、整批预检与受限 running 归档之后，在 worker 里复查请求身份、注册、配置、授权、取消和 epoch。旧请求不能调用新加入或替换的工具。`memory`、封禁、文件等同步操作仍由可信 Go 工具执行及校验；不承诺撤销已经获准发出的外部操作。消息/平台操作只在检查结果后、进入原 Hook 前消费一次待交付许可；贴纸配对要求两项都有效，仍只执行一次 Hook。确认、引用、失败/超时和历史归属见 §5。
- **MCP 兼容边界。** 前台每次请求更新 `mcp.Directory`；Manager、服务器对象、连接代际、目录版本和单工具策略在实际 RPC 准入再核对。重新同步目录（即使描述未变）、同名换代或禁用后重启都可能拒绝在途旧响应；下一次请求刷新。重复 remote 名整组不提供，包括已授权的计划任务；计划任务仍用专用只读校验而非前台分派。MCP 原文与 `isError`/受限状态仍归档。外部文本或结构化数据中的 `messages`、记忆标记、平台操作等均不授权，不自动发消息。只有旧宿主 Facade 的内置 `memory`、`send_message`、`send_sticker` 字符串夹具保留各自的识别；新注册无此例外。
- **部署影响。** 仓库内核对了 `internal/mcp/config.go`、SQL `mcp_servers` / `mcp_tool_policies`、工具调用入口、计划任务和现有文档；未发现依赖隐式交付的部署注册清单。没有导出或核验现场数据库、连接或真实历史，不据此断言没有用户依赖。依赖旧 JSON 隐式发送的实例会失去该副作用。上线前按 §6 C 在隔离副本核验；需要发消息时由宿主另行发起明确授权的原生工具调用，不能按内容形状恢复外部权限。没有已批准的逐注册兼容名单。
- **验证与回滚。** `go test ./internal/core ./internal/toolruntime ./internal/mcp ./internal/llm ./internal/tools ./internal/instance ./internal/adapter/onebot ./internal/scheduledtasks`；并发另跑 `go test -race ./internal/toolruntime ./internal/mcp` 及 llm/OneBot 的 `TestInstalled*`、`TestAgentLoopMCPIntegration*`、`TestToolRequest*`、`TestOneBotSendHookCommitsOnceAfterACK`。无数据库迁移、配置改名或新持久化格式。回滚先暂停入口、排空或取消当前 Run，核对 ACK/未知外部操作，避免重放；部署上一个已验证的 P0 二进制并重建 Runtime。回滚会恢复旧 MCP 文本识别，须先禁用未经审计的相关 MCP 注册。代码回退可先撤销生产切换，再逆序撤销 P1 Adapter、Registry 和契约，保留并行文档更新及独立 shutdown 修复。

## 8. P2 前台 Agent 执行边界与回滚

在已验收 P1 `ea6b80ba` 上，`320b9f41` 先用原循环锁定门禁，`4bad4036` 将前台 `Run`、`RunMessages`、`RunMessagesWithContext` 等共用的 `runLoopWithResult` 切换到 [agent.Engine.Run](../../internal/agent/engine.go)。没有并行运行两份循环，也没有引入开关、配置项、迁移或新的存储格式。原 `llm.Engine` 仍是 Host 装配与调用方的兼容入口，不是新的依赖隔离边界。子代理、计划任务和直接处理入站贴纸的专用路径不改用前台循环；不涉及 P3 装配。

| 边界 | 迁移后的职责 |
| --- | --- |
| `internal/agent` | 每次 Run 单独持有预算、Usage、记忆写入位和主动回复已送达位。每轮重新准备请求；先判结算，再判截断，随后整批预检、静默独占检查、顺序分派并按原 ID 配对结果。封闭决策区分继续、完成、静默、封禁、取消、失败和耗尽，工具数据不能自行指示终止。截断工具批次不重放调用或签名，改为文本和重试提示；只有策略重试可扩充预算。 |
| [Host 入口与收尾](../../internal/llm/dialogue_run.go) | 每次调用单独构造 `dialogueRun`，沿用可信上下文、固定路由和技能激活。映射 `AgentRunResult`；普通耗尽仍给错误文本，主动耗尽仍静默并返回错误。收尾只保存请求私有、已补齐工具配对的检查点，合并记忆位、等待适用的账务结果，最后复核取消。不能代替 Adapter 再次发送或提交公开历史。 |
| [模型网关](../../internal/llm/dialogue_model.go) | 复用 `core.LLMProvider.Chat` 和 `chatAndSettle`，沿用 Token 预估、额度预留、原始请求追踪和独立 worker 的结算/释放。网关区分模型调用错误与结算错误；不新建供应商协议。现有前台 `Chat` 返回聚合响应（含工具、Usage、截断、ProviderState），协议流式解析仍属 Provider。 |
| [策略与 Hooks](../../internal/llm/dialogue_policy.go) | Host 负责访问、取消和 epoch，保留首次强制等待及恢复后再检查、提示刷新、临时会话限制、附件、审查与贴纸宽限。`Prepare` 将同一模型请求的定义和绑定分派器一并交给核心；主动感知可在确认后继续，普通主动引用完成合法批次即结束。 |
| [工具分派与提交](../../internal/llm/dialogue_dispatch.go) | 使用 P1 原请求快照和调用许可。按原顺序检查主动整批、逐项 epoch 与入参，写受限 `running` 后才可启动执行器；结果、待交付 payload 和投递返回文本仍分别审查。贴纸配对保留两条工具记录和一次 Hook；`SendHook` 仍独占平台 ACK 和送达历史。临时会话仅豁免新增归档，不豁免计费、截断或主动批次门禁。 |

**依赖与验证。** `go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/agent` 的非标准库闭包仅 `internal/core` 和 `internal/agent` 自身；不含 `llm`、平台、Provider 实现、MCP、Sandbox、SQL、JS。独立 [fake 测试](../../internal/agent/engine_test.go) 覆盖决策、批次、配对、取消、重试上限和 Usage；[前台组合回归](../../internal/llm/dialogue_gates_test.go) 通过安装工具、模拟账务端点和真实工具归档验证 §6 B 的组合，以及已确认后拒绝、静默/封禁/耗尽的私有历史、记忆写入位和累计 Usage。

生成 Go/Web protobuf、构建 Web 嵌入资源后，`go test -count=1 ./...` 通过；`go test -race -count=1` 分包覆盖 `internal/{agent,core,llm,tools,adapter/onebot,toolruntime,mcp}`，包括原 OneBot ACK、MCP 热禁用、会话注入和晚到结算回归。`go build ./...`、`go vet ./...`、变更 Go 文件 `gofmt -l` 和 `git diff --check` 通过。未接真实厂商、平台或生产数据库。

**回滚。** 暂停新入口，排空或取消在途 Run，核对未决预留和未知 ACK，不自动重放。部署 `ea6b80ba` 的 P1 二进制、重建 Runtime 后恢复入口；代码回退可单独撤销 P2 生产切换，保留先行回归测试和 P1 的注册/授权边界。无需转换数据或回退 P1 的 MCP 安全行为。

## 9. P3 内置 Runtime 模块与换代

**边界。** 以 `32edcae3` 为 P2 基线。`86464985` 先引入[构造与回滚契约](../../internal/instance/runtime_modules.go)，`e04beb9d` 将 [buildRuntime](../../internal/instance/runtime.go) 切换到 Host 显式列出的编译期 Go 模块。按已选 Option A，不动态装载原生模块，不引入 DI 容器、事件总线或 JS。P1 `InstallTools` 和 P2 前台执行入口不变；不增改配置、Schema、存储格式或迁移。

- **构造。** 按声明顺序遍历依赖，预检重名、缺项和环；每代独立的 `RuntimeDependencies` 传入借用的 Manager 资源、Scope 和已校验的服务。模块只返回 `RuntimeContribution`，不往既有 Engine 上写字段。服务槽位唯一，HTTP 路由在私有 mux 检查冲突；普通与子代理工具合并后交 P1 一次校验、安装。Host 最后连接 StorageUsage、Awareness 和实例 dispatcher。参见[路由、记忆、会话和引擎](../../internal/instance/runtime_agent.go)、[工具和贴纸](../../internal/instance/runtime_tools.go)、[管理 API、平台和计划任务](../../internal/instance/runtime_handlers.go)。
- **发布。** 模块 Active 只表示已装配，不能启动 worker。Manager 仍持有实例操作锁、SQL 设置、发布和 MCP 激活；逆向 WebSocket 可读该代前在发布锁内登记 classifier。成功后 `StartBackground` 每代一次，通过 Scope 启动会话清理、贴纸摘要与启动积压扫描、检查点、历史、Embeddings、Awareness、计划任务和正向连接。禁用实例保留管理接口、零 StartedAt 和已取消 Scope。设置热写、会话移交及失败恢复沿用 [SQL 换代逻辑](../../internal/instance/sql_settings.go)。
- **释放。** 构造失败也必须返回本模块已取得的清理项。失败与 Stop 共用一次性 Close：先取消准入，再逆序释放各模块及其资源（usage → OneBot → compactor 定时器），记录单项失败并继续，最后等待 Scope。Runtime 在排空后按 classifier 指针撤销本代登记，不能按实例 ID 误删后继。DB、MCP、日志、共享安全控制器和沙箱配置不归候选关闭；不把会话检查点销毁或外部沙箱清扫塞入 Stop。

**故障验证。** [模块测试](../../internal/instance/runtime_modules_test.go) 覆盖预检、顺序、状态、重复服务/工具、冲突路由、带类型 nil、清理错误及并发 Close。[真实换代测试](../../internal/instance/runtime_generation_test.go) 在每个内置构造完成后逐一注入错误，并使最终 P1 安装失败；验证逆序释放、共享资源和当前代不受影响。候选上等待空闲 Scope 的断言还发现旧 `NewSessionManager` 隐式启动清理协程，现与贴纸一样使用惰性构造，原独立调用方仍沿用即时启动。另覆盖首次启动与 Stop 竞争、旧代延迟排空、MCP 激活失败撤销已发布 classifier、待摘要贴纸只在成功发布后处理。

§6 D 的自动化路径使用临时 SQLite 和两个本地正向 OneBot 对端。A 暂缓 ACK，在合法草稿触发的真实构造末尾注入失败；B 同时完成一次确认发送。检查旧调用终止、失败代取消、实例及全局设置复原、A 新代唯一存活连接可收 ACK，B 无重拨。现有两级回滚可能短暂发布中间 fallback，不把“最终唯一连接”误解成“期间只允许一次拨号”。

**复验。** 生成 Go/Web protobuf 并构建 Web 嵌入资源后，运行 `go test -count=1 ./...`、`go test -race -count=1 ./internal/instance ./internal/runtimescope ./internal/llm ./internal/security ./internal/sticker`。快速复验用 `go test -race -count=2 ./internal/instance -run '^TestRuntimeModule'`。构建与静态检查另跑 `go build ./...`、`go vet ./...`、变更 Go 文件 `gofmt -l` 和 `git diff --check`。

**风险与回滚。** 未模拟真实厂商、远程沙箱进程、生产数据库或每种磁盘/网络中断。回退时暂停入口，取消或排空在途操作，核对计费、未确认 ACK 和外部任务，不自动重放。部署 P2 `32edcae3` 并重建实例；代码按 P3 提交逆序回退，保留 P1/P2。无需转换持久化数据。旧版本会恢复构造期登记 classifier、启动会话清理及贴纸摘要的时机。

## 10. P4 前台同步能力与异步观察

**边界。** 以 P3 `f387e138` 为基线。按已批准的 Option A，`bd25f728` 新增[进程内观察服务](../../internal/observation/bus.go)，`f3c20750` 将无宿主值的取消链连接到 Scope，`73d8c881` 接入 [Builder](../../internal/instance/runtime_modules.go) 和[前台服务](../../internal/llm/tool_execution.go)。工具调用和消息交付仍由每次 Run 的 `dialogueServices` 同步请求；策略、结算、截断、批次预检、入参/结果审查、受限归档、取消、epoch 和授权复查均沿用 P1/P2。事件无回复、不能授权或触发交付、重试、归档、计费。`llm.Engine` 兼容入口保留，未装配观察能力的独立 Engine 不启动后台工作。`internal/agent` 非标准库依赖仍仅 `internal/core` 和自身。无 P5 Adapter 重构、JS、Bridge、外部订阅入口、权限系统、进程能力或数据迁移。

| 事件 | 触发点与限制 |
| --- | --- |
| `agent.run.started` / `agent.run.completed` | 进入 [runLoopWithResult](../../internal/llm/dialogue_run.go) 及其收尾末尾（私有检查点、适用的账务等待、最终取消复核后）。包含循环内的路由失败、静默、封禁、耗尽和取消；进入循环前的拒绝不算 Run。完成不是平台送达或整轮业务成功。 |
| `tool.invoked` / `tool.completed` | [P1 Invocation](../../internal/toolruntime/dispatch.go) 在执行 worker 内通过最后一次检查后、注册执行器实际调用前及退出时。覆盖前台模型工具、配对两项、后端强制等待；未获准调用、仅返回可用性诊断或门禁阻止的批次不报执行。观察的是宿主执行器，不代表下游 RPC、持久化或交付成功。 |
| `message.sent` | 以**实际确认的平台消息**为单位。前台工具经一次性许可进入 `SendHook` 后，按确认契约返回 nil 发一次（配对合并也只有一次）；`PlatformActionHook` 只按可信 `MessagesSent` 计数，包括跨会话投递和 `Failed` 之前的已确认部分，不按结果文本、链内元素或尝试数推断。[OneBot 最终回复](../../internal/adapter/onebot/ws_server.go) 的普通文本、分段、结构化及原生媒体，以及[主动感知最终回复](../../internal/llm/awareness.go) 在原确认点逐条观察。拒绝、超时、未发送的后缀、撤回等非发送动作及 mock 均不记成功。发送、引用、计数与历史仍由原路径负责。 |

**Run 后的确认。** `agent.run.completed` 表示前台循环收尾，不等待 Adapter 最终发送；最终回复的 `message.sent` 允许排在它之后。`AgentRunResult` 仅以私有、不可序列化的关联值保留本代和本 Run 的随机标识，不保存发布者、回调、Engine 或 Bus。只有原代 Host 能借它在既有确认点关联事件，不把它放进模型、工具上下文或订阅者 DTO。没有扩大为通用平台拦截器：独立后台发送、直接系统通知及另行补发的账单回执不在观察范围。

**数据与顺序。** [v1 DTO](../../internal/observation/event.go) 按值复制，只含事件 ID、类型、Scope 实例、Unix 毫秒、版本、Host 随机生成的 Run 关联 ID、固定来源类别和最小 payload（工具调用关联 ID、可选 `returnedError`）。错误位描述本地返回错误或工具异常退出，不解析原始结果判定业务成功。调用者自述的 ID、工具名、正文、参数、原始结果、Actor、会话、密钥、授权句柄均不传播。每代随机前缀加单调序号构成事件 ID；同次广播对各订阅 ID 相同。每订阅按成功入队顺序串行，回调前推进已消费序号，重复或更早的同代投递跳过，失败也不重试。不同订阅不互等，不承诺全局完成顺序。Run 取消时已经准入的执行器或交付可晚于 Run 收尾返回，不因此重放；旧代关闭后不再投递。

**所有权与失败。** 每实例每代独立 Bus，Builder 按编译期模块名绑定只订阅的 `Feed`，发布能力单独交给 Host。没有默认业务监听器或后台空转消费者。候选仅登记，成功激活 `StartBackground` 后才通过 `Scope.Go` 运行；激活前不投递，禁用与失败候选不启动。每代最多 64 个订阅 worker（含退出中），每订阅缓冲 64 条，满则丢新，`Handle.Dropped()` 即时可查，消费时汇总告警。错误与 panic 仅通过窄 `Logger.Warn` 记录模块和固定故障类别、事件类型，不格式化异常值。事件不持久化、无补发，不可用作审计账本。`Dispose` 精确幂等，可自撤销；与 Close 一样不等待自身。仅已准入的回调可继续，待处理队列丢弃。回调上下文仅继承生命周期取消，不带 Scope 或请求权限。直接取消 Scope、回滚和 Stop 均能通知回调，P3 最终等待 worker 退出。受信 Go 回调必须配合取消；无法抢占忽略取消的代码。子代理内部循环、计划任务、入站贴纸专用处理不在本次范围。

**复验。** [队列并发与幂等](../../internal/observation/bus_test.go)、[前台授权与重放](../../internal/llm/dialogue_observation_test.go)、[组合门禁](../../internal/llm/dialogue_gates_test.go)、[真实构建和换代](../../internal/instance/runtime_observation_test.go)、[本地 OneBot WebSocket ACK](../../internal/adapter/onebot/chat_history_test.go) 覆盖慢监听、脱敏、撤销、仅 Scope 取消、隔离、伪造、MCP 热撤销、配对和成功/拒绝/超时确认；另以 [QQ 工具与原生媒体](../../internal/adapter/onebot/qq_integration_test.go)、[分段最终回复](../../internal/adapter/onebot/segmented_reply_test.go) 和[主动感知](../../internal/adapter/onebot/awareness_segments_test.go) 核对部分成功、撤回、同 Run 关联和不重复。生成 protobuf、离线安装依赖并构建 Web 后，执行 `go test -count=1 ./...`、`go test -race -count=1 ./internal/observation/... ./internal/runtimescope ./internal/toolruntime ./internal/agent ./internal/mcp ./internal/llm ./internal/instance ./internal/adapter/onebot -timeout 300s`，并重复关键 `-race` 用例。另执行 `go build ./...`、`go vet ./...`、变更 Go 文件 `gofmt -l`、`git diff --check`。未对接真实厂商、生产数据库和线上平台。

**回滚。** 暂停入口，取消或排空前台工作，核对未决计费与未知 ACK，不从观察数据重放操作。部署 P3 `f387e138` 并重建实例。代码先撤销媒体工具和最终回复确认观察及关联值，再撤销前台和 Builder 接入，最后逆序撤销订阅生命周期、并发门禁增量和观察服务。只回退确认观察不会改变投递或历史，但会恢复媒体与最终回复漏报。队列随代释放，无事件存储、配置或 Schema 需要转换。

## 11. P5 Adapter 边界与回滚

以 P4 `08cb4fd0` 为基线。`4864776b` 明确确认投递契约并验证 Provider 和 MCP 现有替换点，`a06fd55c` 将工具归档及沙箱客户端的绑定留在 Go Host。没有第二套工具注册表、供应商协议或运行时开关。`internal/agent` 的非标准库依赖仍只有自身和 `internal/core`。

**平台。** [Dispatcher](../../internal/core/dispatcher.go) 普通 `MessageAdapter.Send` 成功不等于平台确认。`DispatchConfirmed` 只调用可选的 `ConfirmedMessageAdapter` 一次；不支持时拒绝，不降级或重发。[OneBot 独立文本发送](../../internal/adapter/onebot/confirmed_delivery.go) 要求唯一可用连接，明确拒绝与提交后确认不明分开处理；[计划任务](../../internal/instance/scheduled_tasks.go) 仍把 `ErrDeliveryUnconfirmed` 映射为 `ErrDeliveryUnknown`。这条路径没有前台引用和对话历史。

[前台交付](../../internal/llm/tool_execution.go) 不改走独立 Dispatcher。适配器按本次请求绑定 `SendHook` 和可选 `PlatformActionHook`；Host 先审查并复核取消、epoch、一次性交付许可。非 mock 的普通 Hook 仅在确认一条消息后返回成功；平台扩展不可用时不退回普通发送。扩展以 `MessagesSent` 计已确认部分，跨会话消息不冒充当前会话回复。OneBot 仍负责协议、引用、ACK 和历史，P4 事件不是回执，最终回复的确认可晚于 Run 收尾。

**Provider 审计。** 不新增实现。`core.LLMProvider.Chat` 是一次聚合调用，模型选择与能力元数据留在 [Router](../../internal/modelrouter/provider.go)。Host 选择 workload 和本轮快照；按平台、群或全局绑定解析目标，覆盖请求中的模型名并设置协议、凭证、超时和用量观察者。路由、账务和凭证不由工具输入选择。

- [Chat Completions、Legacy、Custom](../../internal/provider/llm/openai/client.go) 使用嵌套函数定义和 `tool_calls`。模型标注 `stream` 时请求 SSE 及 Usage，[解析器](../../internal/provider/llm/openai/stream.go) 聚合增量，未正常结束的流报错，不向 Agent 暴露半个工具调用。`ChatStreamEvent` 类型不表示存在逐 token 回调。
- [Responses](../../internal/provider/llm/api/responses.go) 使用 `input`、扁平函数定义、`function_call` / `function_call_output` 和 `call_id`，工具 `strict: false`，不支持内联音视频输入。`incomplete` 仍报错，只有显式 `BoundedOutput` 且命中输出上限时返回截断结果和可用 Usage，不回放残缺调用。[协议分派](../../internal/provider/llm/api/client.go) 中 Responses、Anthropic、Gemini 均读完整 JSON，标注 `stream` 也不切换 SSE。结构化能力是工具参数 Schema、调用及消息内容块，不是统一的任意 JSON Schema 输出保证。原生推理/签名状态仅按匹配的来源、协议、模型和消息指纹复用。
- HTTP 请求继承 Context；实例对话 Provider 超时为 120 秒，其他 workload 各自配置。上述 Chat 路径无通用业务重试或自动改道；截断工具批次不执行，重取请求消耗迭代，扩充预算只由原策略决定。Provider 用量观察、Agent 累计 Usage 和扣费是三件事。[前台网关](../../internal/llm/dialogue_model.go) 仍先预留，[独立 worker](../../internal/llm/inflight.go) 在启用计费时按调用结果结算或释放，包括调用方停止等待后才到达的响应。工具批次遇结算失败不得执行；流中途断开即使见过 Usage 也不是成功结算。

**Storage。** [工具执行归档](../../internal/llm/tool_history.go) 的 `toolRecorder` 仅借用实例绑定的 `Save`、`Read`、`DiscardUnstarted`。Host 从可信 Run 得出会话范围；[Store](../../internal/toolhistory/store.go) 固定实例，读和清理再匹配 scope 与引用，写入按实例和引用冲突检查原范围、源消息和时间。管理检查、备份及原 `Engine.ToolHistory` 兼容入口保留，记录器不持有 SQL 或数据库关闭权。

每次保存是独立语句，不用长事务包住工具或平台 I/O。受限 `running` 写成功才准入；未启动取消可清理，已启动则由 worker 留下受限 `executed` 原文，审查、交付后再读写 `complete`。归档操作继续使用脱离请求取消的独立 3 秒限时；失败沿用暂停实例、保留早先提交、禁止自动重放的语义。临时会话不新增记录。此处只有 Host 记录，**不是插件存储**；未来插件命名空间需独立绑定可信实例与插件身份，不能把归档、SQL 或管理员查询下放。本阶段不定义插件 CRUD、数据格式、保留或卸载策略。

**MCP。** 继续用 P1 [Directory](../../internal/mcp/runtime.go) 和 Registry。可替换 Manager 的 transport，或同名换服务；即使 Schema 一样，旧请求也不能调用新登记。发现与注册沿用 §7 的命名、重复项、Schema 和大小限制；按请求复制定义，执行及 [RPC 准入](../../internal/mcp/server.go) 复查服务器、代际、目录和策略。参数沿用 JSON 对象解码，不把定义校验当作完整的参数 Schema 验证或授权。结果仅作数据，伪造消息或动作字段不触发 Hook。[只读调度](../../internal/mcp/scheduled_tools.go) 仍独立检查任务授权、修订及工具可用性；只读声明不是隔离保证。

**Sandbox。** [实例模块](../../internal/instance/runtime_tools.go) 用已有 `sandbox.BackendFactory` 替换隔离客户端。Host 先保留网络策略 owner，再按实例派生 session namespace；工具只取可信会话 ID。默认仍用远程 Code Interpreter，文件工具保持子代理专用。工具与 Engine 共用原 [DynamicBackend](../../internal/sandbox/dynamic.go)，不套会丢失动态类型的包装器。普通执行按调用解析配置；多步导入和[空闲释放](../../internal/llm/sandbox_session.go) 绑定目的地，凭证更新可重新解析，网关、命名空间或 owner 变化不得误操作新目标。未绑定的 Release 在禁用时仍可尝试缓存后端清理。保留会话占用、取消与释放等待，不承诺取消已提交的远程操作。无宿主执行回退，不启用插件 `process.exec`、JS 或 Bridge。

**复验。** [Dispatcher 替换](../../internal/core/dispatcher_test.go)、[Router 真实 HTTP](../../internal/modelrouter/stream_test.go)、[流式结算](../../internal/llm/stream_billing_test.go)、[MCP 请求中换代](../../internal/llm/agent_mcp_test.go)、[归档故障注入](../../internal/llm/tool_history_test.go) 和[双实例前台执行](../../internal/instance/sandbox_backend_test.go) 分别覆盖确认、取消、失败不重试、用量、旧快照、独立提交和同会话名隔离。使用本地对端、临时 SQLite 和替换后端，未验证真实平台、厂商、生产库、外部 MCP 或远程沙箱。

生成 Go/Web protobuf 并构建 Web 资源后，运行 `go test -count=1 ./...`，相关包运行 `go test -race -count=1 ./internal/agent ./internal/core ./internal/llm ./internal/instance ./internal/adapter/onebot ./internal/observation/... ./internal/toolruntime ./internal/tools ./internal/toolhistory ./internal/sandbox/... ./internal/mcp ./internal/scheduledtasks ./internal/modelrouter ./internal/provider/llm/... -timeout 300s`，关键用例另跑三轮随机顺序 race。构建与静态检查另跑 `go build ./...`、`go vet ./...`、变更 Go 文件 `gofmt -l`、`git diff --check`，以 `go list -deps` 核对 Agent 闭包。

**回滚。** 暂停新入口，排空或取消在途 Run，核对未决预留、未知 ACK、工具归档和远程作业，不按事件或历史重放。部署 P4 `08cb4fd0` 并重建实例；代码先撤销 Host 归档与沙箱接线，再撤销确认能力命名与相应回归。无配置、Schema 或持久化数据迁移，P1–P4 的安全与交付边界不变。

## 12. P6 受控 JS 实验与回滚

以 P5 `be52eed5` 为基线。`6e76d78e` 在实验前记录[验收标准](p6_acceptance.md)，`7f30ac94` 引入固定解释器、Bridge v1 和真实 Cordis 示例，`b2c129c8` 接入 P1 调用与 Host 验证，`36b80daf` 区分 VM 中止与 Host 事后拒绝。**首轮 P6 未全部达标，不冻结选型。** 以下为首轮记录；按已批准的新标准复验见本节末尾。 详细来源、复现命令、分段数据和限制见 [PoC 评估](p6_runtime_evaluation.md)。

**边界。** 仅 `pnpm --filter @frostagent/plugin-poc run build` 后以 `-tags pluginpoc,purego` 显式测试嵌入的仓库样例。Go 运行不依赖 Node。生产程序不装配该 Runtime，P2 不依赖 JS；没有新增插件配置、安装器、持久化、授权默认值或业务迁移。P1 只给 Plugin 执行器增加有时限的调用上下文，按原始注册、请求和策略重查；内置、MCP 及原有归档、计费与交付路径不变。JS 只接触受限 SDK，`demo.echo` 仅返回数据。额外无敏感效果的内存回执只在测试夹具声明，不开放任何进程、网络、文件或消息接口。

**复验。** 测试覆盖同源并发、实例、会话与 Actor 隔离，声明、授权、scope、generation 和实际调用检查，取消、epoch、权限或注册失效后不得追加回执，重复注册、关闭、旧快照及下一轮模型工具刷新。Host 在关闭、未启用或启动取消时可独立对话，异常实例不影响邻居。同步循环和 Promise 取消均在 1 秒内，100 次完整卸载与 10,000 次调用未见持续泄漏。但短命分配累计约 40 MiB 时解释器仍执行到尾，Host 拒绝输出不能视作 32 MiB 累计硬中止。相关 Go 测试、race、全仓测试、构建、vet、TS 构建和类型检查成功不改变该结论。

**回滚。** 停止受控测试并关闭实例，等待撤销和清理；不复放测试回执或工具结果。默认生产路径本来就未装配 JS。代码回滚至 P5 时先移除实验、CI 与 Host 接入，再撤销 Plugin 调用上下文及示例、依赖和锁增量；本地忽略的 `internal/pluginpoc/bundle.js` 不参与默认构建。无配置、Schema 或数据回滚。

**第二轮（当前）：受信仓库示例通过 Option A。** `8d7fda7e` 在实验前冻结 [Maintainer 批准的补充标准](p6_acceptance_a.md)。首轮要求的每请求累计分配即时中止仍未实现。A 要求的是每 VM 32 MiB 引擎存活量额度，以及每请求累计 32 MiB 后拒绝 Host 能力提交和结果交付，不是物理内存或进程隔离。`9300e6aa` 用 `AddLiveRoots` 计入仅由 Go 持有的 dispatch，并以 `ReleaseScratch`、`RebaseAllocation` 保留跨调用计量；不再逐次重置引擎预算。每次保留 1 MiB 的全局和闭包样本均在第 32 次受控失败，短命分配超额后不提交、不交付，原始 deadline 保留。复验 3 秒执行时限、取消后 1 秒退出、100 次卸载与 10,000 次调用、原有权限和模型集成、race 及全仓测试，见[实测与命令](p6_runtime_evaluation.md#第二轮option-a-重新验收)。没有生产、外部插件、P7 或新权限授权。回退首轮实现须撤回 A 通过结论；完整回滚仍按上段执行。

## 13. P7 插件管理和 SDK

**适用范围。** `00b3eeb3` 为起点，[四项 A](p7_acceptance_a.md) 在 `85c4ce20` 冻结。沿用 P6 资源边界和一次有效 Bridge 调用限制，不把累计分配门禁描述成即时硬中止。仅显式 `plugins` 构建接入实例；默认构建不引入 JS，插件接口返回 404。未授权生产、第三方执行、在线发现、HMR、P8 业务迁移或网络、文件、进程和消息能力。

**复现。** 按 [P6 构建前置步骤](p6_runtime_evaluation.md) 准备 Go、pnpm、依赖及 protobuf 生成物，再按 [SDK 说明](../../libs/frostagent-core/README.md) typecheck、build、test。构建只核对已审核的固定摘要。`go build -tags plugins,purego ./...`；实验程序使用 `go build -tags plugins,purego ./cmd/app`，Web 资源按原有构建流程生成。P6 独立 `pluginpoc` 标签仍验证旧示例。

**使用与权限。** 管理端选择实例，进入 `#/plugins`。对应接口 `GET/POST /api/instances/{id}/plugins` 要求现有管理令牌或本机 IPC 管理身份。读取后按 `id`、`revision` 提交操作；冲突返回 409，重新读取、核对，不盲重试。随附选择安装，本地选择原始 `local.json`，升级选择 `local-upgrade.json`。清单不是授权，管理者显式核对权限和精确会话 ID；只有显式选择全部会话才放宽范围。撤销、改授权和升级都会停用，替换不继承授权。启用后仅运行中的实例加载；实例暂停期间只保存期望状态。两类工具都经 Cordis、Bridge、P1 和可信前台 Run，模拟、临时、主动和子代理不开放。普通输入最多 4096 UTF-8 字节；持久计数版最多 4078 字节，提交前为最长 ` #9007199254740991` 预留空间。

**状态与失败。** `module_payloads` 按实例、模块 `frostagent.plugins` 和固定插件 ID 保存格式 1 的包、授权、启用状态、计数及审计。新注册在持久化前不可调用。关闭先撤销并取消执行，排队任务失效，旧快照不能进入同名新代；没有开放独立计划任务能力。计数与审计一并条件提交，已提交的操作不因结果失败被重放。每条载荷 32 MiB、每实例总额 128 MiB；启用和已授予权限各占预留 256 字节，满额拒绝新增计数，不截断旧审计。管理写入失败需刷新核对状态，不能据此视作成功撤权。`instance_<id>/plugins/<plugin-id>` 仅为可重建缓存，不从目录加载代码或恢复授权。卸载撤权、停任务、移除包和缓存，保留计数与审计；另行确认才能清除计数。整实例 ZIP 通过 `modules.json` 往返，恢复不执行，须重新安装验包、授权、启用；整实例删除沿用原有准备、备份与确认流程。

**验证实录。** 默认与 `plugins,purego` 实验标签分别执行全仓 Go 测试、build、vet，默认程序和 Agent Core 依赖检查通过。真实仓库制品经实例前台模型循环（模拟 Provider）验证同权拒绝、会话隔离、重启、升级清权、旧注册失效、SQL 写入失败回滚、SQLite 备份恢复与删除。32 MiB 仅余一字节时计数拒绝，停用、撤权、卸载保留历史。真实 Cordis 调用在 Bridge 提交前撤销的竞态回归重复 10 轮；实验 `instance` 全包 race、`plugins`、`pluginpoc`、`toolruntime` 短测 race 与 P6 专项 race 通过。SDK typecheck、固定摘要构建、测试、ESLint 与 Prettier 通过。

主会话另在 `40b892d8` 以临时 `go test -overlay`、`testManagerWithGlobal`、SQLite 双实例、httptest 和打包 Web 资源做本地无头 Chrome 联调：默认 404 且隐藏导航，实验未认证拒绝，随附和本地安装、限定及全部会话授权、启停、追加空格返回 400、升级后清授权和重新确认、卸载、单独清业务数据并保留审计均符合预期；第二实例不受影响，390 px 宽无横向溢出。该脚本未纳入 CI。主会话对 `instance/plugins/pluginpoc/toolruntime/llm` 五包插件相关用例另跑 `-race -short -tags plugins,purego,pluginpoc -count=3 -shuffle=on -cpu=1,4` 通过。未验证真实部署、生产数据库、真实厂商和线上平台，未运行 Windows Smoke。独立复审与远端检查单独记录。

**复审修复。** `8c971624` 拒绝模拟对话读取工具或写入真实计数；`ca41d764` 从可信父目录逐级固定并核对目录句柄，故障实例指向邻居时不访问邻居缓存，数据库卸载仍成功并提示缓存未清。`285f2242` 将真实 SQL 计数与撤权交错，验证提交前取消不写，提交后排空重读只保留一次计数和审计，两种情况下旧调用均失效。这三项 `-race -count=3 -shuffle=on -cpu=1,4`、实例插件全组 race 与相关 vet 通过。

**回滚。** 先停止新请求，在实验构建中逐实例停用、撤权并复查，核对计数、审计和未决工具调用，做完整实例与数据库备份。停止实例后改用无 `plugins` 标签的程序或 P6 `00b3eeb3`，同步回退 Web 资源。不降级 schema，不删除或改写未知模块，不重放历史。无标签构建只透传记录，不等于持久撤权；若停用未保存，恢复实验构建前必须先隔离入口并核查原启用状态。

## 14. P8 第一项：表情包

**范围。** `b5353925` 为起点，[四项 A](p8_sticker_acceptance_a.md) 在 `479ec6a3` 冻结。默认构建仍是原 Go 业务，不引入 JS。仅 `plugins,purego` 构建允许按实例切换。沿用 §13 的依赖准备、管理授权、制品校验和缓存边界；[公开 SDK](../../libs/frostagent-core/README.md) API 为 `1.1.0`，P7 示例不新增能力。不是第三方代码、通用文件、网络、发信或热重载授权。

**旧行为对照。** `STICKER_ACTIVITY` 缺省、无效或 `0` 时，发送返回禁用说明，不催发，但仍可采集和总结。`1`–`10` 的间隔为 `(11−等级)×5`，计数与宽限按实例共享，等级或 `STICKER_ACTIVITY_MODE` 切换后重置。默认 `bot_turns` 计真实对话，包括主动静默；`all_messages` 计真实入站，包含未唤醒消息，不自行触发推理。主动轮次不催发、禁止工具发贴纸；仅收到贴纸的主动回复由后端静默。模拟会话不计数且不能进入插件。仅受信贴纸工具允许真实临时对话，保持旧计数、可信引用和无新增工具归档行为。

OneBot 非临时群入站按贴纸抽样 25%，私聊与同会话引用仅观察。受信连接代、会话、消息和附件索引共同限定来源，历史最多 256 项、24 小时；`steal_sticker` 只接受 `ADMIN_QQ_IDS` 管理员，未指定时选最近观察消息的第 0 张。采集上限 10 MiB，共享 3 个并发槽。新图按 SHA-256 入库并请求视觉总结，重复图增加权重，人工或模型隔离保持零权重。总结使用 `sticker_summary`，失败、禁用或队列满保留未总结状态，管理端重试或重新激活时补排。实例 `sticker/` 原图、`sticker_entries`、`sticker_keywords`、封禁和备份继续共用，不复制图片到插件目录。

`send_sticker` 只选已就绪、未隔离、正权重条目。`ENABLE_STICKER_CONFIRM=true` 的 query 只列候选（20 项、32 KiB，含截断提示）；否则按策略发送。两种模式均可直接指定可用 id。额度到期仅把相邻 `send_message`、`send_sticker` 先审后合并，查候选或准备失败不得单独发文字；未到期两次交付独立。`<ignore_enforce_sticker />` 或三次未满足后宽限两次成功的非贴纸出站。实际发送只经当前会话 Host 交付，复核代、权限、操作、素材与取消状态，失败或超时不记成功、不重放。

**切换与操作。** 先备份完整实例。在实验构建中选定实例，打开「插件管理」的「表情包 · TS 插件」卡片（`sticker`），安装 `1.0.0`（原加权策略），核对自动采集、跨会话选图、视觉处理及临时会话范围，显式确认全部权限、全部会话后再启用。安装或仅授权不切换。启用后 `stickerMode=plugin`；`enabled` 是持久意图，`active` 才是本代运行中。停用、撤权、卸载、激活失败均不回到 Go。停用后无两工具、订阅或配对提示，旧库仍可由管理端维护和导出。写入失败先刷新状态，不能盲目重试。插件状态继续保存在格式 1 的 `frostagent.plugins` 模块专属 `sticker` 记录；完整实例恢复后不继承授权，须重新验包授权或由管理员明确回滚。

**换版与回滚。** 同一二进制可改选 `1.1.0`，也可再切回 `1.0.0`。`1.1.0` 在直接检索发送时选库顺序中最后一个匹配项，确认时从库末尾向前列出匹配候选，不按时间戳排序。每次 `upgrade` 都撤旧代并清授权，须再次确认和启用。`rollback` 需 `confirm:true`，停掉插件、清授权并恢复 Go；已卸载也可使用，不清库。切回旧程序前先隔离入站、显式回滚、核查交付与备份、停止实例，再切换程序和 Web 资源。旧程序不理解新插件记录，不要修改或丢弃未知模块；默认构建本身不是持久撤权操作。

**复验入口。** 依 §13 生成 Go/Web 资源和受信制品后，按 CI 的受信插件步骤运行；`TestStickerProviderAuthorityAndRestore` 覆盖授权、换版和恢复，`TestStickerVM*` 直接执行两份 MoeJS 制品，`TestPluginSticker*` 对照真实实例工具目录、长确认结果、临时会话、旧请求交错、备份及 OneBot 模拟对端 ACK。`TestPluginPolicy*` 检查交付、历史和旧策略退出后的配对处理，`TestSendMsgToolReplacesOnlyActivePolicyGuidance` 检查 `send_message` 只替换当前策略的提示。平台确认采用本地合成数据，不代表线上厂商验证。

**复审补充与复验入口。** 更新受信摘要后，即使版本号相同，旧制品的授权也不能直接沿用；须重新核对受信包、授权并启用。以下是行为边界与定向复验入口，不是最终 CI 结论：

- OneBot 每连接由读帧协程直接分派 ACK，普通入站由单个消费者按序处理，最多排队 32 个。队列满时读帧背压仍可能延后后续 ACK，不承诺无限积压时的确认时延（`TestOneBotACKDuringPausedIntake`）。
- 采集等到写锁后及持久化提交前复核取消、会话代与权限；取消不留新图、不加权、不排总结。已提交后回执格式化失效则保留成功事实和素材 ID，不重放（`TestCollectionRechecksStoreAndSQLCommit`、`TestPluginStickerCollectionCommitAuthority`、`TestPluginStickerCommittedCollectionSurvivesFormatterLoss`）。
- 模型回查隐藏贴纸交付路径，包括旧记录、截断结果及其回查副本；管理员检查器和持久化保留原文。退役策略不再提示旧候选，管理端按当前实现显示工具状态（`TestToolHistoryStickerSelectionProjection`、`TestToolHistoryHidesTruncatedStickerSelectionAndArchivedPage`、`TestPluginStickerRetiredPreviewOnlyRemovedFromModelView`、`TestPluginPolicyRetiredReplyConsumesOnlyRequestedMarker`、`TestOverviewFollowsStickerProviderAndKeepsSwitches`）。
- 旧库长描述、关键词分块检索；超长 ID 不阻断后续素材，确认候选仍按 20 项、32 KiB 截断。直接确认长 ID 只引用本次工具参数，不跨调用复用位置，不放宽 4 KiB Bridge 限制（`TestPluginStickerLargeLibraryMetadata`、`TestPluginStickerOversizedImportedIDs`、`TestPluginStickerConfirmLongID`）。短 ID 的总结、失败和取消见 `TestSummarizerShortImportedID`。
