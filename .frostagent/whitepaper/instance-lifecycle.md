# 实例启动与资源生命周期

`Manager.New` 先恢复注册表和复制事务，为每个实例建立管理条目。正常启动时，已启用实例直接经过 `Enable` 构建一次运行中的 runtime；停用实例构建一次已取消的管理 runtime，继续提供配置和状态接口。正在删除或路径恢复失败的实例不启动。

启用失败时沿用 `Enable` 的失败回退：停止失败 runtime，尽可能保留读取最新配置的停用管理 runtime，并记录错误。配置损坏不会阻止健康实例启动，损坏配置仍能经管理接口修复后重新启用。这个异常回退可能再次尝试构建，不属于正常启动的重复初始化。

启停、重启和 `Manager.Close` 继续通过现有的 `Runtime.Stop` 与 MCP 生命周期释放资源；已经运行的实例重复启用不会重建。回归测试包装真实 runtime 构造器，统计两个启用实例与一个停用实例的构建次数，同时覆盖停用配置修改、启停取消及损坏配置修复。真实平台连接重连与长期负载资源观测属于集成验证。

## 插件运行代、服务与扩展边界

每个实例的 `runtimeAssembly` 持有一个 `pluginlife.Manager` 和一个实例级 `events.Hub`，事件 Hub 在装配时绑定同一生命周期管理器。生命周期管理器负责实例内插件运行代、服务注册表、依赖图与清理顺序。事件 Hub 负责订阅、中间件和分发。宿主构造时仍预检静态模块、路由和工具。插件按 `Definition` 声明身份、来源、版本、依赖和激活函数，每次激活生成独立 `Run`。插件身份（ID、来源、版本）与服务身份分离。服务以稳定公共名称和操作名寻址，消费方不依赖提供方插件 ID。

内置 Go 插件随二进制编译，可在实例内启停，不能卸载。旧受信 TypeScript P7 制品继续沿用原有管理、信任与授权流程，默认构建不链接 JS 引擎。普通扩展入口使用同一套运行代、服务、事件和工具机制。真实的受控 TypeScript 实验适配器已通过这条入口运行，只接受仓库内固定摘要的 fixture，尚未开放为第三方安装渠道或稳定 SDK。新增入口不改变既有工具的默认行为。

### 服务声明、依赖与操作

定义可用 `ProvidesServices` 静态声明本插件提供的公共稳定服务名，用 `RequiresServices` / `OptionalServices` 声明公共稳定服务名依赖。旧的 `Key{Plugin, Name}` 插件局部导出依赖继续保留，供未迁移插件使用。公共名称与插件 ID、操作名相互独立。激活时必须通过 `ProvideService(name, operations)` 将每个声明服务恰好提供一次，并给出非空操作表。缺少声明、重复提供或提供未声明名称都会被拒绝。服务注册在提交时原子生效，失败不会留下部分服务。

消费方通过 `ServiceByName(name).CallOperation(ctx, operation, input)` 调用服务操作。未知操作返回操作不可用错误，已退休句柄返回已退休错误，不会因过期调用而 panic。必选服务缺失时插件处于 `waiting`，提供方出现后自动激活。显式停用的插件保持停用。必选依赖成环时拒绝闭环参与者并保留诊断路径，不阻断无关插件。可选依赖不阻塞激活，变化通过 `ChangedService` 通知，`ServiceByName` 为实时视图。必选服务句柄固定在激活时绑定的提供方运行代。

原生 `balance` 通过该机制提供 `configured` 与 `query` 操作。`balance-query` 消费这些稳定服务名并持有 `balance_query` 工具。真实替换验证中，停用原生 `balance` 后 `balance-query` 进入 `waiting`。注册受控 TS provider 后，`balance` 由该 provider 提供，`balance-query` 以新运行代恢复 `active`，真实 `balance_query` 工具返回 provider 结果 `{"balance":777}`。停用该 provider 并重新启用原生 `balance` 后，`balance-query` 恢复原提供方与工具。

### 服务冲突与提供方替换

同一公共名称同时只能有一个已提交的 live 提供方。不同插件 ID 的候选声明已被占用的服务名时，在不可逆发布阶段之前返回结构化 `ServiceConflict`，其中包含服务名、现有提供方及其运行代、候选及其运行代。现有提供方不受扰动，候选回滚清理。宿主不会按加载顺序静默择一，也不会自动进行冲突切换。真实 `balance` 替换测试覆盖了冲突路径。原生 `balance` 仍活跃时，新 provider 声明 `balance` 返回 `ServiceConflict`，原 provider、旧句柄与 `balance-query` 保持可用。显式停用原生 `balance` 后，旧句柄失效并返回已退休错误。

同一插件 ID 的新运行代是唯一允许的提供方重叠。宿主先准备候选，在准备阶段构造新代、复核发布条件与服务冲突，但不影响已发布的旧代。提交时原子地解绑旧提供方并绑定新提供方。取消或准备失败则保留旧代并清理候选。切换提交后旧句柄和旧代失效，迟到结果被拒收，已提交的业务操作不重放。替代 provider 返回无效结果类型时返回错误，不使消费方 panic，provider 保持活跃。

跨插件更换提供方须由可信宿主管理操作先显式停用或移除原提供方。依赖它的消费方先撤销权限并按顺序清理，提供方随后释放。名称空出后再启用新提供方，仍启用的消费方会按公共名称重新解析并激活。已显式停用的消费方不会被自动启用。当前管理界面没有提供方选择、冲突切换确认或配置流程，冲突通过宿主管理结果暴露。

### 事件、中间件与生命周期

每个实例的事件 Hub 在启动前即可接受订阅，`Start` 后才开始分发。关闭后拒绝新订阅和分发。Hub 支持宿主或模块订阅与绑定精确运行代的 `SubscribeRun`。运行代订阅随该代结束自动撤销。未发布、挂起、失败或跨实例的运行代不可见。订阅可以 `prepend` 到队首。分发前固定订阅快照并 pin 相关运行代。撤销和取消会传播到监听器上下文，旧代回调不能因切换获得新代权限。事件参数为每个监听器隔离深拷贝，循环引用在本次拷贝内保持。无法安全隔离的类型会被拒绝，且不把内容写入错误或日志。跨插件调用保留取消信号和截止时间，不传递宿主私有值。受控适配器还会传递不带权限的调用链标记。若下游沿这条调用链再次请求仍在等待它的同一个 VM，宿主拒绝该调用，而不是等待 VM 超时。无关请求仍按原有规则排队。

分发模式语义如下：

- `Emit`：广播通知，不等待监听器完成；每个监听器在独立、受作用域跟踪的任务中运行，慢监听、失败或 panic 不会阻塞或破坏其他监听器。
- `Parallel`：并发调用全部监听器并等待完成；结果按注册顺序返回，各监听器错误隔离并合并返回。
- `Serial`：按注册顺序逐个调用；遇到首个有效结果（非 `nil` 且不为 `false`）即短路返回，错误会停止后续监听器。
- `Bail`：在 Go 同步监听契约下与 `Serial` 共用短路语义，`Call.Mode` 保留区别供语言适配器处理异步/等待语义。
- `Waterfall`：按中间件链执行。只有此模式允许 `Next`：`Next(ctx, args...)` 每个调用最多一次，不传参数时转发当前参数（包含此前对参数的修改），传入参数时替换下游参数；最内层无更多监听器时返回首个参数或 `nil`。保留后重放、重复调用或对已结束分发调用会分别返回对应错误，不会重跑下游。显式传入的上下文的取消与截止时间会约束下游，但不能切断上游各跳的取消源；每一跳在继续前都会同步检查取消与撤销，避免已取消的监听器仍启动下游工作。

运行时代理关闭时先关闭生命周期管理器，再关闭事件 Hub 并等待已准入的回调返回，随后关闭实例作用域和其余模块；关闭后不接受新回调。监听器错误、panic 和故障名可被记录，但不会记录事件参数内容。

### 普通扩展工具（方案 C）

旧插件制品继续使用 `plugin__<PluginID>__<LocalName>` 工具命名，不迁移，也不改变旧适配器、显式回滚和投递规则。同一本地名可在不同插件 ID 下共存。旧工具的实例工具开关和已有配置按原名称保留，不因普通扩展或服务迁移而重命名、合并或改写。普通扩展使用实例级共享的模型可见名，名称须符合宿主规定的标识形状，并避开宿主全部工具及别名、`mcp__` 与 `plugin__` 前缀，以及装配兼容层保留的业务名称。新增业务保留名由宿主装配提供，不由扩展抢占。

每个普通扩展运行代通过 `PrepareExtension` 整体准备，提交前不可见。同一候选内重名、与现有可见工具重名，或替换未匹配同所有者、同实例、预期旧句柄时均返回冲突。整组原子发布成功后才可见，失败候选不留下部分注册。同一扩展的新代可以原子替换旧句柄，发布后旧句柄和旧代失效。请求快照固定该请求看到的注册代。通用工具运行时在准入时验证请求快照、当前策略和注册检查，并用精确注册指针确认实例、所有者与运行代。`Handle.CheckExtensionCall` 可供 Go 适配器在执行期显式复核精确句柄和当前授权，框架不会自动为所有 Go 工具结果再执行一次检查。受控 TS 适配器在工具入口、`CallTool` 进入 VM 前与取得 VM gate 后、每次桥接副作用前以及接受结果前显式复核。外部工具结果只作为数据返回，不能携带宿主消息投递或其他特权字段。

管理目录可以列出动态发布的扩展工具。未提供 `ModelVisible` 时，沿用原注册检查决定目录可见性，默认行为不变。显式提供 `ModelVisible` 时，宿主前台限制与会话授权仍生效，目录发现再按该策略独立决定。显式可见工具在实例工具开关停用后仍可出现在模型目录，但执行会重新通过完整检查并因停用被拒。被隐藏的工具既不进入模型目录，也不能凭已知名称直接绑定或调用。前台扩展工具还拒绝主动回复、模拟、临时会话和子代理等上下文。宿主在准备与请求快照边界统一施加这些策略，适配器自身仍保留实时授权与作用域检查。

### Go 与受控 TypeScript 扩展入口

Go 入口使用正式构建可用的生命周期与工具接缝。插件 `Definition`/`Activate` 获得 `Run`，用 `ProvideService`、`Own`、`Go`、`Every` 等登记服务与资源。宿主适配器通过 `toolruntime.Registry.PrepareExtension` 或 `llm.Engine` 的扩展宿主准备普通工具组，并交给 `Run.Stage` / `StagePrepared` 在提交期发布。Go 到 Go 的服务调用保持原生值传递，不要求经过 JavaScript 引擎或 JSON 序列化。

TypeScript 已有真实的受控实验适配器 `NewControlledExtensionDefinition`，接在实例运行时的正式生命周期与工具接缝上。该入口只接受 `extension-provider`、`extension-consumer`、`extension-storage`、`extension-storage-fail` 和 `extension-resources` 这几份仓库内固定摘要的 fixture。脚本启动声明必须与宿主保存的服务、操作、事件、工具和能力规格一致，否则拒绝。构造定义需要宿主运行时和 `SessionAllowed` 授权回调。激活前，宿主核对引擎、事件 Hub 和运行代是否属于同一个运行时。仅实例 ID 相同不足以证明归属。工具出现在目录中或被执行前，宿主都要确认请求来自前台，且会话、平台和操作人身份完整，并通过 `SessionAllowed` 检查。缺少字段或未获批准统一按不可用拒绝，handler 不会被调用。

宿主能力使用 `CapabilityGate` 的 `Stage` 与 `Commit`。候选准备只预留授权，不影响活跃旧代。提交失败或中止会保留旧代与旧授权。提交成功后安装新授权并撤销同插件旧代授权。宿主 handler 只拿到宿主签发的 `CapabilityScope`，其中包含实例、插件、制品身份与摘要、运行代和宿主请求标识。调用方上下文值和宿主私有值会被剥离。撤销或取消会立即取消在途调用。handler 即使忽略取消并迟到返回，结果也会被拒收。服务调用、事件 `next`、能力调用和工具执行每次桥接都重新核验身份、运行代、授权与撤销。该入口的内部线路是本阶段私有实验协议，不是长期跨语言契约。它不改变旧 P7 制品信任，也不允许任意目录、任意脚本或未经固定摘要校验的源码安装。普通第三方安装、稳定 SDK/API 兼容承诺和正式跨语言协议均未开放。

### 内置存储插件与服务（Phase 3A）

编译进二进制的原生 `storage` 插件在实例生命周期中提供公共稳定服务 `storage`。它可被宿主显式停用并重新启用，但 `Source=Native` 使其不能卸载。插件复用实例共享的 `storage.DB` 连接，以 GORM 在 SQLite（modernc/purego）和 PostgreSQL 上生成同样的声明式操作；业务插件只能调用服务操作，拿不到数据库句柄或原始 SQL。服务操作的实例由宿主装配时提供，调用方插件 ID 由 `pluginlife` 在调用边界注入的 `ServiceCaller` 提供，不从请求参数读取，也不携带调用方其他上下文值。

服务提供 `declare`、`define`、`create`、`select`、`update`、`remove`、`aggregate`、`batch`、`transaction`、`kv_set`、`kv_get` 与 `kv_delete`。`declare` 是插件级声明：一个 `storageVersion` 携带该插件全部逻辑表与顺序 `migrations`，用于激活阶段或显式版本演进；`define` 只保留常规安全声明（新表、可空或带默认值的新列、普通索引），不接受版本号或迁移。`define` 接受逻辑表名、逻辑字段名（包括 camelCase）、常见类型（string/text/integer/unsigned/float/boolean/json/datetime）、主键与自增、默认值、可空及普通/唯一索引；`select` 支持字段投影、声明式 `where`、排序、limit/offset，`update`/`remove` 同样使用声明式条件，`aggregate` 支持 count/sum/avg/min/max 与分组，`batch`/`transaction` 用声明式操作序列原子执行。`ctx.storage.db` 与 `ctx.storage.kv` 是受控 TypeScript SDK 的同步语法；Go 侧通过 `pluginstorage.ForRun(run)` 调用相同操作。

受控 TypeScript 脚本在激活阶段的 `start` 中调用 `ctx.storage.declare(...)` 只记录声明，不发生访客桥接；宿主解析并核对脚本声明与宿主保存的 `ExtensionSpec.Storage` 完全一致后，在发布服务、事件、工具和宿主回调之前，以可信宿主桥接调用 `storage.declare`。文件工具输入和普通访客桥接不能调用 `declare` 或携带迁移。Go 插件在激活 `Activate` 中通过同一公共 `Client.Declare` 路径声明。`Service.callable` 对 `Hold()` 中的消费方无条件拒绝所有服务调用，包括激活返回前和封存后的 `storage.declare`，因此 held 激活不会创建表、写所有者记录或调用任何提供方；这类需要存储声明的受控运行代必须在宿主批准后的非 held 激活中声明，非存储 held 流程保持不变。声明校验失败、降级、held 拒绝或迁移失败都会中止消费方激活，不发布工具或回调，已提交的旧版本与数据保持不变。

每个实例与消费方插件 ID 组合拥有独立的 `storageVersion`、表元数据和 KV 命名空间；同一逻辑表映射到按所有者哈希命名的物理表，实例之间、插件之间、以及替换后的存储提供方之间都不会共享数据。版本独立于插件发布版本。读取到更高版本时在任何迁移前直接拒绝降级。自动结构演进只允许新表、可空或带默认值的安全新列和普通索引；类型变更、删除字段/表、唯一索引及重命名等破坏性变化需要显式提升版本并提供顺序迁移。字段声明中的 `legacy` 数组允许在提升版本后把旧列重命名为新逻辑名；最终多表核对与版本号更新在同一事务提交。`declare` 的顺序迁移逐版本独立提交：每个成功版本及其步骤在进入下一版本前原子落库，后续版本失败会保留上一个成功版本并可重试；最终版本迁移、所有声明表的核对（含多表 `legacy`）与最终版本号仍为一个原子事务。存储元数据会与物理列、主键/自增、可空性、默认值和精确逻辑类型核对，未匹配显式迁移的合同变化会被拒绝，失败不会覆盖元数据。显式迁移支持删字段/表、改类型、显式改动字段属性或主键、声明式数据变换、建表、拆表和合表。JSON KV 持久化在数据库表中。

内置存储插件只在自身查询上通过内部 GORM 连接适配器传递 PostgreSQL `QueryExecModeDescribeExec`，不修改共享连接池上其他使用方的查询执行模式，也不依赖错误字符串重试写入。未经后续备份阶段接入前，含插件存储数据的实例仍会被完整备份/恢复的未知表校验拒绝，避免静默遗漏；实例删除校验只精确识别内置存储元数据表布局及由目录记录按所有者和逻辑名重新计算、且与目录一致的生成物理表，不信任前缀，任何同名/相似命名的外来表继续按未知表拒绝，删除在同一事务中完成并检查目录遍历错误。

### 文件、资产与内存缓存内置插件（Phase 3B）

编译进二进制的三个独立原生插件 `files`、`assets`、`cache` 与 `storage` 一起注册在实例生命周期中。它们同样可被宿主显式停用并重新启用，但因 `Source=Native` 不可卸载；停用提供方会按现有依赖撤销规则退休消费方，重新启用后以新运行代恢复。公共稳定服务名分别为 `files`、`assets`、`cache`，操作集合与 Go 客户端（`pluginresources.FilesForRun` / `AssetsForRun` / `CacheForRun`）及受控 TypeScript SDK（`ctx.files` / `ctx.assets` / `ctx.cache`）完全一致，所有者始终是 `pluginlife` 在调用边界注入的调用方插件 ID。

`files` 为每个实例与调用方插件 ID 建立独立物理命名空间和私有虚拟根 `data/`（默认，持久）、`cache/`（可重建）、`temp/`（临时，提供方激活时清理）。路径只接受虚拟相对路径，拒绝绝对路径、`..` 与反斜杠，所有访问经由 `os.Root` 限制在私有根内，包括阻止符号链接逃逸；支持 `mkdir`、字节 `write`/`read`、`list`、`move`、`remove`，仅使用本地文件系统，不提供任意宿主机路径或远程存储。受控桥接以 Base64 承载字节，SDK 暴露 `Uint8Array`。

`assets` 以 SHA-256 内容哈希在同一实例内做物理去重，但 `put(bytes)` 每次都返回由宿主生成的独立随机不透明引用 ID，引用与权限按调用方插件 ID 持久隔离，哈希本身不授予访问权。`get`/`remove` 只匹配调用方自己的引用；最后一个引用释放时删除物理二进制，提供方激活时清理无引用残留并核对引用计数。并发引用增删在同一实例配额锁与数据库事务内串行化，物理文件只在最后一个引用提交删除后移除；不同实例各有独立目录与元数据行，不跨实例共享。

`cache` 是独立于持久 GORM KV 的进程内 JSON 服务，`set(key, jsonValue, ttlMilliseconds)`、`get`、`delete`、`clear` 全部按调用方隔离；TTL 到期后读取视为不存在，删除与清空只影响调用方，进程或运行时重建后为空，不进入任何备份。它不使用 Redis 或 S3。

### 插件资源配额与受信配置/用量接缝

`pluginquota.Manager` 为每个实例串行化跨 `storage`、`files`、`assets` 的持久写，并按实例与调用方插件 ID 持久化可选上限（0 表示无限，默认无限）。用量快照在每次受配额约束的写入前后从持久状态重新计算：插件声明表的逻辑值字节、KV JSON 字节、私有文件字节与资产逻辑引用字节计入插件；实例总用量只把唯一物理资产内容计一次，因此两个插件各引用同一个 2MB 资产时两个插件各计 2MB、实例只计 2MB。达到或超过上限时读取、删除、同大小覆盖与缩小仍允许，只有增长会以 `ErrQuotaExceeded` 拒绝；数据库写入在单事务内校验并在失败时回滚，`define`/`declare` 的每个模式事务（包括逐版本独立提交的迁移）也执行同一前后校验并在失败时回滚该步的 DDL、数据、目录与版本，文件与资产在持锁状态下先校验后写入，因此并发跨服务写不会越过上限，重启后用量与上限从持久数据恢复。默认不限额时在既有实例锁下只查询适用上限并跳过高成本的全量扫描；`Limits` 只读取配额配置，按需 `Usage` 仍从持久状态准确计算。PostgreSQL 的配额扫描使用 `QueryExecModeDescribeExec`，避免模式变化后 `SELECT *` 复用失效的缓存计划。

配额配置与用量只通过可信 Go 接缝 `Runtime.PluginQuota()`（`SetInstanceLimit`、`SetPluginLimit`、`Limits`、`Usage`）暴露给后续 Phase 3C 管理 UI；公共服务没有修改配额或指定所有者的操作，访客无法抬高自己的配额。资源元数据表（`plugin_asset_blobs`、`plugin_asset_refs`、`plugin_resource_quotas`）沿用插件存储元数据的精确布局校验与实例删除清理；在 Phase 3C 备份接入前，非空资源元数据同样使完整备份/恢复的未知表校验拒绝，避免静默遗漏。

### 权限、资源归属与清理

依赖服务只授予使用提供方导出能力的权限，不授予停用、移除或替换提供方的管理权。提供方替换、停用与移除由可信宿主管理调用发起。受影响的消费方先撤销权限、取消在途调用并清理。提供方在消费方完成清理或初始化回滚前不释放自身资源。`Manager.Disable` 等宿主管理调用保留第一阶段的同步停用屏障，会等待相关消费方清理和候选代回滚完成后再返回。`Own` 登记的清理按逆序执行，后台任务、定时器和事件订阅随运行代取消。服务、工具和宿主能力调用都固定提供方、消费方或当前授权的运行代。跨插件调用丢弃宿主私有值，保留取消信号、截止时间和不带权限的防重入标记，并同步复查取消与撤销。受控 TS 桥接路径在返回结果前再次复核，迟到结果被拒收。清理失败会聚合报告，但不会撤回已经成功的发布，也不会重放已提交的业务操作。

宿主能力门禁可独立撤销授权并立即取消在途调用。撤销不等待处理函数返回。门禁锁不会在插件或处理函数执行期间持有。输入输出是受限的文本/JSON 数据。处理函数只看到宿主签发的请求归属，看不到请求携带的私有上下文。可信宿主仍须遵守清理约定。`Own` 清理回调只释放本代资源，不应反向同步停用或替换上游提供方。这是可信 Go 宿主的调用约定，不是对恶意闭包的沙箱。

### 受控验证

安装工作区依赖并生成 Go 协议代码（`buf generate --template buf.gen.yaml`）后，在仓库根目录执行以下命令。`build` 会准备 Go 测试需要嵌入的原有受信制品。

- `pnpm --filter frostagent_core typecheck`
- `pnpm --filter frostagent_core build`
- `pnpm --filter frostagent_core test`
- `go test -tags plugins,purego ./internal/pluginpoc -run '^(TestExtension|TestCapability)'`
- `go test -tags plugins,purego ./internal/pluginstorage`
- `go test ./internal/pluginquota`
- `go test -tags plugins,purego ./internal/pluginresources`
- `go test -tags plugins,purego ./internal/instance -run 'ExtensionAdapter|TestNativeBalancePublicServiceReplacement|TestBalancePublicServiceContextBoundaryAndDiscoveryCancellation|TestPluginLegacyEchoArtifactsCoexist|TestBuiltin.*PluginRuntimeLifecycle'`
- `go test ./internal/toolruntime ./internal/llm -run '^TestExtension'`

`pnpm --filter frostagent_core test` 会从源码重新构建并核对所有已提交的受控 fixture bundle（包含 Phase 3B 的 `extension-resources`）。只有主动修改并审查受控 fixture 源码后才运行 `node libs/frostagent-core/extension-fixture.mjs --write` 重建 fixture，并一同审查结果。这些 fixture 不是生产 Host 制品，不进入旧 `internal/plugins/artifacts` 或旧信任列表。受控验证详情与扩展边界见 [SDK README](../../libs/frostagent-core/README.md)。

### 兼容性与尚未完成的架构目标

旧的插件局部 `Key` 导出、`plugin__` 工具命名、P7 制品格式及原有信任、授权、审批和热重载流程保持兼容。五份原始固定摘要不变，不因新服务名或普通扩展入口而重写或迁移。旧插件与普通扩展可在同一实例共存。旧工具同名共存与配置保留见“普通扩展工具（方案 C）”。旧插件功能迁移按业务逐步进行。

仍未完成、留待后续阶段决定的目标包括：正式跨语言契约与稳定 TypeScript SDK/API 兼容承诺；面向普通第三方的安装、制品信任、权限与沙箱边界；服务冲突选择、提供方替换确认及插件配置管理界面；插件存储的备份/恢复与卸载/数据保留界面；业务模块迁移到统一服务/事件/工具插槽的顺序；以及最终 Core 边界、消息与注册标准。依赖追踪与资源撤销参考 deepseek-harness 的 [Cordis 服务](https://github.com/deepseek-ai/deepseek-harness/blob/9e7a0955611d0ce6ad198b8b750cbb90ee1d120b/docs/cordis-tutorial/03-services.zh.md)和[生命周期与 effect](https://github.com/deepseek-ai/deepseek-harness/blob/9e7a0955611d0ce6ad198b8b750cbb90ee1d120b/docs/cordis-tutorial/02-lifecycle-and-effects.zh.md)。
