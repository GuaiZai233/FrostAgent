# 计费系统设计文档 (Count / Billing)

> 本文档系统阐述 FrostAgent 计费系统（雪花计费）的架构、接口、数据流、保护机制与实现方案。

---

## 一、设计原则

运行时注入按任务链累计消费：每次注入重置迭代预算但不重置调用号/费用。已成功的迟到响应即使被丢弃仍结算，真正取消的调用释放预扣款，聚合回执仅由当前有效轮次发送。详见[运行时注入](runtime-injection.md)。

1. **Fail-Closed（故障闭合）与资金安全**：
   - 计费系统不可用或网络异常时，拒绝发起对话，防止未授权与无限穿透。
   - 对话前预先计算最大可能开销并执行预扣款（Reserve），模型调用结束后按实际消耗结算（Commit），多退少补；异常时全额释放（Release）。
2. **定点数最小单位（Minor Unit / 厘）**：
   - 系统内部一律采用整数 `int64` 表示最小单位（1 雪花 = 100 厘 / minor units，即 0.01 雪花），杜绝浮点数精度丢失问题。
   - 向上取整原则：计算开销不足 1 厘时向上舍入为 1 厘，确保开销覆盖。
3. **单轮与 Tool 循环全生命周期隔离与计费**：
   - Agent 工具循环中的每一轮迭代独立估算、预占与结算。
   - 若中途某轮出现余额不足，立即安全终止后续循环，已执行的轮次开销不予回退。
   - 若 Tool Call 轮次的 Commit 结算失败，立即阻断后续工具执行并返回错误，避免"免费调用产生外部副作用"。
4. **多模态与视觉前置边界防护**：
   - 包含图片的多模态请求在下载图像或调用视觉模型前，前置查询用户余额。余额为 0 或欠费时快速失败拦截。
5. **硬上限与防恶意攻击防护**：
   - 单条输入字符数上限（30,000 runes）。
   - 子 Agent 保留独立的上下文预算（MaxContextTokens = 128,000），主对话由上游判断上下文是否超限。
   - 单次工具输出硬截断保护（MaxToolOutputBytes = 128 KiB）。

---

## 二、系统架构与数据流

```
                ┌──────────────────────────────────────────────┐
                │          OneBot Adapter / WS Server          │
                └──────────────────────┬───────────────────────┘
                                       │ 1. 接收用户消息
                                       ▼
                     ┌───────────────────────────────────┐
                     │ 包含图片? ──▶ 前置余额校验 (Balance) │
                     └─────────────────┬─────────────────┘
                                       │ 2. 构造 RunContext (带 BillingRunState)
                                       ▼
                       ┌───────────────────────────────┐
                       │      LLM Agent Engine         │
                       └───────────────┬───────────────┘
                                       │
        ┌──────────────────────────────┴──────────────────────────────┐
        ▼ 每轮迭代 (Iteration)                                         │
┌──────────────────────────────┐                                      │
│ 1. 上下文与输入 Token 估算     │                                      │
│    (EstimateMessagesTokens)  │                                      │
└──────────────┬───────────────┘                                      │
               ▼                                                      │
┌──────────────────────────────┐                                      │
│ 2. 预扣款 (ReserveLLM)       │ ──▶ POST /v1/billing/llm/reserve     │
│    余额不足 ──▶ 立即终止循环  │                                      │
└──────────────┬───────────────┘                                      │
               ▼                                                      │
┌──────────────────────────────┐                                      │
│ 3. 调用模型 (Provider.Chat)   │                                      │
│    失败 ──▶ 释放 (ReleaseLLM) │ ──▶ POST /v1/billing/llm/release     │
└──────────────┬───────────────┘                                      │
               ▼                                                      │
┌──────────────────────────────┐                                      │
│ 4. 实际用量结算 (CommitLLM)   │ ──▶ POST /v1/billing/llm/commit      │
│    失败且含 ToolCall ──▶ 阻断 │                                      │
└──────────────┬───────────────┘                                      │
               ▼                                                      │
┌──────────────────────────────┐                                      │
│ 5. 执行工具并截断 (128 KiB限制)│                                      │
└──────────────┬───────────────┘                                      │
        ▲      │ 产生 tool 消息                                        │
        └──────┴──────────────────────────────────────────────────────┘
                                       │ 循环结束
                                       ▼
                ┌──────────────────────────────────────────────┐
                │  生成账单回执 (Receipt) 并拼接触发回复发送      │
                └──────────────────────────────────────────────┘
```

---

## 三、核心模块与接口设计

### 3.1 计费客户端（`internal/billing/client.go`）

封装与 Alcyone 计费微服务的交互，支持超时控制、重试与标准错误解析：

```go
type Client interface {
    Balance(ctx context.Context, platform, externalID string) (*BalanceResponse, error)
    ReserveLLM(ctx context.Context, req ReserveLLMRequest) (*ReserveLLMResponse, error)
    CommitLLM(ctx context.Context, reservationID string, actualMinor int64) (*CommitLLMResponse, error)
    ReleaseLLM(ctx context.Context, reservationID string, reason string) (*ReleaseLLMResponse, error)
}
```

- **错误类型**：
  - `ErrInsufficientFunds`（余额不足，HTTP 402）
  - `ErrNotFound`（用户或预扣款记录不存在，HTTP 404）
  - `ErrIdempotencyConflict`（幂等冲突，HTTP 409）
  - `ErrReservationExpired`（预扣款超时已自动释放，HTTP 410）
  - `ErrReservationTerminal`（预扣款已结算或已释放，HTTP 409）

### 3.2 定价表与成本计算（`internal/billing/pricing.go`）

- 维护模型定价映射表，支持环境变量/远程动态配置与默认回退机制。
- 计算公式：
  $$\text{CostMinor} = \left\lceil \frac{\text{PromptTokens} \times P_{\text{prompt}} + \text{CompletionTokens} \times P_{\text{completion}}}{1,000,000} \right\rceil$$
- 保证若模型有定价且发生调用，单次结算开销至少为 1 厘（0.01 雪花）。

### 3.3 本地快速分词与 Token 估算器（`internal/billing/tokenizer.go`）

- 专为 CJK（中文/日文/韩文）、英文单词、数字、标点符号与 Emoji 设计的高性能轻量分词估算器。
- Chat Completions 的 assistant 消息保存的 `reasoning_content` 按解码后的文本计入上下文与预扣 Token 估算，涵盖工具调用回复和普通最终回复。估算发生在路由前，因此即使后续切换端点或模型而不再回放旧状态，仍保守计入保存的思考内容；不直接计入其他协议的整个 `ProviderState`，避免重复计算其正文与工具调用。
- 结合 ChatML 结构开销（消息头 `<|im_start|>`、工具调用元数据）进行预占 Token 量估算：
  $$\text{ReservePromptTokens} = \lceil \text{EstimatedPromptTokens} \times \text{SafetyMultiplier} \rceil$$
  $$\text{ReserveTokens} = \text{ReservePromptTokens} + \text{MaxOutputTokens}$$

---

## 四、安全与防护策略

### 4.1 会话上下文裁剪与完整性（`MaxHistory = 50`）
- 会话历史保留最近 50 条消息。
- 历史裁剪遇到 `role == "tool"` 消息时，自动向前追溯并保留关联的 `assistant (tool_calls)` 消息，防止破坏模型调用上下文结构。

### 4.2 工具循环计费（Per-Iteration Loop Billing）
- 普通对话和子 Agent 由可信 Go 调用方通过 `agentservice.Billing` 执行每轮预扣与结算。调用方决定付款身份、路由、价格配置和已有豁免条件。计费凭据、预扣编号和任务账本不传给脚本。
- 使用公共模型服务时，已选模型的调用方须把解析路由时的原快照传给 `Prepare`。尚未选模型时，可将空模型名和公共服务的 `Provider` 直接交给 `Prepare`，由它在预扣前取得快照并解析路由。包装器转发调用也必须保留原上下文和快照。模型名相同不能代替原快照，旧请求不能转给新一代。
- 预扣前检查快照是否有效。直接使用公共模型 `Provider` 时，还会核对模型名和实际路由，避免失效请求消耗首次赠送。请求设置了 `BoundedOutput` 和正数 `MaxTokens` 时，按这个输出上限预扣。普通对话仍沿用原配置估价。结算使用预扣时的单价和实际用量。
- 同一份预扣只允许向公共模型服务转发一次，普通请求和流式请求共用这个限制。模型服务按实际工作负载核对路由后再复核访问权限。子 Agent 到这一步才确认使用续跑检查点，解析失败会归还原检查点。打断等待数据库连接的权限查询时，同一发言者的下一轮可以接手。
- 如果同一任务链内被打断的旧请求仍在占款，新请求可以直接预扣。只有明确收到余额不足、且旧预扣成功释放或结算时，才用新调用编号和幂等键重试一次。重试期间被打断就停止。网络错误不触发这次重试。
- 等待预扣时取消，调用者可以先退出，计费请求仍受超时约束。迟到的有效预扣由后台释放。模型开始执行后由同一个工作协程负责结算或释放。已成功的调用即使在结算期间被打断，仍记录用量和费用，迟到的正文和工具调用会被丢弃。
- `BillingRunState` 累计任务链内的调用。最后一个有效轮次等全部预扣处理完毕，再刷新余额并汇总回执。临时会话与子任务保持独立账本。定时任务沿用原用量统计方式。

### 4.3 视觉前置边界防护（Vision Boundary Check）
- 在解析消息段包含图片时，先检查用户余额。若余额 $\le 0$，直接中断并提示充值，避免无效产生图片下载流量与视觉模型消耗。

### 4.4 消息尺寸与工具输出硬限制
- 单条用户消息长度超过 30,000 字符时，前置拦截拒绝处理。
- 主对话的 Token 估算用于计费预扣，不作为上下文硬上限。若上游拒绝超长请求，沿用模型调用失败流程。
- 工具执行结果超过 128 KiB (`MaxToolOutputBytes`) 时，进行 UTF-8 字符边界安全回退截断并附带截断标记提示。
