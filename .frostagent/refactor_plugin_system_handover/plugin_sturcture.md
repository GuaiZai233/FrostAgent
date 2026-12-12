# 插件结构

### 管理页面

FrostAgent 按插件根目录下的固定路径识别页面，不读取 `metadata.yml` 的 `panels` 字段。两个入口均可选，插件内部的子页面由插件自行导航。

- `dash/general/index.html`：插件主页，例如人数管理、历史统计。
- `dash/settings/index.html`：自定义设置页，例如按机厅分别设置重置时间。

只有插件声明并获授 `ui.panel` 后，宿主才显示和加载对应的自定义页面。没有可用的自定义主页就隐藏主页入口。

设置页只显示一个。优先使用已获授权的自定义设置页；否则，若存在 `settings.schema.json` 或 `settings_schema.yml`，由宿主根据 Schema 生成表单；两者都没有则隐藏设置入口。只要提供了 Schema，后端就按它校验配置，无论使用哪种页面。

### 插件入口与目录

- 默认加载 `main.js`，无需声明。
- 入口在其他位置时，通过可选的 `"main": "dist/main.js"` 覆盖。

```text
maimai-counter/
├── metadata.yml
├── permissions.yml
├── main.js
├── assets/
├── settings_schema.yml (optional)
└── dash/
    ├── general/
    │   └── index.html
    └── settings/
        └── index.html
```

---

## 一、`metadata.yml`

`.yml` 和 `.yaml` 都能解析。

```yaml
name: frostagent_plugin_maimai_counter
display_name: 舞萌机厅人数
short_desc: 群聊机厅人数查询与管理
desc: |
  支持通过群聊命令查询、设置和增减机厅人数。
  多个群可以共享人数，并支持每日自动重置。

version: "0.1.0"
author: frostfallx
repo: [https://github.com/example/frostagent_plugin_maimai_counter](https://github.com/example/frostagent_plugin_maimai_counter)
social_link: [https://github.com/frostfallx](https://github.com/frostfallx)
license: MIT

frostagent_version: ">=1.0.0 <2.0.0"
api_version: "^1.0.0"

permissions:
  - name: events.message.read
    scope:
      chatTypes: [group]
      groupsFrom: /enabledGroups
    reason: 识别人数查询和修改命令。

  - name: messages.send
    scope:
      target: currentConversation
    reason: 向命令所在群发送结果。

  - name: storage.private
    scope:
      access: [read, write]
    reason: 保存人数和操作记录。

  - name: jobs.schedule
    reason: 每日自动重置人数。

  - name: ui.panel
    reason: 提供人数管理页面。
```

---

## 二、`settings_schema.yml`

默认解析方言：`$schema: https://json-schema.org/draft/2020-12/schema`。开发者默认不要声明；声明对了别管，错了就报错。

```yaml
title: 机厅人数配置
type: object
additionalProperties: false

required:
  - enabled
  - venueName
  - enabledGroups
  - maxCount
  - dailyReset
  - resetTime

properties:
  enabled:
    type: boolean
    title: 启用插件
    default: true
    x-ui:
      widget: switch

  venueName:
    type: string
    title: 机厅名称
    description: 显示在人数查询结果中的名称。
    minLength: 1
    maxLength: 50
    default: 吾悦舞萌
    x-ui:
      widget: text
      placeholder: 请输入机厅名称

  enabledGroups:
    type: array
    title: 启用群聊
    description: 选中的群共享人数数据；留空时不处理群消息。
    uniqueItems: true
    default: []
    items:
      type: string
      minLength: 1
    x-ui:
      widget: group-selector

  maxCount:
    type: integer
    title: 人数上限
    minimum: 1
    maximum: 100
    default: 20
    x-ui:
      widget: slider

  dailyReset:
    type: boolean
    title: 每日自动清零
    default: true
    x-ui:
      widget: switch

  resetTime:
    type: string
    title: 清零时间
    description: 按北京时间执行。
    pattern: '^([01][0-9]|2[0-3]):[0-5][0-9]$'
    default: "00:00"
    x-ui:
      widget: time
      visibleWhen:
        path: /dailyReset
        equals: true
```

---

## 三、权限机制（`permissions.yml`）

权限根据 `permissions.yml` 显式声明，用户安装时确认后授权，运行时由宿主检查。代码本身不能自动获得权限。

例如：

```yaml
permissions:
  - name: events.message.read
    reason: 识别群聊中的人数命令

  - name: messages.send
    reason: 回复查询结果
```

- **声明并获准**：允许使用对应能力。
- **未声明**：即使代码调用了相关 API，宿主也拒绝执行。
- **声明但代码没用到**：权限仍然存在，安装页面照样展示。
- **更新增加声明**：用户确认新增权限后才激活。

### 权限分类规则

| Category | 管什么 | 权限示例 |
| :--- | :--- | :--- |
| `events` | 接收事件、控制事件传播 | `events.subscribe`、`events.consume` |
| `messages` | 发送和撤回消息 | `messages.send`、`messages.withdraw` |
| `groups` | 管理群 | `groups.kick`、`groups.mute` |
| `storage` | 插件持久化数据 | `storage.read`、`storage.write` |
| `jobs` | 后台与定时任务 | `jobs.schedule` |
| `network` | 网络请求 | `network.request` |
| `llm` | 调用模型 | `llm.call` |
| `agent` | 修改 Agent 执行流程 | `agent.context.modify`、`agent.tools.intercept` |
| `files` | 宿主文件访问 | `files.read`、`files.write` |
| `process` | 宿主程序执行 | `process.exec` |

---

## 四、权限节点

所有权限都支持统一的 `scope` 结构，至少包括：

- `conversations`：`current` / `configured_whitelist` / `all`
- `type`：允许的事件类型
- `quota`：速率和用量上限

### `events`（明确不能跨插件）

- **`events.subscribe`**：订阅事件，读取获准事件的规范化内容。
- **`events.raw.read`**：读取平台原始业务事件 JSON；传输鉴权信息和宿主内部运行状态不属于该接口。
- **`events.consume`**：接管事件，停止后续业务处理或 LLM 对话。
- **`events.publish`**：发布插件自定义事件，只能使用本插件的事件命名空间。

### `messages`

- **`messages.send`**：发送消息，包含文字、消息链、图片、文件等。
- **`messages.withdraw`**：撤回消息，范围区分 Bot 自己的消息和群成员消息。
- **`messages.history.read`**：阅读消息历史记录，包括附件、特殊消息等。
- **`messages.extend`**：启用扩展消息能力，包括：转发消息或发送合并转发、添加或移除消息表情回应、向获准目标发送戳一戳等交互。

  ```json
  {
    "name": "messages.extend",
    "scope": {
      "operations": ["react", "poke"],
      "conversations": "current"
    }
  }
  ```

  允许的操作枚举为：
  - `forward`：逐条/合并转发
  - `react`：贴表情
  - `poke`：戳一戳

- **`messages.intercept`**：在发送前检查、修改或阻止出站消息。

### `groups`

- **`groups.info.read`**：读取群名称、简介及其他群信息。
- **`groups.members.read`**：读取成员列表、成员资料和群内角色。
- **`groups.settings.modify`**：修改群名称、公告等平台支持的群设置。
- **`groups.members.modify`**：修改成员群名片等平台支持的成员资料。
- **`groups.kick`**：将成员移出群聊。
- **`groups.mute`**：禁言或解除禁言指定成员、开启或关闭全员禁言。
- **`groups.admin.manage`**：设置或取消管理员，仍需满足平台权限。
- **`groups.requests.handle`**：同意或拒绝入群申请、群邀请。
- **`groups.leave`**：让 Bot 退出指定群聊。

### `storage`

- **`storage.read`**：读取插件持久化数据。
- **`storage.write`**：创建、更新、删除插件持久化数据，执行事务和原子更新。

### `jobs`

- **`jobs.schedule`**：创建或修改后台任务、延迟任务、周期任务。
- **`jobs.read`**：查询任务状态、执行记录和结果。
- **`jobs.cancel`**：取消待执行任务，或请求终止正在执行的任务。

### `network`

- **`network.request`**：发起 HTTP/HTTPS 请求。
- **`network.connect`**：建立获准协议的持续连接，例如 WebSocket、TCP、UDP。
- **`network.listen`**：在获准地址和端口监听连接，或接收外部请求。

### `llm`

- **`llm.models.read`**：查看管理员允许插件使用的模型配置及能力，不包含密钥。
- **`llm.call`**：发起模型生成请求，支持获准的输入输出模态和流式响应。
- **`llm.embeddings.call`**：调用嵌入模型生成向量。

### `agent`

- **`agent.context.read`**：读取当前 Agent 执行上下文中获准的内容。
- **`agent.plugin_context.modify`**：添加、替换或移除插件自己贡献给当前模型请求的上下文块（如插件提供的实时业务状态、机厅人数、插件检索到的资料、记忆片段、本轮临时提示）。不授予读取或修改其他上下文块的权限。
- **`agent.tools.register`**：注册可供 Agent 使用的插件工具。
- **`agent.tools.intercept`**：在工具执行前后检查、修改或阻止调用及其结果。
- **`agent.tools.call`**：主动调用宿主开放的工具，仍需通过该工具的权限检查。
- **`agent.model.intercept`**（⚠️ 高权限）：读取并修改当前模型请求的完整上下文、普通生成参数和模型返回正文，包括但不限于本轮系统提示词等一切发送给远端端点的内容。
- **`agent.model.select`**：为当前执行选择获准模型配置。
- **`agent.turns.operate`**：主动发起/取消 Agent 执行——插件主动叫 FrostAgent 开始一轮对话处理，即使当时没有任何用户发消息。

  ```json
  {
    "name": "agent.turns.operate",
    "scope": {
      "operations": ["start", "cancel"],
      "cancelTargets": "own"
    }
  }
  ```

- **`agent.memory.read`**：查询获准用户、群聊或会话的 Agent 记忆。
- **`agent.memory.write`**：通过宿主接口创建、修改或删除获准范围内的 Agent 记忆。

### `files`

- **`files.read`**：读取宿主文件、查看目录和文件属性。
- **`files.write`**：创建、覆盖、移动、重命名或删除获准范围内的文件。
- **`files.watch`**：监听获准目录或文件的变化。

> 每个插件只能在挂载的 `./plugin-name/tmp` 里生成临时 `rw-` 的文件。

### `process`

- **`process.exec`**（⚠️ 高权限）：启动获准宿主程序，传入参数并使用其标准输入输出。
  > 注：临时目录限制适用于插件文件 API；`process.exec` 是可能突破文件、网络限制的强权限。
- **`process.inspect`**：查询本插件启动的进程状态和资源使用情况。
- **`process.signal`**：向本插件启动的进程发送终止等获准信号。

### `interop`（插件之间联动）

- `events`（自定义业务事件）
  - **`interop.events.publish`**
  - **`interop.events.subscribe`**

### `ui`

- **`ui.panel`**：加载和运行插件提供的自定义前端 Panel。