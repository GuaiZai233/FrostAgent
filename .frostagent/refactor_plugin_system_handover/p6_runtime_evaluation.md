# P6：MoeJS 与 Cordis 受控样例评估

**结论：未通过 [预设验收](p6_acceptance.md)（`6e76d78e`），不冻结选型。** 保留超过 32 MiB 的单次分配确实被原生中断，但总计超过 32 MiB 的短命分配仍能执行到尾。拒绝输出、拒绝后续提交及 deadline 都不是每请求累计分配上限。以下回归包含对已知限制的刻画；测试命令成功不等于 P6 全部达标。现阶段继续限定仓库受控示例，不开启插件入口、不进入 P7。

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
