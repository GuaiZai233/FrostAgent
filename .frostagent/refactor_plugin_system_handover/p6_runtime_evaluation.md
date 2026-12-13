# P6：MoeJS 与 Cordis 受控样例评估

**当前结论：受信仓库示例通过已批准的[第二轮 Option A](p6_acceptance_a.md)。** [复验结果](#第二轮option-a-重新验收)在文末。该结论不批准生产装配、外部插件、P7 或任何新权限。以下首轮记录针对 `ecc5eed8` 及以前的实现，尤其 `ReleaseCallData` 的使用不是现行实现。

**首轮结论：未通过 [预设验收](p6_acceptance.md)（`6e76d78e`），不冻结选型。** 保留超过 32 MiB 的单次分配确实被原生中断，但总计超过 32 MiB 的短命分配仍能执行到尾。拒绝输出、拒绝后续提交及 deadline 都不是每请求累计分配上限。以下回归包含对已知限制的刻画；测试命令成功不等于 P6 全部达标。现阶段继续限定仓库受控示例，不开启插件入口、不进入 P7。

## 构建与来源

- [Go 模块](../../go.mod) 固定 `github.com/MoeForge/moejs v0.1.1`，上游 `https://github.com/MoeForge/moejs` 标签 `v0.1.1` 指向 `b7f49c1f7e502a593d65d4cd9ae3a0b2c3bda070`，模块校验和 `h1:JwZrwHU9kOzUguJiQ9xJULfDnMXxxarhgb3ADyjfkoQ=`。不启用 JIT、动态源码、Importer、Node 兼容层、计时器或外部事件循环。解释器是 Go；验收附加 `purego` 标签，排除传递依赖 `moego` 在 amd64 的 Base64、JSON 汇编优化；单独用 `CGO_ENABLED=0` 构建。`-race` 测试使用 Go 所需的 cgo，并非无 cgo 构建测试。
- [独立工作区](../../libs/plugin-poc/package.json) 精确锁定 `cordis@4.0.0-rc.15`，`https://github.com/cordiverse/cordis` 的 `packages/core`，`v4.0.0-rc.15` 和 npm `gitHead` 同为 `09f7b8f857b75aab7034398b69d943f46e61eba5`。核对官方 `https://registry.npmjs.org/cordis/-/cordis-4.0.0-rc.15.tgz` 与配置镜像及 [pnpm 锁](../../pnpm-lock.yaml) 的 integrity：`sha512-D7pza5IUWDdwk5lPwCOm+xnd5HfDEDEfY8d58ap/bEG2+/FjeuvSa4+3yrLMPo3sJADGkNrEHvgq0sfsN/dnqg==`。这是元数据与包完整性核对，不是上游源码可复现构建证明。
- 以上均无本地补丁、不 vendor。升级或补丁另行提交审核，记录上游版本、提交、integrity、补丁差异与移除条件并重新运行本验收；不修改模块缓存或 `node_modules`。复用已有 `esbuild@0.25.12` 打包 IIFE。`bundle.js` 不入库，仅 `pluginpoc` 构建标签下嵌入 Go。没有运行时 Node、下载、目录扫描、插件安装或第三方加载入口。`cmd/app` 与 `internal/agent` 的依赖闭包均无示例或 MoeJS；后者非标准库仅自身和 `internal/core`。

## 可观察契约

1. [入口](../../internal/pluginpoc/bundle.go) 只接收 Host 的 Registry、可信 scope 解析器、实例、generation 和精确授权副本。没有外部脚本参数。此样例的固定声明仅允许 `demo.echo`，不是新 Manifest 格式。`Start` 先装配 [Cordis Root](../../libs/plugin-poc/index.ts)；`inject` 等待 `frostagent_core` 后激活 Fiber，Effect 安装唯一 `echo`。示例只看 [SDK 接口](../../libs/plugin-poc/frostagent_core.ts)，不接收 Cordis 内部上下文、宿主对象或原始传输。启动返回 `echo` 后，Go 以 `Plugin/example/generation` 注册 `plugin__example__echo`；关闭先拒绝新调用、取消并排空执行、按句柄撤销，再释放 Fiber、Effect、Service，检查释放结果。异常清理仍丢弃 VM。单实例串行，排队可取消，实例间没有共享请求状态。
2. [协议 v1](../../internal/pluginpoc/protocol.go)：双向 JSON 字符串，`protocolVersion: 1`、`requestId`、`method`、字符串 `payload`；Go → JS 为 `start/invoke/stop`，JS → Go 为 `demo.echo`。响应为同版本、同请求 ID、`ok` 与 `data` 或 `error:{code,message,retryable:false}`。不传播异常文本或内部诊断。限制 32 KiB 信封、4,096 UTF-8 字节文本、一次有效能力请求；没有完整通用 Schema 校验承诺。Host 只消费成功数据，错误不自动重试。`TestCordisLifecycle` 实测三个阶段回调数 0/1/0，Host 响应与输入不同。
3. 身份和权限不来自 JSON 或模型调用 ID。P1 [执行器上下文](../../internal/toolruntime/dispatch.go) 只在 Plugin 执行期间携带实际 Invocation，重查请求策略、取消状态、注册指针、Registry 和句柄。Go 在每次 JS 调用发放独立回调，结束即失效。[Host](../../internal/pluginpoc/host.go) 在排队前后及回调提交前重取当前可信实例、Actor、会话、epoch，检查活动状态、声明与管理员授权，关闭及撤权与内存提交共享锁。仅本地受控测试另声明 `demo.receipt`，最多保留 64 个无负载的内存回执，记录实际注册、owner、调用及 scope，不入库。验证失效后不得追加，先前记录仍可查；不等同于持久审计、远端提交或回滚。无进程、消息、平台操作、文件、网络、存储等高风险接口。
4. [前台集成](../../internal/llm/plugin_poc_test.go) 只在显式标签测试内组装真实 `Engine.InstallTools` 和 P1，使用本地 Provider 替身及临时 SQLite。活动样例的消息/动作样文本完整进入工具响应和归档，不触发两种 Hook 或 MemoryWritten。请求发出后关闭，首响应的旧调用无执行事件，同一 Run 第 2 轮已无定义。另测重名拒绝、换代旧快照失效、启动取消、关闭及未启用时基础对话。独立测试注入 JS 启动、调用和销毁异常，邻居实例仍能调用。

## 有界实验结果

环境：Windows amd64，Go 1.27.3，Node 24.20.0（只构建），pnpm 10.33.0。仅在单独 Go 测试进程，外层命令 140 秒上限，`go test -timeout 90s`，单个 JS 调用最长 3 秒，`GOMEMLIMIT=256MiB` 为 Go 软目标而非 OS 隔离。以下为一次 `pluginpoc,purego` 样本，不是跨机器时延保证。

- [同步循环 / 未决 Promise](../../internal/pluginpoc/limits_test.go)：JS 已进入后显式取消，两者退出耗时均低于本次计时分辨率（报告 0s）；150 ms deadline 到 VM 退出分别 195.4 µs 和 512.1 µs，均在 1 秒内。检查实际调用已退出、无 pending jobs；下一请求尝试调用已结束回调得到 `permission_denied`，原能力只执行一次。没有可唤醒 Promise 的外部事件源，未决状态只等待取消；不证明任意阻塞 Go 回调可中断。
- **累计分配门槛未达标**。`Options.MemoryLimit = 33,554,432`，每请求 `ReleaseCallData`。固定申请 33 MiB 时引擎记账 34,603,552 B、一次 `ErrMemoryLimit`、未到尾；Adapter 记账 34,603,728 B、一次命中、`quota_exceeded`。对照 40 个顺序丢弃的 1 MiB 数组：原生 41,950,576 B、0 次命中、5.0363 ms 到尾；Adapter 41,950,752 B、0 次命中、4.2085 ms，**执行完才拒绝输出**。另测短命分配后未决等待，保留原始 deadline，不误报原生内存中断。均为固定负载，不做 OOM 测试。
- 原因与边界：上游 `runtime.go` 的 `Options.MemoryLimit`、`RebaseAllocation` 明确说明超限先重估存活量，垃圾可被折抵。该版本未见关闭重估的公开配置。`Stats` 只能在 VM 所属 goroutine 读取；`AddLiveRoots` 只用于补充根，并非任意中断钩子。Adapter 在回调入口和成功返回检查 `AllocatedBytes` 增量，不并发轮询、不把 `RequestAllocatedBytes` 当累计值。不能保证连续 JS 在跨过累计阈值时停止，亦不是 RSS、Go 堆、编译器、进程崩溃或不受信代码隔离保证。
- [完整生命周期与复用](../../internal/pluginpoc/retention_test.go)：预热一次，随后 100 次真实打包产物加载、注册、调用及卸载，各次检查无注册、VM、执行或占用；之后同一实例连续 10,000 次 P1 调用，分段检查无挂起任务。下表单位为字节，GC 为进程累计次数，所有采样 goroutine 均为 2。GC 后堆有波动，没有观察到持续增长；有限负载不能证明长期绝无泄漏。

| 阶段 / 次数 | GC 前 HeapAlloc | GC 后 HeapAlloc | GC |
| --- | ---: | ---: | ---: |
| 卸载 0 | 4440904 | 1635120 | 38 |
| 20 | 4535544 | 1655016 | 74 |
| 40 | 2618920 | 1417384 | 110 |
| 60 | 5001976 | 1674120 | 147 |
| 80 | 4566208 | 1674440 | 182 |
| 100 | 2643072 | 1419096 | 222 |
| 调用 0 | 4431704 | 2334152 | 224 |
| 2000 | 3471296 | 2233352 | 232 |
| 4000 | 3790000 | 2238488 | 240 |
| 6000 | 3050024 | 2239240 | 248 |
| 8000 | 2323608 | 2243504 | 256 |
| 10000 | 2696352 | 2242984 | 265 |
| 最终关闭 | 2301240 | 1364728 | 266 |

## 复现和验证

在仓库根目录执行，需 Make、Bash、Go、buf、pnpm、Node 和支持 `-race` 的 cgo 工具链。干净环境先使用 [Makefile](../../Makefile) 的 `proto-generate-go` 目标：它通过 `proto-tools` 在 `.tools/bin` 安装缺少的 `protoc-gen-go` 和 `protoc-gen-connect-go`，再调用 buf 生成 Go protobuf。完整仓库测试另需 Web 资源。下面 `timeout` 指外层看护命令，也可使用带同等超时的执行器。CI 使用已有 Node/Go job 显式构建并跑带标签 race；不改变生产装配。

```sh
make proto-generate-go
pnpm install --frozen-lockfile
pnpm exec buf generate --template buf.gen.web.yaml
pnpm --filter @frostagent/web run build
pnpm --filter @frostagent/plugin-poc run typecheck
pnpm --filter @frostagent/plugin-poc run build
pnpm exec eslint 'libs/plugin-poc/*.ts'
pnpm exec prettier --check 'libs/plugin-poc/*.{ts,json}'
go test -tags pluginpoc,purego -count=1 -timeout 120s ./internal/pluginpoc ./internal/toolruntime
go test -tags pluginpoc,purego -count=1 -timeout 120s -run '^TestPluginPoC' ./internal/llm
go test -race -tags pluginpoc,purego -count=1 -timeout 120s ./internal/pluginpoc ./internal/toolruntime
go test -race -tags pluginpoc,purego -count=1 -timeout 120s -run '^TestPluginPoC' ./internal/llm
GOMEMLIMIT=256MiB timeout 140s go test -tags pluginpoc,purego -timeout 90s -count=1 -v -run 'Test(Allocation|Cumulative|Interrupt|Exception|CordisLifecycle)' -bench '^BenchmarkCordisRetention$' -benchtime=1x ./internal/pluginpoc
```

实际验证时，主会话已用本机预装的上述两个插件和 `buf generate` 生成 Go protobuf 基线，未执行 `make proto-generate-go`。其余上述构建与检查通过。另实际运行 `go test -count=1 -timeout 300s ./...`、`go test -race -tags pluginpoc -count=1 -timeout 300s ./internal/pluginpoc ./internal/toolruntime ./internal/llm ./internal/agent`。构建和静态检查另计：`go build ./...`、`go vet ./...`、带 `pluginpoc,purego` 的上述 PoC、Host、Registry 三包 `go vet`、`CGO_ENABLED=0 go build -tags pluginpoc,purego ./internal/pluginpoc`、`go mod verify`、变更 Go 文件 `gofmt -l` 和 `git diff --check`。诊断 `go mod tidy -diff` 另建议变更 winio 直接性与测试依赖校验和，未执行全量整理，保留最小依赖增量。

未运行外部服务、实际平台、第三方插件、生产安装、Docker 镜像构建、破坏性进程实验或 Windows Smoke。回滚见 [审计 §12](p0_behavior_audit.md#12-p6-受控-js-实验与回滚)。

## 第二轮：Option A 重新验收

**适用标准。** `8d7fda7e` 在复验前单独冻结 [A](p6_acceptance_a.md)。只对受信仓库示例采用 **32 MiB 引擎存活量额度 + 每请求 32 MiB 累计分配的 Host 入口及输出门禁**。首轮短命分配仍能执行到尾，并未实现累计硬中止。版本、构建、信任范围、一次有效调用、3 秒 JS 执行时限、取消后 1 秒退出及首轮其余条件不变。

**跨调用对照。** [有界回归](../../internal/pluginpoc/budget_test.go) 在同一 VM 中每次向数组追加 1 MiB，最多 40 次，分别由全局和仅 Go 持有的 dispatch 闭包引用。`ecc5eed8` 两组均接受了 40 次，`LiveBytes=0`、无额度命中。`ReleaseCallData` 在相邻采样之间重置了计量，且 Go 持有的函数不是自动可见的根。`9300e6aa` 为该函数注册 `AddLiveRoots`，在脚本装载及各次调用后用 `ReleaseScratch` 释放工作区并用 `RebaseAllocation` 按引擎节奏重估；本接口只传字符串，不持有 `FromGo` 对象图。保留原始调用错误，不用清理错误替换它。

- 两组第 16 次返回后均已计入至少 16 MiB 存活量。第 32 次均以 `quota_exceeded` 拒绝，无可交付输出；当次仅计 1,048,928 B，`LiveBytes` 分别为 33,562,848 和 33,562,816 B，`MemoryLimitHits` 各为 2（含重估，不能当作两次独立失败）。单次 33 MiB 仍命中一次、未到尾。**额度取决于引擎记账及重估时点，测量值可略超 33,554,432 B**，不是对 RSS、Go 堆、进程崩溃或任一时刻物理内存的限制。
- 40 个短命数组：原生 41,950,576 B、0 命中、1.5524 ms 到尾；Adapter 41,950,752 B、0 命中、3.676 ms，拒绝输出。独立验证初始化超额不发布 VM；实际 P1 调用在累计超额后请求能力，JS 收到 `quota_exceeded`，内存回执为零，JS 随后返回的合法输出也被拒绝。下一次正常调用可提交，再下一次请求两次仅首个成功。超额后等待超时仍报告 deadline。
- 未指定更短上游时限的未决 Promise 在 3.0002895 秒返回 deadline。主动取消同步循环、未决 Promise 均测得 0s（计时分辨率内），150 ms deadline 后退出分别用 636.1 µs、670.6 µs；无排队任务或仍有效旧回调。失败实例不影响另一个实例。
- 同环境重跑固定基准，采样 goroutine 均为 2。100 次完整卸载无有效注册、调用或 VM 残留，预热后有波动；10,000 次调用期间 GC 后堆未持续增长，最终关闭后回落。仅代表该负载，单位 B；下列数列按对应次数排列。

| 阶段与采样次数 | GC 前 HeapAlloc | GC 后 HeapAlloc | 累计 GC |
| --- | --- | --- | --- |
| 卸载 0/20/40/60/80/100 | 2382360/5053976/4748008/2902592/4499496/4607520 | 1397680/1662144/1676344/1621544/1678408/1670424 | 66/102/140/177/216/252 |
| 调用 0/2000/4000/6000/8000/10000 | 2446352/5918160/2486936/4403744/3352840/3470952 | 2287192/2249496/2247760/2252848/2242000/2245304 | 255/262/271/279/287/295 |
| 最终关闭 | 2297832 | 1374904 | 296 |

**复现。** 沿用上面干净环境的构建步骤，用以下命令执行第二轮；外层仍需独立超时保护。`GOMEMLIMIT` 只设置 Go 软目标。

```sh
GOMEMLIMIT=256MiB timeout 140s go test -tags pluginpoc,purego -timeout 90s -count=1 -v -run 'Test(LiveBudget|Cumulative|DefaultExecutionLimit|Allocation|Interrupt|Exception|CordisLifecycle)' -bench '^BenchmarkCordisRetention$' -benchtime=1x ./internal/pluginpoc
go test -count=1 -tags pluginpoc,purego -timeout 180s ./internal/pluginpoc ./internal/toolruntime ./internal/agent ./internal/llm
go test -race -count=1 -tags pluginpoc,purego -timeout 300s ./internal/pluginpoc ./internal/toolruntime ./internal/agent ./internal/llm
GOMEMLIMIT=256MiB go test -race -tags pluginpoc,purego -count=3 -shuffle=on -timeout 90s -run 'Test(LiveBudget|CumulativeBudget|Receipt|HostRejects|CordisOldSnapshot|Interrupt)' ./internal/pluginpoc
```

**第二轮实际验证。** 以上测试和基准通过，包括权限、并发、失效后提交拒绝、模型请求刷新与关闭或启动失败时基础对话。默认 `go test -count=1 -timeout 300s ./...` 通过。另通过冻结安装、PoC TS typecheck、构建、ESLint、Prettier、`go build ./...`、`go vet ./...`、带 `pluginpoc,purego` 的 PoC/Host/Registry `go vet`、禁用 cgo 的带标签 PoC 构建、`gofmt -l` 和 `git diff --check`。复用首轮生成的 protobuf、Web 资源，未重新运行 Make、Web 构建或首轮列出的未执行项。回滚时先关闭受控 VM 并停止带标签测试；如回到 `ecc5eed8`，本轮跨调用计量即失效，必须同时撤回 A 通过结论。完整撤回按审计 §12 返回 P5，无数据迁移。
