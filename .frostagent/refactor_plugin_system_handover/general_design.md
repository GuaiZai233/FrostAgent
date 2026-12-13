# FrostAgent 解耦与插件系统总体设计

> 状态：Architecture Proposal / Handover Design  
> 目标仓库：`GuaiZai233/FrostAgent`  
> 对应工作分支：`refactor/plugin_system`  
> 对应 PR：[#442](https://github.com/GuaiZai233/FrostAgent/pull/442)  
> 文档性质：施工总设计，不代表所有技术选型已经冻结。  
> 最后更新：2026-12-12

---

## 0. 文档目的与边界

FrostAgent 分为 **Host、Core Plugin、Community Plugin** 三层。Go Host 负责让一次对话安全地跑完。随程序分发的 Core Plugin 实现官方业务，Community Plugin 提供社区扩展。两类插件都用 TypeScript 编写，通过同一套 `frostagent_core` SDK 调用 Go。

以表情包为例。插件决定什么时候推荐哪张图，Host 检查当前会话能否发图、调用平台并等待确认。停用插件后，模型看不到它的工具，Agent 不再催促模型发表情包，普通文字对话照常进行。以后改选图规则，只需更新插件。§2 说明职责划分，§11 的 P8 规定怎样把现有业务迁出去并验证结果。

### 0.1 核心目标

1. **Agent Core 与具体业务实现解耦**：Agent 执行循环不直接依赖 OneBot、MCP Manager、SQL Store、Sandbox 或 JS Runtime 的具体实现。
2. **工具定义、注册、执行统一**：Go 内置工具、MCP 工具、插件工具使用统一的描述和调度契约。
3. **Runtime 装配模块化**：新增或替换一个子系统不再要求持续修改一个巨型 `buildRuntime()`。
4. **能力通过受控接口提供**：插件只能调用 Go Host 明确开放的 Capability，不能取得宿主内部对象。
5. **生命周期可管理**：模块、工具注册、事件订阅、任务和插件实例具有明确的 owner、状态、取消和释放语义。
6. **兼容既有行为**：重构不得悄悄改变消息交付、安全门禁、记忆隔离、计费、历史提交、静默、封禁、沙箱失败关闭等既有语义。
7. **分阶段可回滚**：每项业务独立迁移和验证。JS Runtime 不可用时，Host 仍能启动、管理实例并处理基础对话，明确标出不可用的插件功能（§2.1）。
8. **交付官方业务插件**：将选定的现有业务迁入随程序分发的 TypeScript Core Plugin，移除 Engine 中对应的业务分支。

图中 SDK、Cordis 和 Bridge 是两类插件共用的调用路径。社区插件可以直接使用 SDK，无需安装某个官方业务插件。

```text
┌──────────────────────────────────────────────────────┐
│                 Community Plugin                     │
│                                                      │
│    天气插件    游戏插件    签到插件    第三方扩展       │
├──────────────────────────────────────────────────────┤
│                    Core Plugin                       │
│                                                      │
│    表情包    记忆    Skills    主动感知    内置工具     │
│    官方维护、随程序分发的业务插件                       │
├──────────────────────────────────────────────────────┤
│                frostagent_core SDK                   │
│                                                      │
│       Context / Service / inject / Effect            │
│                  Cordis Runtime                      │
├──────────────────────────────────────────────────────┤
│              Versioned DTO / Host Bridge             │
├──────────────────────────────────────────────────────┤
│                    Go Host                           │
│                                                      │
│   实例管理       Agent Engine       模型路由           │
│   会话管理       存储               计费               │
│   平台连接       安全审查           权限校验           │
│   工具注册表     事件分发           Plugin Manager     │
└──────────────────────────────────────────────────────┘
```

### 0.2 非目标

首轮不做以下事情：

- 不将 FrostAgent 拆成微服务；优先采用模块化单体。
- 不把所有 Go 子系统都改造成插件。
- 不把 Agent Loop 移交给 TypeScript。
- 不承诺进程内 JS 插件具备 OS 级安全隔离。
- 不在第一阶段实现插件市场、自动故障转移、多语言运行时或跨插件 RPC。
- 不为追求“纯净架构”而一次性重写全部业务逻辑。
- 不以抽象层数量、interface 数量或目录数量作为解耦完成度指标。

---

## 1. 现状与主要耦合点

以下以当前 `main` 基线及 PR #442 当前工作分支为审计起点。实际施工前，每个阶段仍须以该阶段最新 base/head 重新核对代码，不得把本文的路径示意当成永久不变的事实。

### 1.1 Runtime 装配集中

当前 `internal/instance/runtime.go` 中的 `buildRuntime()` 承担了大量工作，包括：

- Runtime Scope 和实例配置初始化；
- 模型路由及不同 workload 的 Provider 创建；
- Memory、Session、Reflection、Group Compaction 等子系统初始化；
- Security Controller 的实例级 Provider 装配；
- 内置工具实例化和注册；
- Sandbox、Sticker、Skills、MCP 等能力初始化；
- Engine 及管理 Service 的装配。

这使得实例构建过程同时知道大量子系统的具体构造方式和依赖细节。新增一个能力容易继续扩大该函数，并使启动顺序、资源所有权和失败回滚越来越难以理解。

**改造方向**：保留 Instance Manager 对实例生命周期的管理职责，将具体模块构造迁移到 Runtime Builder 和独立 Runtime Module。最终让实例入口只负责提供配置、共享基础设施和调用 Builder。

### 1.2 Agent Engine 知道过多业务实现

当前 `internal/llm/agent.go` 中的 Engine 除了模型循环和工具调度，还直接持有或了解记忆、MCP、Skills、Sandbox、安全、计费、模型路由、会话、主动感知等具体组件。

这导致两类问题：

- Engine 的单元测试需要理解越来越多业务组件；
- 新能力容易通过给 Engine 增加字段和分支接入，而不是通过稳定的依赖契约接入。

**改造方向**：把 Engine 收敛为一次 Agent Run 的协调器。它可以依赖少量由 Core 定义的接口，但不应依赖业务包的具体实现。外围的 Run Preparation、Policy、Hooks、Tool Dispatcher 和 Result Committer 负责接入各业务能力。

注意：这不是把 Engine 拆成一堆无意义的小 interface。只有当依赖需要替换、独立测试、隔离边界或具有不同生命周期时才抽象。

### 1.3 Tool Registry 抽象尚未统一

当前至少存在以下概念交叠：

- `internal/tools` 中的工具定义和 Registry；
- `internal/llm` 中的 `ToolExecutor`；
- `buildRuntime()` 中临时构造的工具 map；
- MCP 工具发现和适配；
- Engine 面向模型请求生成工具列表并执行工具。

当前 `ToolExecutor.Execute(args string)` 没有显式接收 `context.Context`，不利于统一超时、取消和调用生命周期。工具定义、模型可见性、权限检查、执行与撤销也需要一个统一的所有权模型。

**改造方向**：建立独立 Tool Runtime，统一定义、注册、快照、授权和 Dispatch；旧工具通过兼容 Adapter 迁移，不一次性重写所有工具。

### 1.4 资源所有权分散

Scope、事件订阅、定时任务、后台 goroutine、工具注册、外部进程、平台连接等资源分布在不同子系统。重载和卸载时，如果没有统一的 owner 和清理顺序，容易出现：

- 已卸载组件仍收到事件；
- 旧 generation 的回调迟到并产生副作用；
- 资源泄漏或重复释放；
- 运行中的调用与配置/权限变更发生竞态。

**改造方向**：所有可释放资源都必须有明确 owner，释放操作幂等；组件生命周期和插件 generation 由 Go Host 统一管理。

---

## 2. 目标架构与依赖规则

### 2.1 三层各自负责什么

**Host** 的实现随 Go 主程序编译。实例启停与配置、Agent Engine 主循环、会话与取消、模型路由与计费、存储、平台连接、安全审查与审计都留在 Host。Host 还负责 Plugin Manager、权限校验、工具注册表、事件分发和受限 Host Bridge。插件可以请求执行操作，最终授权、执行和确认由 Host 负责。

**Core Plugin** 由官方维护，随程序分发。把可独立变更的业务策略写成 TypeScript 插件。每个插件声明自己的依赖、权限和配置，由 Plugin Manager 管理启停和版本。随程序分发不授予额外权限。

**Community Plugin** 由社区开发，按需安装。它与 Core Plugin 共用 SDK、Cordis 依赖管理、工具注册、事件订阅、权限检查和资源回收机制。只有显式依赖某个插件提供的 Service 时，才需要该插件先就绪。

[插件发现](plugin_discover.md) 还区分核心插件、官方单独发布的扩展和社区来源。官方单独发布的扩展也走通用插件安装流程。维护者、下载地址和插件自报的名称都不能代替 Host 授权。

#### 现有业务怎么拆

| 业务 | 编译进 Go Host 的能力和约束 | 迁入 Core Plugin 的业务策略 |
|---|---|---|
| 表情包 | 图片存储、平台能力检查、发送和确认、主动回复限制 | 收集、选图、提示频率和 `send_sticker` 工具实现 |
| 记忆与反思 | 按实例和会话隔离数据、校验读写权限、持久化、模型调用和计费 | 何时提取记忆、如何检索和组织片段、何时反思 |
| Skills | 沙箱隔离、资源限制、取消、沙箱不可用时拒绝执行 | 选择技能、组织提示和编排执行步骤 |
| 主动感知 | 调度任务、会话状态、发言限制和出站审查 | 判断何时发起对话、提供本轮上下文 |
| 内置工具 | 统一注册与调度、权限门禁、静默与封禁等控制决策 | 搜索、查询等普通业务工具的参数处理和业务逻辑 |

以表情包为例，插件用 `agent.plugin_context.modify` 提供自己的提示，用 `agent.tools.register` 注册工具。注册工具不会自动获得发图权限。实际发送还需 `messages.send` 授权，由 Host 按 §5 执行批次检查和交付确认。停用插件后，工具、提示和订阅一起撤销。如果 Engine 仍在统计发图次数、决定何时催促发图，这项迁移就没有完成。

#### 停用、替换与故障

- 管理员可以停用业务插件。Host 显示受影响的功能和依赖，缺少必需 Service 的插件暂停运行，无关插件继续工作。卸载代码与删除数据分开处理。
- 替换实现时，管理员先停用原提供方，再选择提供兼容 Service 的插件并单独授权。新插件不继承旧插件的权限、私有数据或保留工具名。名称冲突按 §4 拒绝注册。
- JS Runtime 不可用时，Host 仍能管理实例、处理基础文本对话、取消会话、结算和审计。管理端标明缺失的插件功能，模型看不到失效工具。不可跳过安全检查、误报成功或自动切回已停用的 Go 实现。

### 2.2 依赖规则

下文的 **Core** 或 **Agent Core** 指 Host 内部的 Go 引擎和契约。**Core Plugin** 指随程序分发的 TypeScript 业务插件。**`frostagent_core`** 是两类插件访问 Host 的公共入口。三者分别负责执行对话、实现业务和提供 API。

1. Core 不导入具体 Platform Adapter、Provider Adapter、MCP、Sandbox、JS Runtime 或 SQL 实现包。
2. Adapter 可以依赖 Core 契约，并将外部协议转换为 Core 类型。
3. Runtime Module 可以依赖 Core 契约及其需要的业务实现，但不能反向让 Core 依赖 Module。
4. Plugin Runtime 只能通过 Host Bridge 访问宿主能力。
5. Host Bridge 不向插件暴露 Go 指针、数据库句柄、平台客户端、AccessStore、环境变量或 Engine 实例。
6. 跨层调用必须有明确的接口、DTO 或 Adapter，不允许通过全局变量和隐式单例绕过依赖边界。
7. 不为了“分层”把仅有一个实现、没有替换需求、也没有独立测试价值的普通函数包装成 interface。

### 2.3 包边界与目录建议

以下是目标目录示意。迁移时优先复用现有稳定包，只有在边界确实改变时才移动文件，避免大规模纯目录搬迁。

```text
internal/
  core/
    agent/             # Agent 请求、结果、Run 协议和控制决策
    tool/              # Tool Definition / Result / Executor 契约
    event/             # 规范事件和事件接口
    capability/        # 面向用例的能力接口
    identity/          # 可信调用身份与作用域类型

  agent/               # Core Engine 的具体编排实现（可分批从 llm 迁移）
    engine/
    pipeline/
    policy/

  toolruntime/
    registry.go
    registration.go
    snapshot.go
    dispatcher.go
    schema.go
    ownership.go

  event/
    bus.go
    subscription.go
    middleware.go

  runtime/
    builder.go
    module.go
    contribution.go
    lifecycle.go

  plugin/
    manager.go
    manifest/
    permission/
    protocol/
    runtime/
      javascript/

  host/
    bridge/
    capability/
    audit/

  adapter/
    onebot/
    telegram/          # 将来需要时再添加
    provider/
    storage/
    sandbox/

  instance/
    manager.go
    runtime.go         # 最终只保留实例 Runtime 外观及兼容入口
```

以上目录只描述 Go Host。`internal/plugin` 负责管理和加载插件，业务代码随各自的插件包发布。两类插件沿用[插件结构](plugin_sturcture.md)中的 `metadata.yml`、`permissions.yml` 和入口约定，TypeScript 编译后的默认入口为 `main.js`。

现有 `internal/llm`、`internal/tools`、`internal/memory` 等包逐步迁移。先用 Adapter 接入旧实现，再按 §2.1 拆出业务策略。

---

## 3. Core 契约

### 3.1 Agent Engine 的职责

Engine 只负责单次 Run 的控制流程：

1. 接收已经规范化的 Agent Request 和可信 Run Context；
2. 获取本次 Run 使用的模型路由/配置快照；
3. 请求模型并处理响应；
4. 将模型工具调用交给 Tool Dispatcher；
5. 根据 Tool Result 和 Control Decision 决定继续、结束或终止；
6. 生成结构化 Agent Result。

Engine 不直接负责：

- 从 OneBot 收取消息；
- 直接写 SQL；
- 直接执行宿主 Shell；
- 直接访问 MCP Server；
- 直接管理 JS Runtime；
- 决定某个插件是否获得授权；
- 直接发送平台消息。

这些能力由 Host、Service、Policy 和 Adapter 提供。

### 3.2 推荐的接口形态

以下为设计草案，不是要求照抄的最终 API。正式冻结前需要根据现有调用路径和兼容要求调整。

```go
type Engine interface {
    Run(ctx context.Context, req AgentRequest) (AgentResult, error)
}

type ModelProvider interface {
    Generate(
        ctx context.Context,
        request ModelRequest,
    ) (ModelResponse, error)
}

type ToolDispatcher interface {
    Dispatch(
        ctx context.Context,
        invocation ToolInvocation,
    ) (ToolResult, error)

    Snapshot() ToolSnapshot
}
```

模型 Provider 复用现有 `core.LLMProvider` 能力，先审计其是否覆盖流式响应、Usage、工具调用、取消和模型元数据；不重复创建第二套供应商抽象。

### 3.3 Run Context 与可信身份

必须区分两种数据：

- **业务上下文**：session、platform、group、message、route 等本轮执行所需信息；
- **可信安全上下文**：Actor 身份、instance、授权范围、权限版本、调用来源等。

可信安全上下文由 Go Host 从真实 Ingress、内部调度器或已验证句柄构造。插件和模型参数不得自行声明或覆盖 Actor、授权主体和安全作用域。

建议结构：

```go
type RunContext struct {
    RequestID string
    InstanceID string
    SessionID string
    Route RouteContext
    // TrustedIdentity 由 Host 构造，不能从模型参数反序列化。
}
```

跨会话读取、跨会话发送、封禁等敏感行为必须使用可信上下文进行授权判断。

### 3.4 控制决策

正常工具结果与控制流结果必须分离。建议使用封闭的控制决策类型表达：

- Continue：继续 Agent Loop；
- Finish：正常结束；
- Silent：终止且不产生出站回复；
- Ban：由安全子系统完成授权和封禁，并按既有规则终止；
- Cancel：调用方取消或运行时生命周期取消；
- Failure：执行失败，按明确错误策略返回。

不得把 `stay_silent`、`ban_user` 等特殊语义简化成普通字符串，也不得让插件直接修改 Engine 的内部循环状态。具体枚举和失败语义在 P2 阶段根据现有行为测试冻结。

---

## 4. Tool Runtime 设计

### 4.1 统一工具模型

所有来源的工具都应转换为统一的 Tool Definition 和 Executor：

- FrostAgent 内置 Go 工具；
- MCP Server 暴露的工具；
- TypeScript 插件注册的工具；
- 将来其他受支持的工具来源。

工具来源不同，但模型看到的工具描述、参数校验、调用入口和错误模型应一致。

建议契约：

```go
type ToolDefinition struct {
    Name        string
    Description string
    Parameters  json.RawMessage
}

type ToolExecutor interface {
    Execute(
        ctx context.Context,
        invocation InvocationContext,
        input json.RawMessage,
    ) (ToolResult, error)
}

type RegistrationHandle interface {
    Dispose(ctx context.Context) error
}
```

工具名、Schema 和来源元数据由 Registry 保存。Executor 不应自行决定自己是否对模型可见。

### 4.2 Registry 的职责

Tool Registry 至少需要：

- 注册和撤销；
- 名称冲突检查；
- owner 校验；
- registration ID；
- plugin generation；
- Schema 校验；
- ACTIVE 状态和权限可见性；
- 不可变 Snapshot；
- 按 ID 精确撤销；
- 并发安全；
- 执行前二次校验。

工具可见性应由“注册有效、owner ACTIVE、依赖满足、授权有效、当前 Run 策略允许”等条件共同决定。

### 4.3 快照和并发语义

保留当前按模型请求刷新工具的语义。每次发出模型请求前，按当时的工具启用状态和 Run 策略重新确定可用工具及其定义，为该请求生成一致的不可变 Tool Snapshot。同一 Run 的后续模型请求应反映已经生效的变更，例如 MCP Server 或单个工具被禁用。

插件重载时创建新 generation：

1. 新版本完成校验和授权；
2. 注册新 generation；
3. 原子切换供后续模型请求取用的 Registry 视图；
4. 旧 generation 不再接收新调用；
5. 等待旧调用排空或取消；
6. 清理旧 generation 的注册和资源。

每次 Dispatch 仍需按当前状态检查工具是否可执行，包括禁用、撤销、owner 状态和 generation。旧快照只记录模型请求时可见的定义。副作用提交还须通过 §8.2–8.3 的有效性和权限检查。

沿用 MCP 热禁用回归的测试入口，在同一 Run 中确认首个模型请求包含该工具，然后在首请求发出后禁用 MCP，再处理首响应的工具调用。测试须同时断言远程执行次数为零、同一 Run 确实发出后续模型请求，且该请求已移除该工具定义。

### 4.4 兼容既有 ToolExecutionResult

迁移期间必须完整保留现有 `core.ToolExecutionResult` 的字段语义，至少包括：

- `Content`
- `MemoryWritten`
- `MessagePayload`
- `PlatformActionPayload`
- `HistoryRestricted`
- `RawResult`
- `HistoryRefID`

保留结构化结果及其提交时机。`MemoryWritten` 在持久化成功后才标记，消息成功在平台确认后才记录。

MCP 和插件等外部工具返回的文本及结构化内容默认都作为数据处理。字段名称、内容形状及外部自述的身份均不授予消息交付、平台操作或其他宿主副作用的权限。P0 审计现有旧执行器的结果识别。迁移时，仅对审计确认依赖该行为的旧注册，由兼容 Adapter 按原有约束保留。新增外部工具和通用结果转换不继承这个例外。兼容路径中待提交的副作用也必须绑定实际来源注册和有效调用，并通过 §8.2–8.3 的 Host 校验，消息交付沿用 §5.2。

### 4.5 迁移旧工具

先为旧 `tools.Tool` / `llm.ToolExecutor` 建立 Adapter。迁移过程应允许新旧实现并存，但同一个逻辑工具名在同一模型请求的 Tool Snapshot 中只能出现一个有效实现。

每个工具迁移都需要黄金测试，对比：

- 模型可见名称和 Schema；
- 参数解析和错误；
- 执行副作用；
- 计费；
- 历史写入；
- 会话 epoch；
- 取消行为；
- 失败语义。

---

## 5. Agent Pipeline 与副作用边界

### 5.1 推荐执行阶段

```text
Ingress Adapter
      |
      v
Normalize Request
      |
      v
Prepare Run Context
      |
      v
Ingress / Access Policy
      |
      v
Agent Engine Loop
      |
      +---- Model Provider
      |
      +---- 模型响应与工具批次门禁
                 |
                 v
           Tool Dispatcher
                 |
                 v
           Host Authorization
                 |
                 v
           Capability Service
                 |
                 v
           Adapter / Storage
      |
      v
Control Decision
      |
      v
Finalize / History / Usage
```

可按以下职责拆分实现：

- Run Preparer：整理输入、上下文、路由和本轮配置；
- Run Policy：安全、访问控制和执行限制；
- Model Gateway：模型请求、响应、Usage；
- Tool Dispatcher：工具选择、Schema 和执行；
- Effect/Commit Service：提交副作用并记录确认结果；
- Finalizer：历史、计费、统计和最终结果。

这些是职责边界，不要求每个职责都立即成为单独 package。

拆分后仍须在工具执行前保留以下门禁：

1. **模型调用结算。** 对需要计费结算且包含工具调用的模型响应，结算成功后才可分派工具。结算失败则终止该响应的工具执行。模型输出被截断且含有工具调用时，整批也不得执行。
2. **主动回复批次预检。** 执行任何工具前先检查整批调用，沿用现有工具限制和 `send_message` 例外。任一调用不符合条件，本批全部不执行。若之前已有确认送达的指定引用回复，保留该次交付并按既有规则结束，否则静默终止。
3. **受限运行归档。** 对已装配工具历史存储且具有可信归档 scope 的非临时会话，在启动执行器前必须写入状态为 `running`、标记为 `Restricted` 的工具历史。写入失败时阻止执行，并保留现有存储故障处理。临时会话可按现有权限读取工具历史，但不新增归档。在上述门禁中，临时会话只免除归档，适用的结算和批次门禁仍须通过。

### 5.2 副作用提交规则

消息发送、记忆写入、封禁、文件写入和外部进程启动都属于副作用。必须明确：

- 谁授权；
- 谁执行；
- 何时算成功；
- 失败是否可重试；
- 取消在什么时点生效；
- 是否存在不可逆提交；
- 如何审计。

以 `send_message` 为例，先从可信 Run Context 确定 Actor 和目标会话，完成适用的权限和 scope 校验、payload 校验及安全审查，交付前继续检查取消状态和会话 epoch。

兼容路径只调用一次现有 `SendHook`。该 Hook 是完整的交付入口，负责调用平台 Adapter、等待平台确认，并在确认成功后记录送达及相应的消息引用和历史（按既有规则暂存或归档）。Effect/Commit Service、Dispatcher 和 Finalizer 消费该次交付的结果，不能另发同一条消息或重复记录其送达和历史。现有独立的引擎计数和工具调用归档仍沿用原职责。

安全检查、SendHook 和平台确认不能被普通插件事件监听器绕过。迁移验收须有覆盖完整交付路径的回归测试，断言一次工具调用只触发一次平台发送，ACK 前没有成功记录，成功 ACK 后适用的送达记录和历史各只保留一份。收到失败 ACK 或等待 ACK 超时均不产生成功记录。

### 5.3 终止工具

`stay_silent`、`ban_user` 等特殊工具必须由 Go Engine 控制流显式识别。终止决策应明确：

- 是否允许与其他工具并发；
- 是否必须独占本轮；
- 失败时是否继续；
- 历史如何提交；
- 是否允许出站消息；
- 是否需要更新 session epoch。

这些语义应由现有回归测试保护，不能在工具 Registry 重构时顺手改变。

---

## 6. Runtime Builder 与模块生命周期

### 6.1 Runtime Module

模块负责构造自己的能力并声明对其他能力的依赖。Builder 负责依赖排序、统一装配、失败回滚和资源所有权。

建议接口：

```go
type RuntimeModule interface {
    Name() string
    Dependencies() []string

    Init(
        ctx context.Context,
        deps RuntimeDependencies,
    ) (RuntimeContribution, error)
}

type RuntimeContribution struct {
    Services []ServiceRegistration
    Tools    []ToolRegistration
    Handlers []HandlerRegistration
    Closers  []io.Closer
}
```

设计约束：

- Module 不直接修改 Engine 内部字段；
- Contribution 先校验再应用；
- 模块名和注册项必须唯一；
- 依赖缺失时启动失败，不允许静默使用 nil；
- 初始化失败时按逆序释放已创建资源；
- Close 必须幂等；
- 不允许未登记的后台 goroutine 逃逸出模块生命周期。

### 6.2 模块依赖

例如：

```text
StorageModule
  +-- SessionModule
  +-- MemoryModule
  +-- ToolHistoryModule

ModelRouterModule
  +-- AgentModule
  +-- VisionModule
  +-- ReflectionModule
  +-- SecurityGatewayModule

PlatformModule
  +-- MessageServiceModule

ToolRuntimeModule
  +-- BuiltinToolsModule
  +-- MCPToolsModule
  +-- PluginToolsModule
```

上图只说明 P3 过渡期的 Go 装配关系。迁移后，MemoryModule 保留受控的记忆存取，提取和反思策略由 Core Plugin 提供。Builder 构造 Plugin Manager 和 Runtime Adapter，具体插件及其 Service 依赖交给 §9 的加载流程处理。增加业务插件无需修改 Builder。

### 6.3 Lifecycle 与资源归属

模块至少有：

- New / Initializing；
- Active；
- Stopping；
- Stopped；
- Failed。

资源（listener、timer、job、tool registration、service registration、child component、process）必须记录 owner。资源释放顺序：

1. 阻止新调用和新事件；
2. 取消或排空在途调用；
3. 撤销工具和事件注册；
4. 停止任务和后台 worker；
5. 清理子组件；
6. 关闭底层连接和 Runtime；
7. 保留应保留的数据。

单项清理失败必须记录并继续清理其余资源。不得因为一个 Close 失败就跳过其他资源释放。

### 6.4 不引入过度 DI

首期使用显式构造函数和 RuntimeDependencies。只有在依赖管理确实复杂且可验证收益时才考虑 DI 容器。

Cordis 只用于 JS 插件 Runtime 内部的 Service / inject / Fiber / Effect，不成为 Go Host 的依赖注入框架。

---

## 7. Event Bus 设计

### 7.1 使用场景

Event Bus 用于模块间的通知、观察和扩展，例如：

- message.received；
- message.sent；
- agent.run.started；
- agent.run.completed；
- tool.invoked；
- tool.completed；
- memory.updated；
- plugin.lifecycle.changed。

同步且需要返回明确结果的业务操作仍通过 Service 接口调用，不要把所有函数调用改成事件。

### 7.2 事件模型

事件至少包含：

- event ID；
- event type；
- instance ID；
- timestamp；
- schema version；
- payload；
- trace/request ID；
- source/owner。

事件 payload 使用版本化 DTO，不携带 Go 指针或内部对象。

### 7.3 事件顺序和故障隔离

必须明确事件类型是同步还是异步、是否保证顺序、是否允许重复、失败如何处理。

- 安全门禁、消息发送前拦截等关键流程不能依赖普通异步订阅者。
- 普通观察事件的订阅者失败，不应无条件拖垮主对话流程。
- 事件消费者必须有 owner，卸载时取消订阅。
- 对可能重复投递的事件，消费者应根据事件 ID 或业务幂等键避免重复副作用。
- 插件不得通过事件伪造可信 Actor 或覆盖宿主安全上下文。

首期只实现当前确有需求的事件语义，不提前建设完整分布式消息系统。

---

## 8. Capability Services 与 Host Bridge

### 8.1 Capability 思路

插件不直接依赖 FrostAgent 内部 package，而是依赖稳定的业务能力，例如：

- messages；
- sessions；
- memory；
- security；
- storage；
- jobs；
- llm；
- tools；
- events；
- logger；
- sandbox。

每个 Capability 都是 Go Host 提供的受控入口。

### 8.2 Go Host Bridge

Bridge 接收版本化请求 DTO，验证调用来源、插件状态、generation、权限和 scope，再调用对应 Capability Service。

请求建议包含：

```json
{
  "protocolVersion": 1,
  "requestId": "request-id",
  "pluginId": "example.plugin",
  "generation": 3,
  "method": "messages.send",
  "payload": {}
}
```

身份由 Host 根据实际 transport/session 或不可伪造的调用句柄确认。请求 JSON 中的 `pluginId`、`generation` 和 `requestId` 等字段本身不授予权限。

对于工具调用发起的副作用请求，包括 §4.4 的兼容路径，Host 要把授权绑定到实际来源工具的注册（registration ID、owner 和适用的 generation）及仍有效的该次调用。Actor、实例、会话和 scope 取自该次调用的可信上下文（§3.3）。同一来源的并发调用分别校验，互不借用身份、scope 或授权。提交副作用前重查取消、会话 epoch（适用时）、注册及授权撤销状态。失效调用和已撤销注册或授权均不得提交新的副作用，已提交操作按 §8.3 保留审计记录。

验收须覆盖外部结果作为数据返回时无额外宿主副作用（包括消息发送和平台操作），以及已授权操作仅在该次调用的 scope 内生效。测试应验证同一来源的并发调用之间及不同实例、会话之间的隔离，并验证取消、epoch 失效或撤销后，尚未提交的操作不产生副作用。

响应使用稳定错误结构：

```json
{
  "requestId": "request-id",
  "ok": false,
  "error": {
    "code": "permission_denied",
    "message": "Permission is not granted",
    "retryable": false
  }
}
```

不得向插件返回内部堆栈、主机路径、密钥、SQL 细节或其他敏感数据。

### 8.3 权限校验

每次敏感调用必须同时满足：

1. Manifest 声明该权限；
2. 管理员明确授予该权限；
3. 实际调用位于授权 scope；
4. 插件和 generation 仍处于有效状态；
5. 配额和资源限制未超出。

TS SDK 的预检只用于开发者体验，不能代替 Go Host 校验。

权限撤销必须在副作用提交点生效。对于已经提交的不可逆操作，保留审计记录；对于尚未提交的操作，应拒绝继续提交。

### 8.4 高风险能力

以下能力需要单独审查和明确授权：

- `messages.send`；
- `messages.withdraw`；
- `groups.*`；
- `agent.turns.operate`；
- `agent.model.intercept`；
- `files.write`；
- `network.connect` / `network.listen`；
- `process.exec`；
- `agent.memory.write`。

`process.exec` 的无 OS 沙箱方案（Option A）没有可核实的 Maintainer 批准记录。该选项处于未批准状态，插件的 `process.exec` 能力保持禁用，待 §13 的决策明确后再处理。现有 P6 低风险 PoC 独立进行，无需开放进程执行能力。

---

## 9. JavaScript Runtime 与 Cordis

### 9.1 运行时边界

Go Host 持有 Plugin Manager、权限记录、Tool Registry、生命周期和真实副作用。JS Runtime 只执行插件代码，并通过受限 Bridge 调用 Go Host。

```text
Go Host
  |
  +-- Plugin Manager
  |     +-- Manifest / Permission / Lifecycle
  |
  +-- JS Runtime Adapter
        |
        +-- Runtime Instance
              |
              +-- Cordis Root Context
                    |
                    +-- frostagent_core
                    +-- Core Plugins
                    +-- Community Plugins
```

Plugin Manager 校验插件包、版本和授权后，由 Runtime Adapter 在 Cordis Root Context 中提供 `frostagent_core`。Cordis 按 `inject` 依赖装配插件的 Service，管理 Fiber 和 Effect。两类插件通过 `frostagent_core` 发起调用，Runtime Adapter 与 Go Host Bridge 双向交换版本化 DTO。Go 根据实际调用方校验权限并返回结果（§8.2）。

停用时 Go 按 §6.3 阻止新调用、取消或排空在途调用并撤销注册。Cordis 释放插件的 Effect 和 Service，Go 完成宿主资源回收。即使 JS Runtime 已崩溃，Go 也必须使旧调用失效。

### 9.2 MoeJS 选型验证

P6 仅对受信仓库示例评估进程内 MoeJS v0.1.1 纯 Go 解释器（无 JIT）。首轮累计分配硬中止未达标；Maintainer 后续批准的 [Option A](p6_acceptance_a.md) 区分每 VM 32 MiB 引擎存活量额度和每请求 32 MiB 累计分配的 Host 能力入口、输出门禁。后者不是即时中止，也不是 RSS 或 OS 隔离；[第二轮评估](p6_runtime_evaluation.md#第二轮option-a-重新验收) 仅在受控 PoC 范围通过，不批准生产装配、外部代码或 P7。此处 A 与 §8.4 进程执行选项无关。PoC 必须验证：

- Go 与 JS 的调用及 Promise 行为；
- Go context deadline 和取消能否传递；
- JS 同步死循环能否被可靠中断；
- 内存上限和资源回收；
- Runtime 异常是否影响其他实例；
- 插件启动失败和销毁是否可控；
- 并发调用与数据竞争；
- 长时间运行后的内存增长。

如果同步死循环无法安全中断，进程内 Runtime 不应被宣传为可安全运行不可信第三方代码。届时必须评估子进程隔离，或明确首期仅支持受信插件。

### 9.3 Cordis 的职责

Cordis 只管理插件 Runtime 内部：

- Context / Service；
- inject 依赖；
- Fiber；
- Effect；
- 插件内部事件。

Go Host 仍是最终生命周期和权限权威。Cordis Effect 的释放不能替代 Go 侧对 registration、job、process 和在途调用的清理。

首期固定 Cordis 版本或 vendor，记录上游 commit 和本地补丁；Loader/HMR 单独评估，不作为 PoC 的前置条件。

### 9.4 SDK 稳定性

Core Plugin 和 Community Plugin 都通过公开的 `frostagent_core` TypeScript SDK 访问 Host。SDK 只公开 FrostAgent 自己的类型和能力，隐藏 MoeJS API、Cordis 内部类型和 Go 运行时细节。官方业务需要新能力时，先定义公开接口、权限和失败行为，再接入插件。禁止为官方插件保留绕过 Bridge 的私有调用路径。

未来更换 JS Runtime 时，只需替换 Runtime Adapter 和 SDK 兼容层，不应要求插件开发者重写业务代码。

---

## 10. Platform、Provider、Storage 与 MCP Adapter

### 10.1 Platform Adapter

平台 Adapter 负责将平台协议转换为 FrostAgent 规范事件和消息操作。

Core 不认识 OneBot 的具体事件 JSON、WebSocket Client 或平台 SDK。

但平台特有能力不应被粗暴压成一个最低公分母接口。应区分通用消息能力和平台扩展能力，并通过能力声明或可选接口表达差异。

### 10.2 Model Provider Adapter

优先复用现有 `core.LLMProvider` 和模型路由体系。适配层需要保留：

- Chat / Responses 等不同协议的正确映射；
- 工具调用和结构化输出；
- 流式响应；
- Usage 和计费；
- 超时、取消和重试语义；
- Provider 特有能力与限制。

模型路由和 workload 选择仍由 Host/Router 管理，插件不能通过任意指定内部 Provider 来绕过授权或计费策略。

### 10.3 Storage Adapter

业务 Core 不直接持有 SQL DB。Storage Capability 负责实例和插件数据的隔离、事务和持久化。

首期不需要抽象出一个可以支持任意数据库的通用 ORM。重点是隔离数据访问边界、明确事务语义和插件命名空间。

### 10.4 MCP Adapter

MCP 作为一种外部工具提供者接入统一 Tool Runtime：

```text
MCP Manager
   |
MCP Tool Discovery
   |
MCP Tool Adapter
   |
Tool Registry
   |
Agent Engine
```

MCP 工具不能绕过 Tool Registry 的名称冲突、参数校验、权限和调用上下文检查。MCP Server 的工具描述属于不可信外部输入，必须进行 Schema 和大小限制。工具可见性和热禁用遵循 §4.3，外部结果按 §4.4 处理。

---

## 11. 迁移策略与阶段交付

P0–P5 先从 Go 代码里分离基础能力和业务策略，P6–P7 打通两类插件共用的调用和管理流程，P8 逐项迁移真实业务。P9 的热重载和其他语言运行时单独评估。每次切换都保留可验证的回滚步骤。

### P0：现状审计与行为基线

[现状审计与行为基线](p0_behavior_audit.md) 记录当前实现、迁移边界和验证入口。

交付：

- 当前模块依赖图和 §2.1 的逐项迁移清单，标记留在 Host 的能力、迁入 Core Plugin 的策略、所需权限、旧配置和数据归属；
- Runtime 初始化顺序和资源所有权清单；
- Agent Run 关键路径图；
- 工具清单、Schema 和特殊语义清单，包括 §4.4 中需保留结果识别的旧注册；
- 安全和副作用提交点清单，包括 §5.1 的执行前门禁和 §5.2 的既有交付职责；
- 黄金测试与回归测试计划。

通过条件：

- 关键既有行为有测试或明确的手工验证步骤；
- 标明已知缺口，不以“全量测试通过”掩盖没有覆盖的语义。

### P1：统一 Tool Contract / Registry

交付：

- 新 Tool Definition / Result / Executor 契约；
- Registry、Registration Handle、Snapshot；
- owner、generation 和权限检查入口；
- 旧工具 Adapter；
- Registry 并发和生命周期测试。

通过条件：

- 现有工具全部可通过 Adapter 接入；
- 同名冲突不会覆盖原工具；
- 每次模型请求使用一致的工具快照，同一 Run 内的 MCP 热禁用及 Dispatch 时的撤销检查通过 §4.3 的回归测试；
- 既有 ToolExecutionResult 字段语义保持不变，外部结果和旧注册的兼容路径遵循 §4.4；
- 旧工具 Adapter 保留 §5.2 的交付职责，通过一次发送和一次确认记录的回归测试。

### P2：拆解 Agent Engine

交付：

- Engine 最小依赖集合；
- Model Gateway；
- Tool Dispatcher；
- Run Policy / Hooks；
- Control Decision；
- Result Finalizer；
- 兼容旧入口的 Facade。

通过条件：

- 普通对话和工具循环行为不变；
- 静默、封禁、取消、最大迭代次数、Usage 和历史提交回归通过；
- §5.1 的结算失败、主动回复整批拦截、运行归档写入失败和临时会话归档豁免均有回归覆盖；
- Engine 不直接导入具体 Platform、MCP、Sandbox、SQL 或 JS Runtime 实现。

### P3：Runtime Builder 模块化

交付：

- RuntimeModule；
- Dependencies / Contribution；
- 依赖排序和重复注册检查；
- 统一 Close / Rollback；
- 原 buildRuntime 兼容入口。

通过条件：

- 模块初始化失败时之前已创建资源全部清理；
- 释放幂等；
- 实例 Enable / Disable / Rebuild 语义不变；
- 多实例互不污染。

### P4：Capability Services 与 Event Bus

交付：

- 真实需要的 Capability 接口；
- 规范事件模型；
- 同步/异步事件规则；
- owner 和订阅生命周期；
- 事件失败隔离与幂等处理。

通过条件：

- 关键安全和消息流程不依赖异步观察者；
- 事件订阅可撤销；
- 插件无法伪造可信上下文；
- 多实例隔离通过测试。

### P5：Adapter 边界整理

交付：

- Platform Adapter 边界；
- Provider Adapter 边界审计；
- Storage Capability；
- MCP Tool Adapter；
- Sandbox Capability。

通过条件：

- 替换 Adapter 不需要修改 Agent Core；
- 失败、取消、Usage 和平台交付语义保持不变。

### P6：JS Runtime PoC 与 Host Bridge

交付：

- MoeJS PoC 评估报告；
- Runtime Adapter；
- 版本化 Bridge 协议；
- Cordis Root Context；
- 最小 frostagent_core；
- 一个低风险示例插件，无需启用 §8.4 中待决策的 `process.exec`。

通过条件：

- 示例插件能注册、调用和撤销工具；
- Host 侧权限校验有效，覆盖 §8.2 的无额外副作用、并发 scope 隔离及失效调用拒绝；
- 插件无法获取 Go 内部对象；
- 超时、取消、死循环和内存限制测试达到预先确定的安全标准。

### P7：插件管理和 SDK

本阶段适用 [Maintainer 批准的四项 A](p7_acceptance_a.md)，独立于 P6 的实验结论。仅对显式 `plugins` 构建和受信仓库制品实施，不开放通用第三方安装。见[来源与完整性](signature.md)、[版本边界](version_control.md)、[共享 SDK 及示例](../../libs/frostagent-core/README.md)、[验证与回滚](p0_behavior_audit.md#13-p7-插件管理和-sdk)。

交付：

- Manifest 校验；
- 安装、启用、禁用、卸载；
- 权限授权和变更确认；
- 插件数据目录；
- SDK 文档和示例；
- API 版本兼容策略。

通过条件：

- 新增权限必须重新授权；
- 插件卸载后旧调用、任务和注册失效；
- 插件数据保留/删除策略明确；
- 安装来源和代码完整性检查完成；
- 随程序分发和单独安装的插件使用相同的 SDK 和加载流程。对同一项未授权的操作，两类插件都被 Host 拒绝。

### P8：把现有业务迁入 Core Plugin

第一项表情包的实验范围见 [Maintainer 批准的四项 A](p8_sticker_acceptance_a.md)。[行为对照、切换、复验与回滚](p0_behavior_audit.md#14-p8-第一项表情包)记录了两份受信制品在同一 `plugins,purego` 构建中的使用方式。默认构建保留 Go 实现。插件作者可参考[公开 SDK 与表情包示例](../../libs/frostagent-core/README.md)。

记忆与反思、Skills、主动感知和普通业务工具仍按 P0 清单逐项迁移。每项业务独立交付，低风险示例插件只能用于验证 P6。

1. **记录旧行为。** 对照 P0 清单，列出工具名、配置、数据、提示、订阅、定时任务和失败行为。确定旧版本可读取哪些数据，必要时先备份再迁移。
2. **拆出业务。** 在公开 SDK 上补齐缺少的受控能力。将策略、工具和订阅放入随程序分发的 TypeScript 插件包，保留 Host 的强制检查。删除 Engine 中对应的专用分支。
3. **切换并验证。** 用相同输入比较新旧实现。切换前停止旧实现并撤销注册，同一实例内只允许一个实现处理该业务。回滚时先停用新插件，再按已验证的步骤恢复旧版本及兼容数据，避免重复发送或写入。

以表情包为例，前三项检查使用同一份 Go 可执行文件，随后验证替换和版本回滚。

| 操作 | 预期结果 |
|---|---|
| 启用随程序分发的插件 | 旧配置和图片仍可用，工具只注册一次，发送、确认和历史符合 §5.2 |
| 停用插件 | 下一次模型请求不含该工具和提示，旧回调不能发图，普通对话正常 |
| 更换选图策略后重新加载插件 | 新策略生效，无需修改 Engine 或重新编译 Go，可通过重启实例完成加载 |
| 加载未获发送权限的替代插件 | Host 拒绝发图，原插件的授权不会转移 |
| 恢复旧版本 | 原配置和数据可读，每次调用只由一个实现处理 |

P8 按清单逐项验收。每个已迁移插件都要覆盖启停、权限撤销、依赖缺失、数据兼容和回滚。仅完成 Go 模块拆分或成功运行一个演示插件，不能视为完成业务迁移。

### P9：热重载与扩展运行时

P0–P7 稳定后可独立评估以下能力，P8 不依赖它们：

- generation 原子切换；
- HMR；
- 资源观测；
- 子进程隔离；
- Python / Lua / WASM 等其他 Runtime Adapter。

不得让 HMR 或多语言支持阻塞首个可用插件版本。

---

## 12. 测试、质量门禁与验收

### 12.1 测试层次

- **Unit**：Registry、Schema、权限判断、Control Decision、生命周期状态机。
- **Component**：单个 Runtime Module 与 Adapter。
- **Integration**：模型工具调用到 Go Host Capability 的完整链路。
- **Regression**：对照旧实现的行为黄金测试。
- **Concurrency**：并发注册/撤销、按模型请求更新工具快照、重载和取消。
- **Security**：伪造身份、越权 scope、路径逃逸、网络重定向、旧 generation 调用。
- **Failure Injection**：数据库失败、Provider 超时、平台交付失败、插件崩溃和资源清理失败。

### 12.2 每个 PR 的要求

每个阶段 PR 必须说明：

1. 本次改变的架构边界；
2. 旧实现和新实现的迁移关系；
3. 对公开行为和兼容性的影响；
4. 新增/修改的回归测试；
5. 实际执行的 tests；
6. build、lint、type-check 结果（与 tests 分开报告）；
7. 未覆盖的风险和回滚方式。

涉及并发和生命周期时必须运行相关 `-race` 测试。Build 成功不能替代测试通过。

### 12.3 全局验收指标

重构完成后应满足：

- JS Runtime 未启用或启动失败时，Host 能独立管理实例并完成基础对话、取消、计费和审计，插件功能明确显示为不可用；
- P0 清单中确定迁移的业务已交付为随程序分发的 TypeScript Core Plugin，逐项通过 P8 验收；
- 两类插件通过同一套 `frostagent_core` SDK 和版本化 Bridge 调用 Go，停用某个业务插件不会中断无关业务；
- Engine 不依赖具体平台和插件运行时；
- 工具来源统一且有明确 owner；
- Runtime Module 可独立初始化和释放；
- 插件只能通过 Host Bridge 调用能力；
- 权限由 Go Host 最终校验；
- 插件卸载后无旧 generation 副作用；
- 现有安全、消息、记忆、计费、历史和多实例行为不回退；
- 新增普通工具/插件不需要修改 Agent Engine；
- 新增模块不需要继续扩张巨型 Runtime Builder。

---

## 13. 需要 Maintainer 明确的决策

下列事项不能由 Coder 在实现过程中自行默认，应在相应阶段开始前冻结：

| 议题 | 需要决定的内容 | 当前建议 |
|---|---|---|
| Core Plugin 分发 | 各插件的默认启用状态、能否单独卸载、升级和替换的兼容范围 | 随程序提供默认版本，逐插件记录，新增权限必须重新授权 |
| Core 包迁移 | 继续复用 `internal/core`，还是逐步拆分子包 | 先复用，避免无意义搬迁 |
| Agent Engine | 保留 `internal/llm` 作为兼容 Facade 多久 | 迁移期间保留，稳定后再决定 |
| Tool 命名 | 内置工具和第三方工具命名空间 | 内置保留名；第三方使用稳定 plugin namespace |
| Event 语义 | 同步/异步、顺序、重复、失败传播 | 首期只实现确有需要的语义 |
| Runtime Module | 是否允许第三方 Go Module 动态装载 | 首期不允许，第三方扩展走 JS Bridge |
| MoeJS | 死循环中断、内存限制和崩溃隔离是否达标 | 受信示例按 §9.2 的 A 验收；不据此冻结生产选型或声称进程隔离 |
| Cordis | vendor 或锁定版本及补丁策略 | 受控 PoC 精确锁定 `4.0.0-rc.15`，不 vendor；来源与补丁策略见 [评估](p6_runtime_evaluation.md) |
| 插件信任 | 第三方插件安装来源、签名和信任等级 | 未验证来源不自动执行 |
| 进程执行 | 是否批准 `process.exec` 的无 OS 沙箱方案（Option A） | 未获批准，保持禁用。P6 低风险 PoC 可独立进行（§8.4） |
| 网络 | 内网、回环、云元数据、重定向及 listen 策略 | 默认拒绝敏感目标，连接前后复核 |
| 数据生命周期 | 卸载时插件数据、任务、审计保留/删除规则 | 代码卸载与数据删除分离 |
| 热重载 | 在途调用排空、取消和提交点 | 先完成 generation 机制，再启用 HMR |

本文中标为“建议”的内容不是已经获得 Maintainer 批准的产品决策。尤其是权限缺省语义、网络策略、进程执行风险和数据保留政策，必须在实现前确认。

---

## 14. 首个实际施工切片

建议从 **P0 + P1** 开始，不立即引入 MoeJS 或 Cordis。

第一批 PR 的范围：

1. 完成当前工具系统和调用链审计；
2. 冻结 Tool Definition、Tool Result 和 Executor 的最小契约；
3. 实现独立 Registry、Registration Handle 和 Snapshot；
4. 为现有 Go 工具提供 Adapter；
5. 保留旧 Engine 入口；
6. 补充注册冲突、撤销、并发快照和结果语义测试。

第一批 PR 明确不做：

- JS Runtime；
- Cordis；
- Manifest 安装器；
- 权限 UI；
- 热重载；
- 全量 Agent Engine 重写。

原因是先验证工具边界能否从当前 Engine 和 Runtime 中独立出来。这个切片风险可控，而且即使最终更换插件 Runtime 方案，也不会浪费。

---

## 15. 施工原则总结

1. **先建立边界，再迁移实现**：不要先搬目录、换框架，再试图理解依赖。
2. **先统一契约，再增加运行时**：Go、MCP、JS 工具先统一进入 Tool Runtime。
3. **先保护语义，再拆职责**：所有副作用和控制流都有回归测试。
4. **Host 是权限权威**：插件 SDK 预检不能代替 Go 授权。
5. **资源必须有 owner**：注册、订阅、任务、进程和连接都可追踪、可撤销。
6. **失败关闭但不能误报成功**：尤其是消息交付、记忆持久化、沙箱和安全动作。
7. **模块化单体优先**：不为抽象而引入微服务和重量级 DI。
8. **兼容迁移而非一次性重写**：新旧实现通过 Adapter 并存，逐阶段切换。
9. **每阶段独立验收和回滚**：测试、构建、lint 和类型检查分别报告。
10. **未决事项显式记录**：Coder 不擅自替 Maintainer 决定长期安全边界和公开行为。

最终目标不是让 FrostAgent 拥有最多的抽象层，而是让每个模块只依赖它真正需要的能力，让替换、扩展、测试和故障隔离不再要求理解整个系统。
