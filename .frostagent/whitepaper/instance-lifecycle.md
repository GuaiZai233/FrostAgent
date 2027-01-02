# 实例启动与资源生命周期

`Manager.New` 先恢复注册表和复制事务，为每个实例建立管理条目。正常启动时，已启用实例直接经过 `Enable` 构建一次运行中的 runtime；停用实例构建一次已取消的管理 runtime，继续提供配置和状态接口。正在删除或路径恢复失败的实例不启动。

启用失败时沿用 `Enable` 的失败回退：停止失败 runtime，尽可能保留读取最新配置的停用管理 runtime，并记录错误。配置损坏不会阻止健康实例启动，损坏配置仍能经管理接口修复后重新启用。这个异常回退可能再次尝试构建，不属于正常启动的重复初始化。

启停、重启和 `Manager.Close` 继续通过现有的 `Runtime.Stop` 与 MCP 生命周期释放资源；已经运行的实例重复启用不会重建。回归测试包装真实 runtime 构造器，统计两个启用实例与一个停用实例的构建次数，同时覆盖停用配置修改、启停取消及损坏配置修复。真实平台连接重连与长期负载资源观测属于集成验证。

## 宿主与兼容构造（Phase 4A）

管理器为每个实例准备作用域、日志、数据库访问、配额、事件和一个插件生命周期管理器。`managedRuntimeBuilder(nil)` 不创建 Agent、OneBot、Memory、Sticker 或 MCP 连接。配置、日志、插件管理、备份、恢复和删除不依赖这些对象。没有在线会话快照存储时，包括待删除实例重启后没有运行时的情况，完整备份会只读合并 SQL 和本地快照，保留尚未同步的消息与重置记录。无法确定唯一版本时，备份会返回错误。

默认发行版仍传入 `configureLegacy` 构造未迁移的业务。兼容构造失败不会自动降级为无业务模式。分类器在发布时安装，停止时保留到回调排空，迟到的旧代只能释放自身的分类器。旧任务只在正式发布并启用后启动。新插件直接登记 `pluginlife.Definition`，资源通过 `Run` 登记和回收，不向兼容构造增加依赖字段。

## 插件运行代、服务与扩展边界

每个实例的 `runtimeAssembly` 持有一个 `pluginlife.Manager` 和一个实例级 `events.Hub`，事件 Hub 在装配时绑定同一生命周期管理器。生命周期管理器负责实例内插件运行代、服务注册表、依赖图与清理顺序。事件 Hub 负责订阅、中间件和分发。宿主不再维护静态业务模块图或检查业务对象是否齐全。候选运行时在私有路由表和工具目录中校验注册，失败时撤销候选并逆序释放已取得的资源。插件按 `Definition` 声明身份、来源、版本、依赖和激活函数，每次激活生成独立 `Run`。插件身份（ID、来源、版本）与服务身份分离。服务以稳定公共名称和操作名寻址，消费方不依赖提供方插件 ID。

内置 Go 插件随二进制编译，可在实例内启停，不能卸载。旧受信 TypeScript P7 制品继续沿用原有管理、信任与授权流程，默认构建不链接 JS 引擎。普通扩展入口使用同一套运行代、服务、事件和工具机制。真实的受控 TypeScript 实验适配器已通过这条入口运行，只接受仓库内固定摘要的 fixture，尚未开放为第三方安装渠道或稳定 SDK。新增入口不改变既有工具的默认行为。

### 服务声明、依赖与操作

定义可用 `ProvidesServices` 静态声明本插件提供的公共稳定服务名，用 `RequiresServices` / `OptionalServices` 声明公共稳定服务名依赖。旧的 `Key{Plugin, Name}` 插件局部导出依赖继续保留，供未迁移插件使用。公共名称与插件 ID、操作名相互独立。激活时必须通过 `ProvideService(name, operations)` 将每个声明服务恰好提供一次，并给出非空操作表。缺少声明、重复提供或提供未声明名称都会被拒绝。服务注册在提交时原子生效，失败不会留下部分服务。

消费方通过 `ServiceByName(name).CallOperation(ctx, operation, input)` 调用服务操作。未知操作返回操作不可用错误，已退休句柄返回已退休错误，不会因过期调用而 panic。必选服务缺失时插件处于 `waiting`，提供方出现后自动激活。显式停用的插件保持停用。必选依赖成环时拒绝闭环参与者并保留诊断路径，不阻断无关插件。可选依赖不阻塞激活，变化通过 `ChangedService` 通知，`ServiceByName` 为实时视图。必选服务句柄固定在激活时绑定的提供方运行代。

原生 `balance` 通过该机制提供 `configured` 与 `query` 操作。`balance-query` 按公共服务名依赖 `balance`，只在自己的运行代中发布 `balance_query` 工具。管理目录的 `configured` 探测独立于单项工具开关，以便管理员重新启用已配置的工具。模型调用和管理目录中的 Go 引用都必须经过运行代绑定的服务；单项工具关闭或请求明确属于其他实例时不能发起查询。

真实替换验证中，停用原生 `balance` 后 `balance-query` 进入 `waiting`。注册受控 TS provider 后，`balance` 由该 provider 提供，`balance-query` 以新运行代恢复 `active`，真实 `balance_query` 工具返回 provider 结果 `{"balance":777}`。停用该 provider 并重新启用原生 `balance` 后，`balance-query` 恢复原提供方与工具。

### 普通对话服务（Phase 4C）

可信 Go 适配器通过 `agentservice.Client.Dialogue` 提交一条直接用户文本、现有会话 ID、发言者与路由范围。官方 Agent 在同一运行代发布 `dialogue` 和 `scheduled`，用原有循环构建模型请求并处理工具。替代提供方可以只实现其中一项；缺少操作时返回 `pluginlife.ErrOperation`，不会转给另一实现。会话 ID 在这个单轮入口用于标识请求，不会导入历史或检查点。

服务核对调用双方的运行代，做入口审核，并将审核后的输入和临时警告交给提供方。启用计费时，官方插件要求配置计费客户端并传入与发言者匹配的可信账本。共享工具仍须满足原注册和授权条件；即使在参数审核或可用性检查期间关闭实例工具，执行前也会复核开关。

提供方在循环中用本轮 `ReviewReply` 审核完整候选。只有与最后一次审核结果一致的允许正文才能交付，不能复用上一次重试或另一轮的审核。提供方返回后，服务关闭审核回调，再按下述规则交付完整结果或分块，提供方拿不到消费者的输出回调。达到迭代上限返回 `agentservice.ErrMaxIterationsReached`，不把本地错误提示当作正文。

受撤权约束的可信绑定用 `ProvideGuardedDialogue` 将同一提供方的操作绑定到原授权。撤销授权不等于停用插件：即使插件仍为 `active`，也会取消等待中的入口审核、模型调用、回复审核和分块回调。服务同步复核授权，拒绝迟到的正文和后续调用，保留已完成的用量。`TestPluginDialogueGrant` 用真实 `CapabilityGate` 撤权并重新激活，验证旧授权不能撤销新代；对话处理仍在 Go 测试绑定内，定时脚本拿不到普通对话内容。

官方 Agent 固定本代依赖的模型服务。交付完整回复前、每块前和末块返回后都复核原模型代，不等待停用信号逐级传到 Agent。即使审核时取消，`Delivery.Usage` 也保留本轮已确认的模型用量；共用账本仍按任务链累计，不能把其他轮次的消耗计入本轮。`TestAgentPluginDialogueModelRetiresDuringOutput` 和 `TestAgentPluginDialogueTurnUsage` 分别覆盖这两个边界。

`TestAgentPluginDialogueSwitch` 用同一客户端切换官方与不依赖模型的替代 Go Agent。`TestPluginScheduledAgentService` 让普通对话和定时预览共用客户端，在官方 Agent 下切换 Go 与 TS **模型**。

### 受控 TypeScript 单轮对话（Phase 4C）

`extension-dialogue-agent` 只提供 `agent` 的 `dialogue` 操作，独立声明并申请 `agent.dialogue`，不能凭定时授权 `agent.query` 接收普通消息。通过入口审核后，可信绑定用真实会话 ID、规范平台和发言者 ID 逐轮请求授权。批准后才将这三个字段、审后文本、临时提醒和本轮工具目录交给脚本。同一平台的发言者可以跨群识别；不提供官方历史、账本、平台发送权限或模型凭据。

[示例脚本](../../libs/frostagent-core/examples/extension-fixture/dialogue-agent.ts) 声明必选依赖 `model`，自己组织提示和工具续接，不把身份字段拼进模型提示。每步最多调用一次 `model.chat`，整轮遵守实例 `AGENT_MAX_ITERATIONS`。可信侧固定选路与模型代，按实际请求执行访问检查、预扣与结算，不让脚本自报费用或领取旧代结果。模型和工具的等待不占用 JS 执行预算，调用方的截止时间仍有效。

工具目录只包含独立授权的普通扩展工具，不继承官方原生工具。可信侧将本步模型实际返回的调用与脚本交回的批次逐项比对，按原请求和注册快照检查权限，分别审核参数、结果及最终正文。工具权限在结果审核或下一步排队期间失效时，不再交回该结果。私有签名只在原生侧按完整的本轮消息和审后结果恢复。

`TestPluginDialogueTypeScriptColdStart` 从未注册官方 Agent，验证同一 TS Agent 在 Go → TS → Go 模型切换中，经真实扩展工具取得结果并交回模型。`TestPluginDialogueTypeScriptAgentReplacement` 保持同一客户端切换 Go → TS → Go Agent。`Billing`、`Review`、`Concurrent` 和 `Lifetime` 同前缀测试覆盖计费、审核、并发隔离、模型等待、取消、撤权和新代恢复。本单元不切换生产平台入口，不导入多轮会话，也不改变启停记录。

### Agent 回复与投递确认（Phase 4C）

`agentservice.Delivery` 是供可信 Go 适配器使用的投递结果。OneBot、Mock 和主动感知从中取得审核后的正文或本地提示、用量和终态。平台仍须复核轮次、中断、静默和投递条件。原始模型消息、请求内对话记录和投递确认标识留在引擎与本轮记录器中。Go 错误保留计费和故障分类，JSON 编码跳过错误详情。

普通 Agent 只分块交付最终可用的正文。不提供思考、工具进度等事件，不透传 `model` 的原始增量。可信 Go 路径 `StreamForDelivery` 复用原 Agent Loop，在完整审核、静默与去重判断、计费收尾之后才调用 `agentservice.ReplySink`。审核改写时只输出替代文字；被拦截的草稿、工具结果、平台回执、费用及错误提示都不是正文分块。普通 `RunForDelivery` 不启用回调。

回调按顺序同步接收 UTF-8 文本，分块边界没有业务含义。回调等待时须观察上下文取消。每块前和最后一块返回后都复核轮次、权限、会话和原模型运行代。中断或回调失败时停止，不重放已消费的部分；原用量保留。成功时 `Delivery` 仍携带完整结果供可信适配器处理，不能把分块和完整结果当作两次回复。这个入口不改变平台发送流程或底层模型流。

平台确认的最终正文必须完整且与模型原文一致，才能在会话中保留对应的模型续接状态。工具消息的确认只证明工具投递成功，即使归档文本恰好与最终答案相同，也不能代替最终正文的确认。脱敏、拦截、改写或部分确认均不能将原文的状态附给另一条消息。迟到确认仍遵循原会话版本及历史提交规则。`MessageSent` 由实际的平台确认触发，复制投递结果无法触发该事件。模型的流式增量也不代表平台已经确认投递。

普通对话和子任务通过可信的 `agentservice.Billing` 处理[预扣与结算](count.md)。`TestPluginAgentBillingWithoutEngine` 在未装配官方 Agent 的实例里验证官方模型与受控 TS 模型之间的切换，覆盖预扣后换代、余额不足和合并回执。`TestPluginAgentBillingRejectsStaleSelection` 验证路由解析后换代、同名模型重启、快照与模型不符、包装器缺少快照时均不会发起旧请求或扣费。两项测试直接使用公共模型服务，不涉及普通对话的 TS Agent 提供方或平台投递。

`TestDialogueBillingAccessAudit` 核对计费开启时权限存储故障的阶段日志、安全提示及真实锁号静默。`TestDialogueBillingInterruptedDraft` 检查上游使用不同角色时，打断后的实际模型输入只保留有效内容。

`TestModelAdmissionReservedInput` 和 `TestModelAdmissionInvalidBeforeHold` 核对普通和流式转发的原始输入，以及首次赠送前的请求校验。`TestModelAdmissionCancelFinalAccess` 验证结算后的权限查询不能阻塞打断或后继回执。`TestModelAdmissionTimeoutCommitting` 验证两笔同账本的调用分别报告各自用量。

`TestModelAdmissionRevokedDuringReview` 覆盖分类期间锁号、模型换代和同一发言者打断。`TestInterruptedSkillWriter` 让另一个技能存储句柄持写锁等待数据库连接，验证读取目录、生成提示、应用激活和清理失效技能时均可取消，过期快照不能修改会话。

`TestModelAdmissionForwardOutcome` 验证失败转发不能用缓存结算，独立统计和响应改写不会覆盖真实用量。`TestModelAdmissionReportAfterForward` 核对模型退役、响应复制、后处理失败和准入前拒绝时的报告。

`TestInterruptedSkillDuringModelSelection` 验证选路或等候技能数据库连接时锁号不会在解锁后的请求中激活排队技能，并覆盖连接等待期间再次打断的交接。`TestModelAdmissionRejectedUsage` 区分被拒绝交付的单次用量与任务链累计用量。`TestModelAdmissionForwardLifetime` 验证包装器提前退出时，未准入的调用失效，已准入的普通或流式调用仍按真实结果结算。

`TestModelAdmissionForward` 验证普通和流式转发共用一次续跑确认，拒绝转发不消费检查点。`TestModelAdmissionDuringSelection` 覆盖普通对话首次快照、首次子任务选路及预扣前选路期间的锁号、打断和超时。`TestModelAdmissionWaits` 验证预扣后选路超时、同一发言者接手、权限检查期间中断和无引擎结算时锁号。`TestModelAdmissionAfterReservation` 验证独立 Go 提供方与公共服务的访问检查、续跑检查点归还、流式转发防重和余额刷新期间的模型停用、撤权与打断。已结算的用量和费用保留，失效的回复草稿和续接状态丢弃。`TestOneBotBillingLockDuringFirstReserveIsSilent` 通过本地 WebSocket 验证预扣期间锁号不会发出空私信、群提醒或充值提示，结算后锁号仅发费用回执。`TestOneBotInjectionAttachmentBalance` 验证同一发言者发图打断旧预扣后，余额足够时可以直接接手，受旧占款影响的拒绝会在占款结束后复查。

### 官方 Agent 的子任务与停用（Phase 4C）

插件每次激活时通过本代 `model` 依赖绑定对话、子任务、视觉与音视频请求，超时分别为 120、120、120、180 秒。`TestAgentPluginModelBindings` 核对四类实际调用的工作负载、调用方和提供方运行代；停用 Agent 或模型再恢复后，旧绑定仍不可用。贴纸与安全分类器使用各自原有的模型消费者，不借用 Agent 的身份。

`AGENT_MAX_ITERATIONS` 默认为 35。未配置有效的 `SUBAGENT_MAX_ITERATIONS` 时，子任务沿用自身定义的步数上限，定义也缺失时使用 12。`SUBAGENT_RUN_TIMEOUT` 默认为 10 分钟。`TestAgentPluginInstanceSettings` 验证实例隔离、无效值回退和重新激活时读取当前设置。现有实例装配复用同一初始化逻辑，不改变设置键和重启规则。

委派请求在受理前遵守发起轮次的取消。受理后的批次由实例和当前 Agent 运行代共同跟踪，普通打断不会撤销已接收的任务。连接关闭、会话重置和实例停止仍按原规则取消。执行超时后，任务仍可在独立的投递期限内汇报。

停用 Agent 或失去必选模型时，旧代停止选路、排队、执行、审核和投递。运行中的完成回调收到取消信号。最后一项退出时才释放批次的沙箱引用与登记。沙箱探测、工具、模型适配器和计费协程可能晚于调用方返回，因此单独登记到同一运行代。已成功的调用仍按真实用量结算，未使用的预扣释放一次。`TestAgentBillingRetiresFinalGuard` 验证最后一次访问检查尚未退出时，已结算的回执与被取消的调用方可先返回。停用仍会等待这次检查和其他本代工作退出，随后撤销空闲定时器。已经开始的沙箱释放也受本代取消和等待约束。

`TestDispatchSubagentsRetiresWithPlugin` 验证直接停用、模型依赖缺失、旧代拒绝和新代恢复。`TestSubagentRetiresDuringSelection` 覆盖选路查询、委派和直接运行。`TestSubagentRetirementWaitsForWorker` 与 `TestSubagentRetirementReleasesReservation` 验证调用方先返回后的收尾、迟到预扣及未使用的预扣。这些子任务测试在真实插件激活时取得引擎，不通过公开 `agent` 服务发起委派。

### 公共模型服务（Phase 4B）

业务契约在 `internal/modelservice`，不在 `pluginlife`。Go 消费者声明依赖 `model`，在运行代内用 `modelservice.ForRun(run)` 取得客户端；提供方以 `modelservice.Provide` 一次发布 `snapshot`、`resolve`、`chat`、`stream`、`embed`。官方 `model-router` 以原生内置插件随二进制编译，默认启用、可停用且不可卸载，只在激活时打开实例的 SQL 路由器并提供 `model` 与可选 `balance-reference`。协议、凭据、目录发布、群组覆盖和记忆输入窗口限制仍由提供方处理；宿主只装配公共客户端，不决定供应商、协议、模型或 Endpoint/凭据。

模型客户端、用量统计和安全分类器在实例装配时独立于 Agent 初始化。选择装配模型能力的发行版不需要创建 `llm.Engine` 就可以注册 Model Router、管理接口和受控 TS 模型提供方。纯 Host 发行版仍可省略模型能力。

LLM 引擎、Agent、子代理、记忆、视觉、分类器和表情等现有消费者通过 `model-consumers` 使用公共 `model` 服务。停用提供方后，必选依赖进入 `waiting`，新调用失败。服务重新发布时，消费者以新运行代恢复。额度工具通过独立的可选服务 `balance-reference` 引用官方凭据。

首次切换 `model-router` 或 `model-consumers` 前，按[内置插件启停规则](general.md#内置插件显式启停意图)升级所有读取该实例的程序。只启动新版不会写入这两个开关的默认值。显式切换后，重新启用也会保留记录。旧程序不认识记录，会拒绝加载该实例；[版本兼容说明](../../docs/version-compatibility.md#模型插件的启停记录)列出了回退影响和恢复检查。

共享供应商编辑器的 `ListUpstreamModels` 和 `TestModel` 沿用根路径。页面选择实例后，预览请求携带 `X-Instance-ID` 和原有草稿标识。选中实例的官方插件负责授权，根编辑器负责解析对应草稿。`frostctl model list` 和 `frostctl model test` 使用 `--instance` 请求该实例的管理接口，并指定 `ActiveOnly` 读取已发布的共享目录和凭据。

获取上游模型和测试模型只能由显式选定实例的官方插件运行代授权。未选择实例时，网页禁用这两个操作；未指定实例的根接口请求或所选官方插件不可用时，服务端拒绝预览，不访问上游。管理员身份、已保存的共享凭据或替代的 `model` 提供方均不能代替该授权。共享目录仍可编辑和发布，停用插件保留草稿和密钥，实例路由仍可编辑。

预览和复用供应商凭据的额度测试在进入官方运行代后释放实例读锁。首次预览先取得运行代，再按请求上下文加载对应编辑器。等待目录锁时也能取消，已取消的初始化不会覆盖共享草稿或阻止后续重试。停用会取消在途请求并拒收迟到结果，其他实例不会代为执行。手动凭据和无密钥额度测试沿用原来的锁和授权。

路由检查和诊断分别在一个只读事务中读取发布版本、模型和绑定。路由检查不访问密钥存储。诊断对手动凭据只查询是否非空，对文件凭据只检查配置的路径，对 Windows 凭据只检查系统返回的长度。投影不返回 Endpoint URL 或密钥。

4B 原生兼容版能直接读取完整版写入的这两个开关，并按同一生命周期执行。通用 TS 适配器不能发布 `model`。兼容版没有受控模型桥接，回退不会重新启用已停用的官方插件，也不会把 TS 授权转给其他插件。

`snapshot` 捕获一次路由及凭据版本。业务轮次用 `WithSnapshot` 固定它；跨服务时不复制调用者的上下文，而是通过原生不透明引用回到同一运行代。每次解析、聊天和每批向量请求都重新经过 `CallOperation`。换代使旧引用失效，不把旧请求重放给新提供方。`resolve` 只投影有效模型、能力、窗口、跟随模式和向量空间标识，不含 Endpoint、密钥引用和供应商协议。官方向量指纹算法不变，目录版本独立用于凭据修复后的重试。

前台记忆检索在检查索引、解析模型和读取 PostgreSQL 向量清单时沿用请求上下文。等待私有或群组存储锁、群组加载锁和索引状态锁也能取消，不必等写入或向量发布完成。扫描和共享重建任务仍由实例管理，不随某个检索请求结束。

`Provider.Stream` 在上游事件抵达时同步交付可见文本增量。接收方阻塞时必须监听回调传入的 `ctx.Done()`。它会随请求取消、任一运行代撤销或回调结束而关闭。`Chat` 和 `Stream` 的调用期限覆盖自动取快照与上游请求，默认 120 秒。提供方在 `Session.Chat` 调用 `emit` 时传入当前操作上下文。接收方沿用自己的上下文值，受请求和提供方更早的截止时间约束。回调返回错误或 panic 只中止该请求，不撤销共享服务。文本增量仍须通过原有安全检查才能投递。仅成功终态交付工具调用、截断标记与用量，不把思考内容、工具片段当作文本，不按片段累计请求。显式要求流式但路由不支持时返回 `ErrNoStream`，普通 `Chat` 仍按原协议聚合。

消息正文和工具参数只接受数据，调用方的自定义编码方法不会进入提供方。原生消息保留 Go 类型。兼容旧 JSON 的多模态正文先还原为 `[]core.ContentPart`，让协议检查和日志脱敏识别音视频。无法解析的正文在调用前拒绝。`secret_file` 仅读取普通文件，管道和设备不可用。向量路由保留模型声明的能力，当前操作的 `Streaming` 和 `InlineMedia` 均为假。

官方和受控 TS 提供方都只接受已有的 `tokenusage.Modules` 统计模块，未指定时按 workload 归属；无论默认还是显式指定，`media` 都计入 `vision`。无效模块在发送前拒绝。已付费响应的统计独立于请求取消，写入预算 5 秒，失败后尽力持久化不完整标记的预算 1 秒，均含等待统计锁的时间。统计失败不重放模型请求。

`plugins` 构建下，受信调用方通过 `Manager.RegisterControlledModel` 将已授权的受控 TS 提供方 `extension-model` 注册到当前实例运行时。`internal/modelservice/modelts` 负责两端的类型转换，`pluginpoc` 只提供通用的服务绑定与网络能力。`extension-model-consumer` 通过 `requireModel(core)` 声明必选依赖。桥接在核验依赖和可用性后，为本次 VM 回调绑定原生客户端与快照。它可调用官方 Go 或 TS 提供方，无需任何网络或凭据能力。流式消费者逐次读取文本，退出回调时未完成的请求随之取消。

TS 提供方每轮捕获自己的配置和目录版本。`model.config`、`network.http` 与 `model.emit` 分别授权，缺少任一项都不能发布该提供方。请求令牌只在本次操作和授权运行代内有效。网络请求限于批准的同源地址及路径前缀，不跟随重定向。取消、回调退出及撤销均会回收在途响应，包括等待响应头的请求。密钥轮换保留向量空间标识，更换模型会生成新标识。受控配置由调用方提供，实例重建不会隐式恢复授权。进入 VM 前剥离历史消息中的供应商私有推理状态、模型覆盖和本地统计标识。

单次调度的 3 秒 VM 执行预算只在提供方等待授权 HTTP 的 `request`、`open`、`read` 或消费者等待受信绑定的模型服务时暂停。`snapshot`、`resolve` 也可能排在提供方的慢请求之后，等待不消耗消费者的执行时间，但仍用小报文。返回后继续扣减剩余时间，不按分块重置。模型请求的绝对截止时间覆盖响应头、正文和所有流式读取，默认 120 秒，调用方更短的期限优先。等待期间仍响应取消、撤权和运行代退休。

模型提供方调度、消费者的 `chat`、`stream`、`embed` 调用以及模型 HTTP 各自限制请求 1 MiB、结果或成功的非流式响应 512 KiB，序列化开销也占预算。普通插件调度和普通 HTTP 仍为 96 KiB / 32 KiB。进入 VM 的宿主字符串与脚本自身分配共用 32 MiB 预算。通用 HTTP 能力用 `write`、`receive` 传送长正文，单条能力报文最多 4096 字节。错误正文只在可信侧检查前 32 KiB。流式单行含换行符最多 2048 字节。`read` 按 UTF-8 边界分块，识别 LF、CRLF 和 CR。

TS 示例收齐一行后解析字段，在空行处分派 SSE 事件。多个 `data` 字段用 LF 拼接，合计最多 32 KiB。只有完整、非错误的 `[DONE]` 事件才能确认流结束。缺少空行的断流不交付工具，也不计为完成请求。

官方 OpenAI 路径和 TS 示例都拒绝 `finish_reason: "error"` 的普通和流式回复。流中同一选择一帧只能出现一次，结束后仍可接收用量和 [Azure 异步过滤通过注解](https://learn.microsoft.com/en-us/azure/foundry/openai/concepts/content-streaming#sample-response-stream-passes-filters)，但不能再覆盖结束原因、发送文本或追加工具。注解只携带选择索引、空结束原因、过滤结果和位置，要求每项都明确为 `filtered: false`。它不会清除截断标记，也不能代替 `[DONE]`。遇到 `content_filter` 时拒绝最终回复和全部工具调用，不发送过滤帧文本，仍读取后续用量。先前已发送的增量不撤回。TS 示例遇到 `length` 时保留截断标记并丢弃工具调用。

同步流回调检索时传递回调上下文，递归进入同一 VM 会被拒绝。TS 的 3 秒 VM 限时及单独撤权同样能打断同步回调。

受控 TS 示例按上游报告区分缺失值和零。输入和输出都已知时可补算总量，Embedding 有用量时缺失的输出按零计。缓存命中令牌不重复计入总量。空选择、过滤终态或无效向量即使返回错误，也要将已解析的用量计入一次实例统计。预扣和结算仍由原调用方处理。

SQL 快照、目录版本和凭据读取都使用调用上下文。取消不会触发缓存回退。服务只返回业务错误、HTTP 状态码、输入上限和可重试分类，不保留私有 URL、上游正文或原始错误链。`Retryable` 只描述故障类别，重试权限和预算由调用方控制。管理员诊断与公共调用分离。

受控适配器把 HTTP 413 以及错误正文明确提示输入超长的 400、422 标为输入超限。记忆重建仅跳过相应条目。暂时断线沿用原有重试预算，永久错误等待配置或提供方变化。向量转换为 `float32` 后必须有限且非全零，校验失败的批次不会发布新索引。

运行 `go test -race ./internal/modelservice ./internal/modelrouter ./internal/provider/llm/openai` 和 `go test -race -tags plugins,purego ./internal/modelservice/modelts ./internal/instance -run ModelExtension` 可验证模型契约和受控替换。另设独立的 `FROSTAGENT_TEST_POSTGRES_DSN` 并启用 pgvector，可用 `TestPostgresModelExtension` 系列测试复验实例统计、流式过滤和记忆索引恢复。`TestModelServiceSnapshotAndWorkloads` 同时覆盖 SQLite 和 PostgreSQL。

### 历史检索工具的启停（Phase 4A）

`history-tools` 使用同一个 `pluginlife.Run` 发布 `search_chat_history` 和 `read_tool_history`。原生工具按所有者和运行代成组校验、发布、替换与撤销。名称冲突或候选中止时保留原工具组。模型请求只持有本次目录中的注册，重新启用后旧请求也不能借用新一代。管理页保留两个工具的独立开关，插件停用时两项均不可用。

每次查询通过 `Run.Enter` 固定运行代，保留请求中由适配器确定的身份、平台和会话范围。运行代退出会取消查询，等待回调离开，并丢弃迟到结果。群聊和私聊仍隔离，Mock 没有档案读取权限，禁用记忆的临时会话看不到这些工具。工具历史只返回允许给模型的内容。

聊天与工具档案由实例运行代的记录器写入，沿用原表、备份和恢复流程。停用检索不会清除历史，也不会改变记录策略。社区扩展不能占用这两个保留名称，SDK 没有新增访问原始档案的接口。

装配 `balance`、`balance-query` 和 `history-tools` 不要求构造官方 Agent。旧引擎与这三个插件共用实例工具注册表，历史查询与写入使用同一份档案。纯 Host 仍不装配这些业务插件。无引擎时，普通扩展的前台授权不包含原生工具权限。可信 Go 适配器必须逐项授权，运行代、实例、会话、操作人、平台、路由和会话版本必须匹配。未授权时不展示也不执行，查询期间撤权会丢弃迟到结果，不重放请求。

无引擎装配在创建工具快照时固定原请求。可信 Go 适配器须为每次请求提供独立授权。执行原生、P7 和普通扩展工具时，以及返回结果前，原请求与当前请求必须仍然有效，且属于同一次授权。即使身份字段相同，重新挂载 `RunContext` 或更换授权也需要新快照。调用方传入的额外策略只能缩小可用范围。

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

实例停止时先取消作用域，关闭生命周期管理器，再关闭事件 Hub 并等待已准入的回调返回。观察总线排空后，宿主逆序释放兼容资源并等待作用域中的任务退出；关闭后不接受新回调。监听器错误、panic 和故障名可被记录，但不会记录事件参数内容。

### 旧受信制品的运行条件

带 `plugins` 标签的发行版可以独立装配 P7。已审批的普通制品通过实例生命周期和工具目录启动、重载和撤销，不要求创建 `llm.Engine`。注册不授予调用权限：Go 侧必须从当前请求解析有效的实例、会话、操作人及会话代，随后仍按保存的审批和会话范围检查。旧 P7 不新增平台字段要求，普通扩展仍要求平台身份。没有可信前台来源时，普通制品可以激活，但不能展示或执行工具。

普通 P7 工具在展示、执行、桥接调用和接收结果时按完整注册名复核 `DISABLED_TOOLS`。停用单个工具不撤销制品审批，也不影响其他插件中本地名相同的工具。已取得的请求快照不能绕过开关。

纯 Host 不装配 P7，不因存在共享工具目录而启动旧 VM；依然可以撤销授权和卸载。旧 Sticker 适配器仍需专用后端和对话策略。缺少这些依赖或未装配 P7 VM 时，已保存的插件模式不变，工具不可用。即使保留原生后端，实例也会在发布前和成功保存插件模式时停用 Go 提供方，只有显式回滚并保存成功后才恢复。

### 普通扩展工具（方案 C）

旧插件制品继续使用 `plugin__<PluginID>__<LocalName>` 工具命名，不迁移，也不改变旧适配器、显式回滚和投递规则。同一本地名可在不同插件 ID 下共存。旧工具的实例工具开关和已有配置按原名称保留，不因普通扩展或服务迁移而重命名、合并或改写。普通扩展使用实例级共享的模型可见名，名称须符合宿主规定的标识形状，并避开宿主全部工具及别名、`mcp__` 与 `plugin__` 前缀，以及装配兼容层保留的业务名称。新增业务保留名由宿主装配提供，不由扩展抢占。

每个普通扩展运行代通过 `PrepareExtension` 整体准备，提交前不可见。同一候选内重名、与现有可见工具重名，或替换未匹配同所有者、同实例、预期旧句柄时均返回冲突。整组原子发布成功后才可见，失败候选不留下部分注册。同一扩展的新代可以原子替换旧句柄，发布后旧句柄和旧代失效。请求快照固定该请求看到的注册代。通用工具运行时在准入时验证请求快照、当前策略和注册检查，并用精确注册指针确认实例、所有者与运行代。`Handle.CheckExtensionCall` 可供 Go 适配器在执行期显式复核精确句柄和当前授权，框架不会自动为所有 Go 工具结果再执行一次检查。受控 TS 适配器在工具入口、`CallTool` 进入 VM 前与取得 VM gate 后、每次桥接副作用前以及接受结果前显式复核。外部工具结果只作为数据返回，不能携带宿主消息投递或其他特权字段。

管理目录可以列出动态发布的扩展工具。未提供 `ModelVisible` 时，沿用原注册检查决定目录可见性，默认行为不变。显式提供 `ModelVisible` 时，宿主前台限制与会话授权仍生效，目录发现再按该策略独立决定。显式可见工具在实例工具开关停用后仍可出现在模型目录，但执行会重新通过完整检查并因停用被拒。被隐藏的工具既不进入模型目录，也不能凭已知名称直接绑定或调用。前台扩展工具还拒绝主动回复、模拟、临时会话和子代理等上下文。宿主在准备与请求快照边界统一施加这些策略，适配器自身仍保留实时授权与作用域检查。

### Go 与受控 TypeScript 扩展入口

Go 入口使用正式构建可用的生命周期与工具接缝。插件 `Definition`/`Activate` 获得 `Run`，用 `ProvideService`、`Own`、`Go`、`Every` 等登记服务与资源。实例装配持有 `toolruntime.Registry`，旧引擎存在时也使用同一份目录。宿主适配器通过 `toolruntime.Registry.PrepareExtension` 准备普通工具组，并交给 `Run.Stage` / `StagePrepared` 在提交期发布。Go 到 Go 的服务调用保持原生值传递，不要求经过 JavaScript 引擎或 JSON 序列化。

TypeScript 已有真实的受控实验适配器 `NewControlledExtensionDefinition`，接在实例运行时的正式生命周期与工具接缝上。受控制品加载器只接受 `extension-provider`、`extension-consumer`、`extension-storage`、`extension-storage-fail`、`extension-resources`、`extension-model`、`extension-model-consumer` 与 `extension-agent` 这几份仓库内固定摘要的 fixture。模型提供方使用 `NewControlledModelDefinition`，定时 Agent 提供方使用 `NewControlledAgentDefinition`。两个适配器分别绑定公共 `model` 和 [`agent` 的 `scheduled` 操作](scheduled-tasks.md#定时任务的-agent-服务接入phase-4c)。普通扩展不能提供这两个服务。脚本启动声明必须与宿主保存的服务、操作、事件、工具和能力规格一致，否则拒绝。普通扩展构造定义需要宿主运行时和 `SessionAllowed` 授权回调。激活前，宿主核对实例作用域、事件 Hub 和运行代是否属于同一个运行时。受控服务、事件和工具注册无需创建官方引擎；没有可信前台请求来源时，普通扩展工具仍可注册，但对请求不可见、不可执行。仅实例 ID 相同不足以证明归属。工具出现在目录中或被执行前，宿主都要确认请求来自前台，且会话、平台和操作人身份完整，并通过 `SessionAllowed` 检查。缺少字段或未获批准统一按不可用拒绝，handler 不会被调用。

宿主能力使用 `CapabilityGate` 的 `Stage` 与 `Commit`。候选准备只预留授权，不影响活跃旧代。提交失败或中止会保留旧代与旧授权。提交成功后安装新授权并撤销同插件旧代授权。宿主 handler 只拿到宿主签发的 `CapabilityScope`，其中包含实例、插件、制品身份与摘要、运行代和宿主请求标识。调用方上下文值和宿主私有值会被剥离。撤销或取消会立即取消在途调用。handler 即使忽略取消并迟到返回，结果也会被拒收。服务调用、事件 `next`、能力调用和工具执行每次桥接都重新核验身份、运行代、授权与撤销。该入口的内部线路是本阶段私有实验协议，不是长期跨语言契约。它不改变旧 P7 制品信任，也不允许任意目录、任意脚本或未经固定摘要校验的源码安装。普通第三方安装、稳定 SDK/API 兼容承诺和正式跨语言协议均未开放。

### 内置存储插件与服务（Phase 3A）

编译进二进制的原生 `storage` 插件在实例生命周期中提供公共稳定服务 `storage`。它可被宿主显式停用并重新启用，但 `Source=Native` 使其不能卸载。插件复用实例共享的 `storage.DB` 连接，以 GORM 在 SQLite（modernc/purego）和 PostgreSQL 上生成同样的声明式操作；业务插件只能调用服务操作，拿不到数据库句柄或原始 SQL。服务操作的实例由宿主装配时提供，调用方插件 ID 由 `pluginlife` 在调用边界注入的 `ServiceCaller` 提供，不从请求参数读取，也不携带调用方其他上下文值。

服务提供 `declare`、`define`、`create`、`select`、`update`、`remove`、`aggregate`、`batch`、`transaction`、`kv_set`、`kv_get` 与 `kv_delete`。`declare` 是插件级声明：一个 `storageVersion` 携带该插件全部逻辑表与顺序 `migrations`，用于激活阶段或显式版本演进；`define` 只保留常规安全声明（新表、可空或带默认值的新列、普通索引），不接受版本号或迁移。`define` 接受逻辑表名、逻辑字段名（包括 camelCase）、常见类型（string/text/integer/unsigned/float/boolean/json/datetime）、主键与自增、默认值、可空及普通/唯一索引；`select` 支持字段投影、声明式 `where`、排序、limit/offset，`update`/`remove` 同样使用声明式条件，`aggregate` 支持 count/sum/avg/min/max 与分组，`batch`/`transaction` 用声明式操作序列原子执行。`ctx.storage.db` 与 `ctx.storage.kv` 是受控 TypeScript SDK 的同步语法；Go 侧通过 `pluginstorage.ForRun(run)` 调用相同操作。

受控 TypeScript 脚本在激活阶段的 `start` 中调用 `ctx.storage.declare(...)` 只记录声明，不发生访客桥接；宿主解析并核对脚本声明与宿主保存的 `ExtensionSpec.Storage` 完全一致后，在发布服务、事件、工具和宿主回调之前，以可信宿主桥接调用 `storage.declare`。文件工具输入和普通访客桥接不能调用 `declare` 或携带迁移。Go 插件在激活 `Activate` 中通过同一公共 `Client.Declare` 路径声明。`Service.callable` 对 `Hold()` 中的消费方无条件拒绝所有服务调用，包括激活返回前和封存后的 `storage.declare`，因此 held 激活不会创建表、写所有者记录或调用任何提供方；这类需要存储声明的受控运行代必须在宿主批准后的非 held 激活中声明，非存储 held 流程保持不变。声明校验失败、降级、held 拒绝或迁移失败都会中止消费方激活，不发布工具或回调，已提交的旧版本与数据保持不变。

每个实例与消费方插件 ID 组合拥有独立的 `storageVersion`、表元数据和 KV 命名空间；同一逻辑表映射到按所有者哈希命名的物理表，实例之间、插件之间、以及替换后的存储提供方之间都不会共享数据。版本独立于插件发布版本。读取到更高版本时在任何迁移前直接拒绝降级。自动结构演进只允许新表、可空或带默认值的安全新列和普通索引；类型变更、删除字段/表、唯一索引及重命名等破坏性变化需要显式提升版本并提供顺序迁移。字段声明中的 `legacy` 数组允许在提升版本后把旧列重命名为新逻辑名；最终多表核对与版本号更新在同一事务提交。`declare` 的顺序迁移逐版本独立提交：每个成功版本及其步骤在进入下一版本前原子落库，后续版本失败会保留上一个成功版本并可重试；最终版本迁移、所有声明表的核对（含多表 `legacy`）与最终版本号仍为一个原子事务。存储元数据会与物理列、主键/自增、可空性、默认值和精确逻辑类型核对，未匹配显式迁移的合同变化会被拒绝，失败不会覆盖元数据。显式迁移支持删字段/表、改类型、显式改动字段属性或主键、声明式数据变换、建表、拆表和合表。JSON KV 持久化在数据库表中；只使用 KV 的插件无需先 `declare`/`define`，可保留未迁移的版本 0 元数据并在备份/恢复后继续保持 KV（之后仍可正常声明并升级），但目录中存在表而无所有者版本仍拒绝导出。

内置存储插件只在自身查询上通过内部 GORM 连接适配器传递 PostgreSQL `QueryExecModeDescribeExec`，不修改共享连接池上其他使用方的查询执行模式，也不依赖错误字符串重试写入。完整备份/恢复和实例删除的兼容校验只精确识别内置存储/资源元数据表布局及由目录记录按所有者和逻辑名重新计算、且与目录一致的生成物理表，不信任前缀；任何同名/相似命名的外来表或布局不符仍按未知表拒绝，删除与备份清理在事务中完成并检查目录遍历错误。Phase 3C 的插件备份由宿主集中采集存储表、KV、私有文件与去重资产，业务插件不需要额外导出代码。

### 文件、资产与内存缓存内置插件（Phase 3B）

编译进二进制的三个独立原生插件 `files`、`assets`、`cache` 与 `storage` 一起注册在实例生命周期中。它们同样可被宿主显式停用并重新启用，但因 `Source=Native` 不可卸载；停用提供方会按现有依赖撤销规则退休消费方，重新启用后以新运行代恢复。公共稳定服务名分别为 `files`、`assets`、`cache`，操作集合与 Go 客户端（`pluginresources.FilesForRun` / `AssetsForRun` / `CacheForRun`）及受控 TypeScript SDK（`ctx.files` / `ctx.assets` / `ctx.cache`）完全一致，所有者始终是 `pluginlife` 在调用边界注入的调用方插件 ID。

`files` 为每个实例与调用方插件 ID 建立独立物理命名空间和私有虚拟根 `data/`（默认，持久）、`cache/`（可重建）、`temp/`（临时，提供方激活时清理）。路径只接受虚拟相对路径，拒绝绝对路径、`..` 与反斜杠，所有访问经由 `os.Root` 限制在私有根内，包括阻止符号链接逃逸；支持 `mkdir`、字节 `write`/`read`、`list`、`move`、`remove`，仅使用本地文件系统，不提供任意宿主机路径或远程存储。受控 TypeScript SDK 暴露 `Uint8Array`：仅 `files.write`/`read` 与 `assets.put`/`get` 使用调用级、窄小且有界的原生 typed-array 字节传输，不设固定大小上限，单次传输受现有 VM 分配预算、运行内存计费、调用期限以及编码前/解码前的预算预检查约束；宿主在 Go 侧与同一公共服务的 Base64 字段互转，不保留跨调用句柄、Go 缓冲或回调；桥接每次调用仍复核运行代、授权、撤销与取消。文字/JSON 服务调用、事件、能力与工具结果继续保留 4096 字节文本负载、`maxWire` 与 32 KiB 会话返回限制；SDK 在无原生字节传输时保留 Base64 JSON 回退，所有者、配额、引用隔离和生命周期语义不变。

`assets` 以 SHA-256 内容哈希在同一实例内做物理去重，但 `put(bytes)` 每次都返回由宿主生成的独立随机不透明引用 ID，引用与权限按调用方插件 ID 持久隔离，哈希本身不授予访问权。`get`/`remove` 只匹配调用方自己的引用；最后一个引用释放时删除物理二进制，提供方激活时清理无引用残留并核对引用计数。并发引用增删在同一实例配额锁与数据库事务内串行化，物理文件只在最后一个引用提交删除后移除；不同实例各有独立目录与元数据行，不跨实例共享。

`cache` 是独立于持久 GORM KV 的进程内 JSON 服务，`set(key, jsonValue, ttlMilliseconds)`、`get`、`delete`、`clear` 全部按调用方隔离；TTL 到期后读取视为不存在，删除与清空只影响调用方，进程或运行时重建后为空，不进入任何备份。它不使用 Redis 或 S3。

### 插件资源配额与受信配置/用量接缝

`pluginquota.Manager` 为每个实例串行化跨 `storage`、`files`、`assets` 的持久写，并按实例与调用方插件 ID 持久化可选上限（0 表示无限，默认无限）。用量快照在每次受配额约束的写入前后从持久状态重新计算：插件声明表的逻辑值字节、KV JSON 字节、私有文件字节与资产逻辑引用字节计入插件；实例总用量只把唯一物理资产内容计一次，因此两个插件各引用同一个 2MB 资产时两个插件各计 2MB、实例只计 2MB。达到或超过上限时读取、删除、同大小覆盖与缩小仍允许，只有增长会以 `ErrQuotaExceeded` 拒绝；数据库写入在单事务内校验并在失败时回滚，`define`/`declare` 的每个模式事务（包括逐版本独立提交的迁移）也执行同一前后校验并在失败时回滚该步的 DDL、数据、目录与版本，文件与资产在持锁状态下先校验后写入，因此并发跨服务写不会越过上限，重启后用量与上限从持久数据恢复。已有实例的插件恢复/合并也在同一事务内以最终文件可见、暂存备份不计入的方式执行前后用量校验，超限时回滚 SQL、文件与资产。默认不限额时在既有实例锁下只查询适用上限并跳过高成本的全量扫描；`Limits` 只读取配额配置，按需 `Usage` 仍从持久状态准确计算。PostgreSQL 的配额扫描使用 `QueryExecModeDescribeExec`，避免模式变化后 `SELECT *` 复用失效的缓存计划。

配额配置与用量只通过可信 Go 接缝 `Runtime.PluginQuota()`（`SetInstanceLimit`、`SetPluginLimit`、`Limits`、`Usage`）以及宿主管理 API 暴露；公共服务没有修改配额或指定所有者的操作，访客无法抬高自己的配额。资源元数据表（`plugin_asset_blobs`、`plugin_asset_refs`、`plugin_resource_quotas`）沿用插件存储元数据的精确布局校验与实例删除/备份清理；完整备份/恢复会集中导出这些资源，不再因资源元数据而拒绝。

### 插件清理、残留与配额管理（Phase 3C）

停用插件、卸载插件默认只撤销授权/停止运行并保留所有所有者数据；重新安装同一插件 ID 会继续使用原存储表、KV、私有文件、资产引用与用量。原生内置插件不可卸载，管理接口也拒绝清理其数据。即使实例未能启动，也要从编译时定义识别内置插件。插件是否启用、是否正在等待依赖都不改变数据归属。显式清理（已验证卸载时的“同时删除该插件的全部数据（不可恢复）”勾选项，默认不勾选，或残留数据页面的确认操作）只删除该所有者：按目录校验后的逻辑/物理表、KV、`plugin-files/<owner>` 持久私有文件、资产引用及最后一个引用释放后的物理 blob、存储版本和所有者配额/用量记录；其他所有者、共享物理资产和实例配额保持不变。管理清理仅面向残留数据：仍安装（包括已停用）的 P7 插件在卸载前会被 API 拒绝且界面禁用清理按钮，不会停止/重启运行时或修改数据；显式卸载并勾选删除后仍允许清理。默认非插件构建的残留清理同样按共享数据级净化逻辑清零 P7 计数、保留并追加审计、移除未授权授权载荷，不再以空操作返回成功。`GET /api/instances/{id}/plugins/data` 返回实例/所有者用量、已安装标志与限额，`POST .../plugins/quota` 更新实例或插件限额，`POST .../plugins/purge` 需要 `confirm=true` 清理指定残留所有者。

管理页面展示插件运行代与资源、残留所有者列表、各所有者数据库/KV/文件/资产用量与配额输入、实例总配额、清理确认，以及卸载弹窗中默认未勾选的破坏性删除复选框。恢复后的可信社区插件显示重新授权提示；降级、迁移和制品校验错误经 API/页面明确返回。

### 插件备份与恢复（Phase 3C）

实例全量备份默认包含所有插件所有者（包括已停用和已卸载插件的残留数据），也支持通过 `InstanceZIPSelected` / `GET /api/instances/{id}/backup?plugins=...` 筛选导出的插件所有者；这仍是一个完整实例 ZIP，会包含实例的设置、私聊/群聊记录、记忆与档案、会话状态、贴图等私有实例数据，只对插件所有者部分及其对应文件/资产进行过滤。显式请求但选择为空或包含重复/未知所有者会被拒绝，绝不静默退化为全量导出。归档新增可选 `plugins.json`（不含插件数据时保持旧成员布局）及 `plugins/files/<hex owner>/data/...`、`plugins/assets/<hash>` 成员：保存插件 ID、发布版本、来源、配置/审计计数、启用意图、可信社区插件制品字节与 SHA-256 摘要、数据版本、声明式表结构与结构化行、KV、仅持久 `data/` 私有文件、资产引用及按内容哈希去重一次的物理字节。缓存/临时文件、原生二进制和有效社区授权永不进入备份。

默认构建通过 `internal/plugins/artifacts` 校验受信制品，只嵌入 `trust.json` 的摘要，不包含随附制品、脚本调度适配器、社区插件运行包或 JS 引擎。原生目录通过 `pluginbackup` 判断 P7 预留身份。带 `plugins` 标签的运行包在安装和激活时复用同一份 `artifacts.Verify` 校验。

旧版无 `plugins.json` 的归档继续可读；其中的 P7 模块记录在恢复时会重新校验并改写为已安装但未授权的记录。两种构建都在备份前从模块载荷中提取并净化受管 P7 记录，失败即关闭（不剥离安装）；受管 P7 原始载荷从不写入 `modules.json`，无关的不透明模块原样保留，恢复时仍净化未授权记录并压缩恢复的 KV JSON 以保持字节与配额用量准确。导出物理表要求列与存储目录精确匹配（拒绝未知额外列）；PostgreSQL 动态 `SELECT *` 使用现有 `QueryExecModeDescribeExec` 适配新增列迁移。

按插件还原到已有实例前先校验归档结构、哈希、制品身份/摘要/信任、合并能力与数据版本（目标存储版本更高时以 `ErrDowngrade` 拒绝，且不在失败前修改目标）。没有显式选择映射时默认覆盖全部插件；一旦提供非空 `choices` 映射，每个未列出的插件默认跳过（保留当前数据/引用/授权），避免只选择 A 时误覆盖未选中的 B。每个插件可选覆盖为快照（`overwrite`）、跳过保留当前（`skip`），或使用仅绑定到每实例生命周期的可信本地插件级纯数据合并能力（`merge`，通过 `pluginlife.Definition.MergeBackup` 声明，不存在跨实例全局注册）；宿主不猜测业务合并，没有该能力时仍明确返回 `ErrMergeUnsupported`。合并回调只接收当前/传入所有者的无权限数据快照（存储/KV、私有文件、资产引用与字节，不含授权、SQL 或宿主句柄，归档/社区 JS 不能注入回调），宿主校验结果身份、版本、声明支持的数据版本与资源结构后复用覆盖事务/回滚提交。显式选择全部跳过时在计划阶段直接返回，不停止或重启运行时、不清除缓存。部分还原只改动选中所有者，保留未选中所有者及其资产引用；SQL 变更在事务内提交，文件目录与资产 blob 先暂存并在失败时回滚，提交后清理孤儿 blob 并可由持久状态重建准确用量；清理/恢复后重新构建运行时，避免与活跃插件写入竞争。管理 UI 只在预览确认能力可用时显示自定义合并选项。

离线恢复可信社区插件只接受现有信任列表/固定摘要核验通过的制品，恢复制品字节、版本、配置/计数与启用意图，但撤销全部授权、会话范围和审批摘要并保持停用；即使在同实例还原也撤销。插件在显式重新授权并启用前不会运行，依赖其服务的必选消费者保持等待。原生内置插件继续使用默认授权。恢复不安装任意脚本，不改变旧 P7 信任摘要；旧归档与旧管理流程保持兼容。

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
- `go test ./internal/pluginbackup`（设置 `FROSTAGENT_TEST_POSTGRES_DSN` 时同时覆盖 PostgreSQL，串行 `-p 1`）
- `go test -tags plugins,purego ./internal/instance -run 'ExtensionAdapter|TestNativeBalancePublicServiceReplacement|TestBalancePublicServiceContextBoundaryAndDiscoveryCancellation|TestPluginLegacyEchoArtifactsCoexist|TestBuiltin.*PluginRuntimeLifecycle|TestPluginFullBackup|TestPluginManagementAPI|TestPluginBackupRoundTripPostgresInstance|TestModelManagementReleasesOperationLockForPluginDisable|TestModelExtension|TestControlledModelExtension'`
- `go test ./internal/toolruntime ./internal/llm -run '^TestExtension'`

`pnpm --filter frostagent_core test` 会从源码重新构建并核对所有已提交的受控 fixture bundle（包含 Phase 3B 的 `extension-resources`、Phase 4B 的 `extension-model` 和 `extension-model-consumer`，以及 Phase 4C 的 `extension-agent`）。只有主动修改并审查受控 fixture 源码后才运行 `node libs/frostagent-core/extension-fixture.mjs --write` 重建 fixture，并一同审查结果。这些 fixture 不是生产 Host 制品，不进入旧 `internal/plugins/artifacts` 或旧信任列表。真实 VM 资源回归通过公共 `files`/`assets` 服务覆盖 1 KiB、3 KiB、8 KiB、2 MiB 与 2 MiB+1 非平凡二进制字节精确往返（大体积数据在 VM 内生成与校验，经 Go 公共客户端互读确认，且包含非零偏移 `Uint8Array` 视图），并验证旧 3/8 KiB Base64 fixture 动作、字节桥接守卫/预算拒绝、配额拒绝与引用隔离；受控验证详情与扩展边界见 [SDK README](../../libs/frostagent-core/README.md)。

### 兼容性与尚未完成的架构目标

旧的插件局部 `Key` 导出、`plugin__` 工具命名、P7 制品格式及原有信任、授权、审批和热重载流程保持兼容。五份原始固定摘要不变，不因新服务名或普通扩展入口而重写或迁移。旧插件与普通扩展可在同一实例共存。旧工具同名共存与配置保留见“普通扩展工具（方案 C）”。旧插件功能迁移按业务逐步进行。

仍未完成、留待后续阶段决定的目标包括：正式跨语言契约与稳定 TypeScript SDK/API 兼容承诺；面向普通第三方的安装、制品信任、权限与沙箱边界；服务冲突选择、提供方替换确认及插件配置管理界面；具体业务插件的自定义合并实现（宿主能力已提供，未注册能力的插件仍明确拒绝合并）；业务模块迁移到统一服务/事件/工具插槽的顺序；以及最终 Core 边界、消息与注册标准。依赖追踪与资源撤销参考 deepseek-harness 的 [Cordis 服务](https://github.com/deepseek-ai/deepseek-harness/blob/9e7a0955611d0ce6ad198b8b750cbb90ee1d120b/docs/cordis-tutorial/03-services.zh.md)和[生命周期与 effect](https://github.com/deepseek-ai/deepseek-harness/blob/9e7a0955611d0ce6ad198b8b750cbb90ee1d120b/docs/cordis-tutorial/02-lifecycle-and-effects.zh.md)。
