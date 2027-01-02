# `frostagent_core` 1.1.0：受信插件开发

这个工作区包用于显式实验构建和随附表情包，不发布到 npm。默认程序不加载 JS。**本地安装**仅指管理员提供仓库已审核的完整制品，不支持任意目录、第三方插件、在线下载或运行安装脚本。随程序分发也不会自动授权。

## 受控扩展实验入口（非稳定第三方 SDK）

仓库内的 [src/extension.ts](src/extension.ts) 是第二阶段的受控实验入口，不属于本包已发布的稳定 API，也不改变既有 P7 制品的格式、固定摘要、信任或授权流程。TypeScript 受控通道已有真实的实验适配器 `NewControlledExtensionDefinition`，接在实例运行时的正式生命周期、服务、事件与工具接缝上。该通道只接受仓库内固定摘要的 fixture：`extension-provider`、`extension-consumer`、`extension-storage`、验证迁移失败的 `extension-storage-fail`，访问 Phase 3B 资源服务的 `extension-resources`，Phase 4B 的模型提供方 `extension-model` 与消费者 `extension-model-consumer`，以及 Phase 4C 的定时 Agent `extension-agent` 和单轮普通 Agent `extension-dialogue-agent`。宿主通过 `LoadControlledExtension` 只接受这些 fixture ID 与匹配字节，不接受任意摘要参数。宿主持有并校验服务、操作、事件、工具与能力声明。脚本启动时报告的声明必须与宿主规格一致。脚本以 `defineExtension` 声明提供的服务、必选/可选依赖、事件与中间件、普通工具和宿主能力。激活后进入与 Go 扩展相同的运行代、服务、事件和工具机制。服务调用、事件 `next` 与宿主能力调用都经过窄桥接，不接触原始宿主对象。事件 `next` 只在瀑布流中间件中允许调用一次。不要从下游同步调用仍在等待 `next` 返回的同一个 VM。实验适配器会拒绝这类循环调用，不承诺支持重入。

宿主能力由 `CapabilityGate` 的 `Stage` 与 `Commit` 管理。候选准备只预留授权，不影响活跃旧代。提交失败或中止会保留旧代与旧授权。提交成功后安装新授权并撤销同插件旧代授权。宿主 handler 只收到宿主签发的 `CapabilityScope`，包含实例、插件、制品身份与摘要、运行代和宿主请求标识。调用方上下文值和宿主私有值会被剥离。撤销或取消会立即取消在途调用。handler 即使忽略取消并迟到返回，结果也会被拒收。

受控扩展的注册、事件和服务调用不要求实例创建官方 Agent。工具注册也不授予调用权限：实例适配器要求宿主提供 `SessionAllowed`，缺少可信前台请求来源时，即使设置了 `ModelVisible` 也不能展示或执行工具。工具展示和执行均须通过前台请求、会话、平台及操作人身份检查。字段缺失或回调拒绝时，宿主不会调用工具。受控适配器的工具入口还会通过 `Handle.CheckExtensionCall` 复核精确发布句柄和当前授权。`CallTool` 进入 VM 前与取得 VM gate 后、每次桥接副作用前以及接受结果前都会再次复核。通用工具运行时在准入时验证请求快照、策略和注册检查，不自动为所有 Go 工具的结果再执行检查。

工具授权和 Agent 内容审查是两道独立检查。模型返回的工具参数不是执行许可，模型正文也不是已批准投递的回复。可信 Go 适配器负责绑定主体、调用场景和审查阶段；插件不能通过参数自报为 Mock、替换审查结论或读取审计详情。`TestPluginAgentGateWithoutEngine` 验证的是无官方引擎时的检查与模型切换，不是 TS Agent 的开放注册入口。

`agentservice.Delivery` 仅供可信 Go 适配器处理审核后的回复和投递状态。SDK 不接收官方 Agent 的原始模型消息、内部对话记录、模型续接状态或平台确认标识。收到模型文本或流式增量不代表消息已投递，受控扩展也不能据此确认平台发送成功。

### 用 TypeScript 提供定时 Agent

[extension-agent](examples/extension-fixture/agent.ts) 调用 [provideScheduledAgent](src/agent.ts) 注册 `agent` 的 `scheduled` 操作，并用 `requireModel(core)` 声明对 `model` 的依赖。启用 `plugins` 构建后，可信 Go 调用方通过 `Manager.RegisterControlledAgent` 为当前运行实例注册固定摘要制品。显式授予 `agent.query` 后，授权处理器还须对 `authorize` 收到的工具名数组返回 JSON 布尔值 `true`。调度器独立核验任务授权、只读声明和版本。实例重建需要重新注册和授权。普通 JSON 扩展不能声明 `agent`。

示例在注册时访问 `core.storage.kv`，因此还要在 `RequiresServices` 中声明 `storage`。每轮首次调用模型前，示例读取自己名下的 `forecast.units`。`metric` 和 `imperial` 分别选择摄氏和华氏提示，缺失或未知值沿用默认提示。查询续接复用本轮提示。示例不会将任意 KV 文本拼进提示词，也不会保存指令、工具结果或对话记录。

实例和插件 ID 共同确定 KV 的归属。提供同名 `agent` 服务不会获得其他插件的数据。停用 `storage` 时示例进入等待状态，恢复后重新激活。`TestPluginScheduledTypeScriptStorage` 和 `TestPostgresScheduledTypeScriptStorage` 验证重开原库和恢复实例 ZIP 后的偏好隔离与重新授权。

每一步接收任务指令、计划时间、时区、可用工具和临时安全提醒。脚本选择一种结果。

| 返回值 | 后续处理 |
| --- | --- |
| `{ query, state }` | 按批审核并执行查询。下一步通过 `continuation.state` 取回本轮 JSON 状态，`continuation.results` 按请求顺序返回已审核的结果。 |
| `{ output }` | 可信层检查完整正文，调度器负责投递或返回预览。 |
| `{ silent: true }` | 正常结束，不投递。 |

示例每步最多调用一次 `model.chat`，使用 `dialogue` 和同一份任务路由快照，输出上限为 2048 tokens。查询累计最多四次，单次参数、单次结果和最终正文各限 8192 字节。工具返回值通过受控服务传递，普通能力的 4096 字节限制保持不变。模型计量、路由、任务身份和预览权限由可信代码决定。取消、撤权或依赖停用会丢弃迟到的正文，已完成的模型请求仍计入用量。

脚本按名称选用本轮工具，可信适配器将原始定义交给模型，避免 JavaScript 数值转换改写工具约束。工具续接的原生签名只留在可信侧。只有本轮提示、调用和已审查结果完整匹配时才恢复对应状态，原生提供方仍校验端点、协议、模型与消息指纹。分段正文按顺序提取非空文本，以换行拼接后统一审查。

`TestPluginScheduledTypeScriptAgent` 验证同一调度器切换 Go 和 TS Agent，并分别使用 Go 和 TS 模型。`TestPluginScheduledTypeScriptColdStart` 在从未注册官方 Agent 的实例里运行双 TS 组合。该示例只处理定时任务。

### 用 TypeScript 提供单轮普通 Agent

[extension-dialogue-agent](examples/extension-fixture/dialogue-agent.ts) 用 [provideDialogueAgent](src/agent.ts) 只注册 `agent.dialogue` 操作，只依赖 `model`。这是隔离装配的单轮实验，不替换生产对话入口。**可信侧必须单独授予 `agent.dialogue` 能力**，脚本才会收到本轮真实的会话 ID `sessionId`、平台 `platform` 和发言者 ID `actorId`。同名服务、旧运行代的授权或定时任务的 `agent.query` 都不能代替这次授权。脚本不继承其他 Agent 的权限或会话历史，也不能更改模型路由、用量账本或投递状态。

回调还收到入口审核后的 `text`（可能已脱敏）、本轮可见的 `tools`、临时提醒 `warning` 和可选的 `continuation`。可返回 `{ output }`、`{ silent: true }` 或 `{ query, state }`。`query` 必须原样交回本步模型的工具调用；只有另行授权给当前会话和发言者的普通扩展工具可执行。示例不添加 `stay_silent` 工具。它每步调用一次 `model.chat('dialogue', ...)`，使用固定系统提示和收到的文本，不把身份字段发送给模型、写入日志或保存到 KV。提醒只插在本次请求的第 2 条消息，不保存在 `state` 中。续接时保留助手原文和工具调用，按调用 ID 对应的顺序追加 `continuation.results` 中已审核的结果。新一轮从空历史开始。正文由可信侧完整审核后才可分块交付，不实时转发模型增量。

### 其他受控扩展

`balance-query` 通过公共服务 `balance` 的 `configured` 和 `query` 操作探测可用性和查询余额。`configured` 表示提供方是否已配置，不授予执行权限。替换提供方不会重置 `balance_query` 的单项开关，也不会把内置提供方的凭据交给 TS。

每次前台请求都需要自己的工具快照。无引擎装配在执行前和返回结果前都会检查原请求是否仍有效。切换会话、更新会话版本或重新绑定同一身份后，都不能沿用旧调用。

`TestPluginBalanceReplacementWithoutEngine` 验证在不创建官方 Agent 的实例里，原生 `balance_query` 也能调用受控 TS 提供的 `balance` 服务。提供服务、注册工具和取得工具调用授权是三件不同的事。普通扩展的前台授权不授予原生工具。余额查询授权不包含 `search_chat_history` 或 `read_tool_history`。

真实 `balance_query` 替换已有集成测试覆盖。停用内置 `balance` 后，`balance-query` 进入等待。启动受控 TS provider 后，`balance` 由其提供，`balance-query` 以新运行代恢复，`balance_query` 返回 provider 结果。停用该 provider 并重新启用内置 `balance` 后，原提供方与工具恢复。原生 `balance` 仍活跃时，新 provider 声明 `balance` 返回冲突且不扰动原提供方。显式停用后旧句柄失效，不能调用新 provider。

### 在受控扩展中调用模型

受控消费者 [extension-model-consumer](examples/extension-fixture/model-consumer.ts) 用 [requireModel](src/model.ts) 声明对 `model` 的必选依赖。相同的调用可交给官方 Go 或受控 TS 提供方。消费方不需要 `network.http`、供应商配置或 API Key。

```ts
export const consumer = defineExtension((core) => {
  const models = requireModel(core);
  return core.service('modelprobe', {
    stream() {
      const parts: string[] = [];
      const target = models.resolve('dialogue');
      const request = { Messages: [{ Role: 'user', Content: 'hello' }] };
      const reply = models.stream('dialogue', request, (text) => parts.push(text));
      return { target, parts, reply };
    },
  });
});
```

在激活时执行 `requireModel(core)`，在当前工具、事件或服务回调内使用其余方法。每次回调首次调用时绑定一个原生快照。`snapshot()` 只返回目录版本，`resolve` 返回有效目标，`chat` 与 `stream` 只在成功结束时返回最终消息、工具调用、用量和截断状态。`stream` 同步交付文本，回调退出会取消未读完的请求。`embed` 返回向量与用量。错误只携带公开分类和 HTTP 状态。失效的运行代不能切到另一提供方重放旧请求。

### 在受控扩展中提供模型

[extension-model](examples/extension-fixture/model.ts) 提供 `snapshot`、`resolve`、`chat`、`stream` 和 `embed`。启用 `plugins` 构建后，受信 Go 调用方可以将固定摘要脚本、独立的 `modelts.NewCapabilities` 配置和明确批准的能力传给 `Manager.RegisterControlledModel`。这次注册仅对当前实例运行时有效。实例重建需要重新注入并授权。该入口不会读取官方配置，也不提供第三方安装接口。

- `model.config` 只允许读取本次操作所属快照。密钥轮换只影响后续快照。更换模型会改变向量指纹，单独换密钥不改变指纹。
- `network.http` 只请求授权的同源地址和路径前缀，禁止跟随重定向。更换地址需要新授权。长请求通过 `write` 分块，最后一段由 `request` 或 `open` 发出。普通响应通过 `receive` 取后续分块。流式响应的 `read` 每次返回一段完整的 UTF-8 文本。`more` 为真时继续 `read` 并拼接同一行，收齐后再解析事件。原始单行含换行符最多 2048 字节。`close` 会丢弃未读片段。
- `read` 识别 LF、CRLF 和 CR。遇到 CR 会立即返回该行，下次读时跳过可选的 LF。示例在空行处才分派 SSE 事件，同一事件的 `data` 用 LF 拼接，合计最多 32 KiB。必须有结束原因和完整的 `[DONE]` 事件；缺少分隔空行就断流，或同一事件里出现 `event: error`，都不会交付最终回复。
- 官方 OpenAI 路径和受控示例都拒绝 `finish_reason: "error"` 的回复，即使 HTTP 状态为 200。流中同一选择结束后可以接收用量，但不能再追加文本、工具或改写结束原因。同一帧也不能重复该选择。
- Azure 异步过滤可在结束原因和 `[DONE]` 之间发送通过注解。该选择只能包含 `index: 0`、`finish_reason: null`、`content_filter_results`（非空且各项 `filtered: false`）和 `content_filter_offsets`（检查、开始、结束位置）。注解不产生增量，不改变截断标记或工具，也不替代 `[DONE]`。
- `content_filter` 不交付最终回复、工具或该帧文本。更早的正常增量无法撤回。受控示例遇到 `length` 会标记截断并丢弃工具调用。调用方不能从流式片段执行工具。
- 每次 VM 调度累计执行最多 3 秒。提供方等待 `network.http` 的 `request`、`open`、`read`，或 TS 消费者等待已绑定的 `model` 服务时暂停计时，包括 `snapshot`、`resolve` 在提供方队列中的等待。分块不会重置余额；序列化、`write`、`receive`、`model.emit` 和同步回调仍计时。请求截止、取消、撤权一直有效。模型 HTTP 不再另设 10 秒上限；未指定超时时默认 120 秒，调用方更短的期限优先。
- 模型提供方调度和消费者的 `chat`、`stream`、`embed` 调用的输入上限为 1 MiB，返回值上限为 512 KiB，包含各自的 JSON 序列化开销。模型 HTTP 请求正文和成功的非流式响应正文分别独立限制为 1 MiB 和 512 KiB，单条能力报文仍限 4096 字节。Base64、JSON 转义和 VM 的 32 MiB 分配预算都会影响实际可传大小。
- 普通插件仍限制调度输入 96 KiB、结果 32 KiB、`service.call` 请求 4096 字节。声明模型依赖不会扩大插件自身服务的限额。超限不会自动重试或改用官方插件。
- `model.emit` 通过本次操作令牌交付增量。令牌绑定实例、插件、制品及运行代。回调使用请求和 VM 中更早的截止时间。请求结束或单独撤权会取消正在等待的回调并回收流。通用扩展入口可声明对 `model` 的依赖。发布 `model` 必须经过专用类型绑定，缺少任何必需授权都会拒绝注册。

受控示例在输入和输出用量都已知时补算缺失的总量。Embedding 已提供用量时，缺失的输出按已知零记录。缓存量优先取 `prompt_tokens_details.cached_tokens`，其次取 `prompt_cache_hit_tokens`。空选择、被过滤的回复和无效向量可带有有效用量。示例只上报一次统计，公共调用仍然失败。

网络错误只公开 HTTP 状态和可重试、输入超长等分类。适配器在可信侧检查最多 32 KiB 的错误正文。原始错误和错误正文不会传给脚本或消费者。向量必须有一致的维度，转换为 `float32` 后各分量必须有限，且每个向量至少有一个非零分量。

`ModelVisible` 是可选目录策略。未提供时沿用原注册检查决定目录可见性，默认行为不变。显式提供时，前台限制与会话授权仍然生效，目录发现按该策略独立决定。显式可见工具即使实例工具开关停用仍可进入模型目录，但执行会重新通过完整检查并因停用被拒绝。隐藏工具既不进入模型目录，也不能凭名称直接绑定。

普通工具仍须由宿主适配器发布到实例级共享工具目录，遵守保留名、冲突、运行代与执行授权边界。旧的 `plugin__<PluginID>__<LocalName>` 工具名和已有配置继续保留。同一本地名可在不同插件 ID 下共存。旧工具的实例工具开关和已有配置按原名称生效，不因普通扩展或服务迁移而重命名、合并或改写。五份原始 P7 制品摘要及原有插件管理、信任与授权流程保持原样。

选装 P7 的实例无需官方 Agent 即可激活和重载已审批的普通制品。没有可信前台会话时，工具不可见也不可调用。普通 P7 工具按完整注册名实时检查 `DISABLED_TOOLS`，已取得的快照也不能调用停用的工具。纯 Host 不启动旧 VM；缺少 Sticker 后端或未装配 P7 VM 时，已选择插件模式的实例不会自动回退到 Go。受控扩展不能借用 P7 或原生插件的 ID，即使对应插件未装配；这不限制其他 ID 提供同名公共服务。

安装工作区依赖并生成 Go 协议代码（`buf generate --template buf.gen.yaml`）后，在仓库根目录执行以下命令。`build` 会准备 Go 插件测试需要嵌入的原有受信制品，不会修改信任清单。

```sh
pnpm --filter frostagent_core typecheck
pnpm --filter frostagent_core build
pnpm --filter frostagent_core test
go test -tags plugins,purego ./internal/pluginpoc -run '^(TestExtension|TestCapability)'
go test -tags plugins,purego ./internal/pluginstorage
go test -tags plugins,purego ./internal/modelservice/modelts
go test -tags plugins,purego ./internal/instance -run 'ExtensionAdapter|TestNativeBalancePublicServiceReplacement|TestBalancePublicServiceContextBoundaryAndDiscoveryCancellation|TestPluginLegacyEchoArtifactsCoexist|TestBuiltinStoragePluginRuntimeLifecycle|TestModelExtension|TestControlledModelExtension|TestPluginAgentGateWithoutEngine|TestPluginScheduled'
go test ./internal/toolruntime ./internal/llm -run '^TestExtension'
```

`pnpm --filter frostagent_core test` 会从受控 fixture 的 TypeScript 源码重新构建，并核对 [fixtures/extension-provider.bundle](fixtures/extension-provider.bundle)、[fixtures/extension-consumer.bundle](fixtures/extension-consumer.bundle)、[fixtures/extension-storage.bundle](fixtures/extension-storage.bundle)、[fixtures/extension-storage-fail.bundle](fixtures/extension-storage-fail.bundle)、[fixtures/extension-resources.bundle](fixtures/extension-resources.bundle)、[fixtures/extension-model.bundle](fixtures/extension-model.bundle)、[fixtures/extension-model-consumer.bundle](fixtures/extension-model-consumer.bundle)、[fixtures/extension-agent.bundle](fixtures/extension-agent.bundle) 和 [fixtures/extension-dialogue-agent.bundle](fixtures/extension-dialogue-agent.bundle) 是否与已提交内容一致。这些 bundle 由 `node libs/frostagent-core/extension-fixture.mjs --write` 生成。只有主动修改并审查 `examples/extension-fixture/`、`src/extension.ts`、`src/agent.ts`、`src/model.ts`、`src/storage.ts` 或 `src/resources.ts` 后才需要重新运行生成命令，并一同审查 bundle 变化。它们不是生产 Host 制品，不进入 `internal/plugins/artifacts` 或旧信任列表。

受控 TypeScript 通道不提供任意目录或第三方脚本加载、在线安装或通用制品加载器。内部线路属于本阶段私有实验协议，可能调整，不能当作长期跨语言契约。普通第三方安装、稳定 SDK/API 兼容承诺和正式第三方信任边界尚未开放。在后续阶段确定稳定 SDK、跨语言契约和第三方信任边界之前，不要基于这个实验入口编写可分发插件。

## 写一个工具

插件开发仅支持 TypeScript，构建时将 `main.ts` 及其依赖编译打包为 JavaScript 入口 `main.js`，由 JS 引擎执行。

以 [本地示例](examples/local/main.ts) 及其 [回显工具](examples/demo.ts) 为例。插件不接触 Cordis、运行时、Go 对象或授权身份。

- `definePlugin` 接收同步激活函数。`core.tool({ name, description, parameters, run })` 注册一个工具；`core.subscribe(name, handler)` 注册一个 Host 支持的事件；`core.metadata(value)` 可提供可选的激活元数据。把各注册返回的清理函数组合后交回运行时。启用时 Cordis 注入服务；停用时释放 Effect 和服务。注册与元数据本身不授予权限。
- `run` 接收只读输入 `{ name, args, ... }` 和本次请求的 `call`，返回字符串或 `Promise<string>`。`args` 是原始 JSON 字符串；额外顶层字段由 Host 提供，与 `args` 内的模型参数分开。`call.invoke(capability, payload)` 发送字符串并返回 Host 字符串，应在当前请求结束前使用，不要缓存。回显示例各只进行一次 Bridge 操作；不要自动重试可能已经提交的操作。
- 回显工具在调用 `demo.echo` 或 `demo.count` 之前验证参数。普通回显最多 4096 UTF-8 字节；计数版最多 4078 字节，为 ` #` 和最多 16 位十进制计数预留空间。无效参数不会增加持久计数。拒绝、协议不匹配或响应异常会让调用失败；JS 返回通用失败，不泄露底层异常。授权与提交结果以 Host 为准。
- 所有新制品共用 `P7.dispatch`。`start` 的 `data` 是 `{ tools, subscriptions, metadata? }` 的 JSON 字符串。`invoke` 的 `payload` 是上述工具输入的 JSON 字符串。事件使用 `subscribe`，`payload` 是 `{ name, event }` 的 JSON 字符串；`invoke` 是保留方法名，不能用作订阅名。处理器返回值由运行时序列化一次，不提供能力调用。`stop` 仍返回 `disposed`。

## 声明式插件存储（Phase 3A）

内置原生 `storage` 服务由宿主提供，允许停用但不可卸载。业务插件只能通过公共 DB/KV 服务访问自己的数据，不能获得数据库连接或执行原始 SQL。`core.storage`（等价于显式 `core.require('storage')`）声明对 `storage` 服务的依赖，并提供同步 SDK；实例与调用方插件 ID 由宿主注入，请求无法指定或覆盖所有者。

```ts
export const plugin = defineExtension((ctx) => {
  ctx.storage.declare({
    storageVersion: 1,
    tables: [
      {
        table: 'stickers',
        fields: {
          id: 'unsigned',
          name: { type: 'string', unique: true },
          usageCount: { type: 'unsigned', default: 0 },
          note: { type: 'string', nullable: true },
        },
        options: { primary: 'id', autoInc: true },
      },
    ],
  });
  const row = ctx.storage.db.create('stickers', {
    name: 'cat',
    usageCount: 1,
  });
  const rows = ctx.storage.db.select('stickers', {
    where: { name: 'cat' },
    order: 'usageCount desc',
    limit: 10,
  });
  ctx.storage.db.update('stickers', { id: row.id }, { usageCount: 2 });
  ctx.storage.db.remove('stickers', { name: 'cat' });
  ctx.storage.kv.set('session', { lastId: row.id });
  const value = ctx.storage.kv.get('session');
  ctx.storage.kv.delete('session');
  return () => {};
});
```

- 激活时用 `ctx.storage.declare({ storageVersion, tables, migrations? })` 声明该插件全部表和该插件级版本对应的顺序迁移；脚本启动只记录声明，宿主核对保存的规格后在发布任何工具/服务前通过可信宿主调用应用，失败、降级或迁移错误会中止激活且不发布会话工具。若运行代在激活前被 `Hold()`，所有服务调用（包括该声明）都会被拒绝且不产生任何存储结构或所有者效果；需要存储声明的插件应在宿主批准后以非 held 激活声明，普通非存储 held 流程不变。`db.define` 只用于常规安全声明，不接受 `storageVersion` 或 `migrations`，不再按表单表推进版本。字段支持 `string`、`text`、`integer`、`unsigned`、`float`、`boolean`、`json`、`datetime`，可声明 `nullable`、`default`、`legacy` 旧字段名数组、`unique`/`index`，以及表级 `indexes`、`primary`、`autoInc`。
- `select` 支持 `fields`、声明式 `where`（字段等值 map 或 `{field, op, value}` 条件数组，op 包含 eq/ne/gt/gte/lt/lte/in/notIn/like/isNull/notNull/between）、排序、`limit`/`offset`。`update`、`remove` 使用相同 `where`。`aggregate` 支持 count/sum/avg/min/max 与 `groupBy`，`batch` 和 `transaction` 接受声明式操作数组并原子执行。
- 自动演进只允许新表、可空或有默认值的安全新列和普通索引；兼容新增不要求提升 `storageVersion`。降低版本会在迁移前被拒绝。类型变更、删字段/表、唯一索引、重命名、主键/自增/可空性/默认值等合同变化需要匹配的显式迁移；`legacy` 用于在提升版本后按旧列名校验并重命名。迁移步骤支持 `dropTable`、`dropField`、`addField`、`renameField`、`changeType`、`alterField`、`setPrimary`、`transform`（set/copy/upper/lower/trim/prefix/suffix/add/multiply）、`createTable`、`splitTable`、`mergeTable`。`declare` 的每个中间版本及其步骤各自原子提交，后续版本失败会保留上一个成功版本并可重试；最终版本迁移、所有表核对（含多表 `legacy`）与版本号更新在同一事务内提交。
- 每个实例与调用方插件 ID 拥有独立版本、KV 命名空间和按所有者哈希命名的物理表；替换存储提供方不会让其他插件继承数据。JSON KV 持久化在数据库中。

## 私有文件、资产与内存缓存（Phase 3B）

三个独立的内置原生插件 `files`、`assets`、`cache` 随宿主提供，可显式停用/重新启用但不可卸载；Go 侧通过 `pluginresources.FilesForRun(run)`、`AssetsForRun(run)`、`CacheForRun(run)` 调用与受控 TypeScript 相同的公共操作。所有者身份始终由宿主注入的调用方插件 ID 决定，请求不能指定或覆盖所有者。

```ts
export const plugin = defineExtension((ctx) => {
  ctx.files.mkdir('data/docs');
  ctx.files.write('data/docs/a.bin', new Uint8Array([1, 2, 3]));
  const bytes = ctx.files.read('data/docs/a.bin');
  const entries = ctx.files.list('data/docs');
  ctx.files.move('data/docs/a.bin', 'cache/a.bin');
  ctx.files.remove('cache/a.bin');

  const ref = ctx.assets.put(new Uint8Array([4, 5, 6]));
  const stored = ctx.assets.get(ref);
  ctx.assets.remove(ref);

  ctx.cache.set('session', { id: 1 }, 60_000);
  const cached = ctx.cache.get('session');
  ctx.cache.delete('session');
  ctx.cache.clear();
  return () => {};
});
```

- `files` 为每个实例与调用方插件 ID 提供私有虚拟根 `data/`（默认，持久）、`cache/`（可重建）与 `temp/`（临时，插件激活时清理）；路径必须是相对虚拟路径，拒绝绝对路径和 `..`，并通过 `os.Root` 将包括符号链接在内的访问限制在私有根内。支持 `mkdir`、字节 `write`/`read`、`list`、`move`、`remove`，仅使用本地文件系统。SDK 暴露 `Uint8Array`；受控桥接仅对 `files.write`/`read` 与 `assets.put`/`get` 使用调用级、窄小且有界的原生 `Uint8Array` 字节传输（不设固定大小上限，单次传输仍受现有 VM 分配预算、运行内存计费、调用期限以及编码前/解码前的预算预检查约束；Host 在 Go 侧与同一公共服务的 Base64 字段互转），不保留跨调用句柄、缓冲或回调。文字/JSON 服务、事件与能力调用仍沿用 4096 字节负载、`maxWire` 与会话结果限制；无原生字节传输时 SDK 保留 Base64 JSON 回退，所有者、配额与生命周期检查不变。
- `assets` 的 `put(bytes)` 返回每个引用独立的随机不透明引用 ID；同一实例内相同内容只保留一份物理二进制（按内容哈希去重），但不同实例之间不共享。引用、权限和归属按调用方长期持久化，内容哈希本身不授予访问权。`get`/`remove` 只能使用自己的引用；最后一个引用释放时删除物理文件，激活时清理无引用残留并核对引用计数。
- `cache` 是独立于持久 GORM KV 的进程内 JSON 缓存，`set(key, value, ttlMilliseconds)`、`get`、`delete`、`clear` 均按调用方隔离；TTL 到期自动失效，不进入备份，重启后为空。
- 配额由可信宿主配置且默认无限：实例总配额与每插件配额统一计入数据库表、KV、私有文件与资产（插件资产按逻辑引用计，实例只计唯一物理内容）。读、删除、同大小与缩小操作在达到或超过配额时仍允许，增长会被拒绝；并发写跨服务串行化并原子回滚。访客服务没有修改配额的入口，配额配置与用量通过宿主 `Runtime.PluginQuota()` 及可信管理 API/插件管理页面暴露。

## 内置插件管理（Phase 4A）

管理客户端通过已鉴权的 `GET /api/instances/{id}/plugins/native` 读取当前实例的内置插件清单。请按返回的 ID 和顺序展示，使用 `enabled` 表示显式启停意愿，用 `state` 判断运行状态。例如 `balance-query` 可以同时为 `enabled=true` 和 `state=waiting`。`POST` 到同一路径并传入 `{"id":"balance","action":"disable"}` 可以停用提供方，恢复时使用 `enable`。依赖变化不会覆盖用户意愿。社区插件实现同名服务不会获得内置插件的身份、配置或管理权限。

清单只包含当前运行时实际注册的定义。没有装配旧业务引擎的宿主仍可管理资源插件，选择装配模型服务时也可管理 Model Router；依赖旧业务对象的插件不会因此自动注册。清单缺项不代表插件数据可以清理，数据所有权以资源总览为准。扩展按公共服务名声明依赖，不要从内置插件列表推断服务是否可用。

使用 `history-tools` 的管理开关可以同时停用 `search_chat_history` 和 `read_tool_history`。重新启用后仍尊重各工具原有的开关。该插件只控制检索，不影响归档写入。两个工具名在停用期间仍由系统保留，TypeScript 扩展不能注册同名工具，也不能通过插件 ID 获取会话档案。

## 清理、残留、备份与恢复（Phase 3C）

宿主集中管理每个所有者（调用方插件 ID）的持久数据，业务插件无需实现导出代码。停用、卸载默认保留存储表、KV、`data/` 私有文件、资产引用与用量；重新安装同一插件 ID 会复用原数据。显式清理（插件卸载弹窗中默认未勾选的破坏性复选框，或插件管理页面的残留清理确认）只删除该所有者的逻辑/物理表、KV、私有文件、资产引用（最后一个引用释放后删除物理 blob）、存储版本和用量/配额记录，不影响其他所有者和共享物理资产；内置原生插件不可卸载，也拒绝清理。管理页面同时显示实例与各所有者配额/用量并允许可信设置（0 表示无限）。

实例全量备份默认包含所有插件所有者（含停用和已卸载的残留数据），也可按插件选择筛选插件所有者；该下载仍是完整实例 ZIP，会包含实例设置、私聊/群聊记录、记忆与档案、会话状态、贴图等私有实例数据，只过滤插件所有者部分及其对应文件/资产。归档中的插件部分保存插件 ID、发布版本、来源、配置/计数与启用意图、可信社区插件制品字节及摘要、数据版本、声明式表结构与结构化行、KV、仅 `data/` 的持久私有文件，以及去重一次的资产物理字节；不包含 `cache/`、`temp/`、原生二进制或有效社区授权。旧备份仍可恢复。

按插件还原到已有实例前检查归档哈希、制品身份/摘要/信任与数据版本；目标版本更高时拒绝降级且不修改数据。没有显式选择时默认覆盖全部插件；提供非空选择映射时未列出的插件默认跳过并保持原数据、引用与授权。每个插件可选覆盖为快照、跳过保留当前，或使用可信本地注册的插件级纯数据合并能力（通过每实例生命周期的 `pluginlife.Definition.MergeBackup` 声明，无跨实例全局注册；回调只接收无权限、无 SQL/宿主的分离数据快照，校验身份、版本、声明支持版本与资源结构后复用覆盖事务/回滚）；无能力时明确拒绝且不猜测业务合并。未选中所有者和共享资产引用保持不变；全部跳过时不重启运行时；失败回滚并可由持久状态重建用量。离线恢复社区插件只接受现有信任列表核验通过的制品，恢复制品与配置/启用意图但撤销全部授权并保持停用；重新授权并启用前不会运行，依赖它的必选消费者保持等待。原生内置插件继续使用默认授权。受控 TypeScript fixture 的数据库/KV/文件/资产同样经该集中备份与恢复验证，不新增任意脚本安装或稳定 SDK/API 承诺。

## 表情包服务（API 1.1）

[随附实现](examples/sticker/plugin.ts) 通过 [表情包适配器](examples/sticker/adapter.ts) 把两个工具、`policy` / `observe` / `collected` 订阅和 `{ guidance, resumeSummaries: true }` 元数据注册在同一个 Cordis Effect 中。Host 核验包并负责授权，不信任插件自报身份。表情包工具接收顶层 `{ name, args, activity, confirm }`；[工具类型](examples/sticker/types.ts) 仅暴露下列窄接口：

- `call.read(offset)` 分页读取当前实例已批准的图片元数据。单条旧素材超过页预算时，`large` 代替整条记录；从 `call.readPart(offset, 0)` 起依次读取描述和关键词，`continued` 仅表示末尾关键词在下块继续，读完后再递增 `offset`。插件滚动检索全文，仅保留匹配所需尾部和候选展示前缀。
- `call.send(id)` 仅为当前会话准备一张库内图。检索时可用 `call.send(id, offset)`，若 ID 超出 Bridge 预算，SDK 改用本次调用中已完整读取的素材位置。确认候选时仍传回完整 ID；超过 4 KiB 的发送请求仅引用本次工具参数，由 Host 重新解析 ID 并检查素材，不沿用上轮位置。若转义后的 ID 连页头也无法容纳，`large.id` 为 `null`，仍照常检索；确认列表在该匹配项处按原预算截断。调用中可以分页，但只能请求一次发送或采集；Host 仍须检查授权、会话、来源、隔离状态和取消，并在安全检查后通过单次 Hook 交付。空结果不是 ACK。候选查询不发送，最多返回 20 条、32 KiB；`utf8Prefix` 用于按 UTF-8 预算截取完整字符。
- `observe` 决定群消息自动采集（25%），`call.collect` 请求管理员显式采集。两者均选择重复图加权、新图请求 Host 视觉总结，`resumeSummaries` 请求处理待总结、上传与手动重试。只有 Host 确认采集后才由 `collected` 生成工具回执；格式化失败或插件已停用时，Host 返回已提交的素材 ID 和去重结果，不重试采集。没有路径、URL、模型凭据或任意目标接口。
- `policy` 按实例维护两种计数模式、宽限和提示，按本轮上下文返回重试或配对意图。只有到期且 `send_message` 紧邻 `send_sticker` 时要求联合准备；贴纸 ACK 清零，普通 ACK 消耗宽限。`STICKER_ACTIVITY=0` 只禁发，不禁采集。

管理员必须明确授予全部会话共享旧库的权限，包含群自动采集、跨会话选图和 Host 视觉处理。切换到 TS 后，停用或撤权不会自动恢复 Go。更换已审核版本后重新授权；回滚须显式恢复原包或 Go，不能重放消息或采集请求。

## 清单与升级

每份示例包含 `main.ts`、[metadata.yml](examples/local/metadata.yml) 和 [permissions.yml](examples/local/permissions.yml)。`metadata.yml` 中的 `main: main.js` 指打包后的入口，不是源码路径。`permissions.yml` 的每项必须显式写 `name` 和非空 `reason`。构建仅接受这五组固定清单，拒绝重复键、额外字段和未经审核的权限；不把未知作用域静默丢弃。部署包为一个 UTF-8 JSON 对象，含 `metadata`、权限名称数组 `permissions` 和 `main.js` 字符串；说明文字留在源码供审查。来源由 Host 判定，不从清单读取。

| 源码                               | 制品                 | 插件版本          | 声明                      | 对输入 `hi` 的行为                              |
| ---------------------------------- | -------------------- | ----------------- | ------------------------- | ----------------------------------------------- |
| [随附](examples/bundled)           | `bundled.json`       | `builtin` 1.0.0   | `demo.echo`               | `hi`                                            |
| [本地](examples/local)             | `local.json`         | `localdemo` 1.0.0 | `demo.echo`               | `hi`                                            |
| [本地升级](examples/local-upgrade) | `local-upgrade.json` | `localdemo` 1.1.0 | `demo.echo`、`demo.count` | 仅调用 `demo.count`；计数初值为零时返回 `hi #1` |

表情包有两份独立固定摘要的随附制品。`sticker.json`（`sticker` 1.0.0）按权重随机选图，候选按库顺序列出；[替代版本](examples/sticker-upgrade) `sticker-upgrade.json`（`sticker` 1.1.0）从库末尾优先选图，候选逆序。两者均声明 `agent.tools.register`、`agent.plugin_context.modify`、`stickers.read`、`stickers.collect`、`stickers.summarize`、`messages.send`。

各实例初始关闭，管理员在声明范围内显式授权后启用。升级版保留 `demo.echo` 声明是为了演示增量授权；新增 `demo.count` 或扩大范围必须重新确认，旧授权不能代替新授权。卸载撤权但保留业务数据和审计，删除业务数据需要另行确认。恢复备份后需重新验包和授权。

SDK/API 按 SemVer 演进，独立于插件自己的 `version`、Host 版本、数据库版本和内部 Bridge v1。P7 样例固定 `api_version: ^1.0.0`，即兼容稳定 API `>=1.0.0 <2.0.0`。表情包两个版本都要求 `^1.1.0`；插件版本号不等于 SDK 版本。样例未加 `frostagent_version`；若清单显式约束 Host，未知的 Host 版本不能满足它。由 Host 在激活前检查兼容性。Host 接受完整 SemVer 的精确匹配（包括预发布版）；稳定版另支持 `^` 和以空格分隔的 `>=`、`>`、`<`、`<=` 比较条件交集。不支持省略版本段或 `||`。

这次实验性 TypeScript 源码 API 更新与已安装制品的兼容是两回事。新 Host 对旧协议的兼容仅限 `494a0a9` 固定的五份原始制品摘要；批准绑定整包字节，不会转移给重新构建或修改后的制品，即使名称和版本未变。旧 Host 不运行新制品；新制品须通过支持它的 Host 重新核验和批准。

## 手动热重载

在实验构建的「插件管理」页，选择运行中的插件，点击「热重载」并确认实例与版本。Host 用已安装的同一份制品重建运行时，保留授权和持久数据，重置 JS 内存状态。新运行时准备失败时，仍有效的旧运行时继续服务。切换成功后取消尚未提交的旧调用，已提交的操作不重放。

重载不会读取工作区里的源码、重新打包或替换版本。修改示例代码后仍需经过构建、审核和升级授权。请求中断时先刷新状态，不要自动重复提交。

## 查看运行资源

在「插件管理」页点击「刷新」，查看运行中插件的资源快照。调用耗时包括同步等待 Host 的时间。累计分配量包含已经释放的分配，超过 32 MiB 也可能正常。判断存活内存压力时请参考引擎最近一次测量和内存限额命中次数。

热重载成功后，新运行代重新统计。以计数版示例为例，重载后插件的调用次数从零开始，已保存的业务计数仍然保留。插件停用后不再提供快照。

## 构建与验证

在仓库根目录使用 Node.js 22 和根 `package.json` 锁定的 pnpm：

```sh
pnpm install --frozen-lockfile
pnpm --filter frostagent_core typecheck
pnpm --filter frostagent_core build
pnpm --filter frostagent_core test
pnpm exec eslint libs/frostagent-core
pnpm exec prettier --check libs/frostagent-core
go test ./internal/plugins/artifacts
go test -tags plugins,purego ./internal/plugins/...
go test ./internal/pluginquota
go test -tags plugins,purego ./internal/pluginresources
go test ./internal/pluginbackup
go test -tags plugins,purego ./internal/modelservice/modelts
go test -tags plugins,purego ./internal/instance -run 'TestPluginFullBackup|TestPluginManagementAPI|TestPluginBackupRoundTripPostgresInstance'
```

`build` 用固定版本 Cordis `4.0.0-rc.15` 和 esbuild `0.25.12` 把 SDK、适配器、示例一起打包。输出到 [internal/plugins/artifacts](../../internal/plugins/artifacts)，不提交五个生成包。先核对该目录已提交的 `trust.json` 中的整包 SHA-256，再写入制品；普通构建不更新信任列表。实验 Host 构建前先执行此步。随附包由 Host 嵌入，本地包通过同一实验管理流程安装，不要复制散装 JS 或自行改写 JSON（包括换行）。

默认 Host 只使用 `internal/plugins/artifacts` 校验制品和净化旧备份，只嵌入 `trust.json`。`plugins` 构建才包含随附制品、脚本调度和社区插件管理。两种构建共享身份及摘要校验，离线恢复不会带回审批摘要、会话授权或执行权限。

只有在主动变更并审查示例、SDK 或构建依赖后，才由维护者执行 `pnpm --filter frostagent_core update-trust`，复跑上述验证，并将源码和 `trust.json` 的变更一并审核。摘要不符时先排查输入和工具版本，不要在 CI 中自动刷新。更新本地摘要不能让已构建的 Host 信任新包。

`test` 在 Node 中执行生成的 `P7.dispatch` 并模拟 Bridge，覆盖 Cordis 启停、多工具和多订阅、授权拒绝、异常回复、策略替换与回滚、候选字节预算、计数与宽限、采集、换目录与 CRLF 重建及篡改拒绝。`go test -tags plugins,purego ./internal/pluginpoc -run '^TestStickerVM'` 用 MoeJS 加载同一批已核验的表情包制品。它不能替代实验 Go Host 的真实实例、权限与持久化测试，也不代表可安全执行不可信代码。
