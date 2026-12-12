# QQ 语音、音频与视频

原生 OneBot 收到语音（`record`）、视频（`video`）或扩展名为音频/视频的文件（`file`）
时，处理方式与图片对齐：

1. 「多模态（全链路）」指定模型时，专用模型通过独立请求转述内容，主对话收到带不可信标记的转述文本。
2. 跟随主对话模型时，音视频作为原生内容随主对话请求发送。主模型需要声明对应的 `audio` 或 `video` 能力，且接口格式必须支持该类型。
3. 未配置或设为 Disabled 时，主对话只收到 `[语音]`、`[视频]` 或 `[文件:…]` 占位符及禁用说明。配置的路由或主模型能力不可用时，同样保留占位符并提供路由不可用说明。

图片使用「多模态（图片）」绑定，规则相同，主模型需要声明 `vision` 能力。禁用时保留 `[图片]` 占位符及禁用说明，`inspect_message_image` 工具也不可用。图片绑定可由群级设置覆盖。

升级时，依赖旧版自动直传的部署如果未配置或禁用了 `media` 路由，将失去原生音视频输入。`vision` 路由采用相同的默认禁用规则，群聊还需核对其图片覆盖设置。恢复原生输入请显式选择跟随主对话模型。

引用消息中的图片和音视频采用相同的路由规则。专用模型的音视频转述结果经过 `MEDIA_RESULT` 来源的 Watchdog 审查，风险内容会被脱敏或剔除。原生音视频输入没有转述文本，因此不执行这一步转述结果审查。计费开启时，下载或转述前与识图一样先检查余额。

## 配置与降级兼容

「多模态（全链路）」只能在实例默认（全局）配置，群级模型配置不提供该项；
保存或发布时若请求携带群级 media 覆盖，会被后端直接拒绝，而不是静默丢弃。
未配置时不写入默认 media 绑定，旧版本可以直接读取。
已显式配置全局 media 路由的实例，降级到不认识 `media` workload 的旧版本前，
需先将全局 media 设为 Disabled（不保留模型 ID）并发布，否则旧版本会拒绝加载该配置。

### 已知限制

升级会清理旧版 OneBot 会话 checkpoint 中的附件来源。checkpoint 仍为版本 1，新保存的 OneBot checkpoint 会写入可选的 `OneBotTransportSanitized` 标记，以便重新加载时保留用户输入的字面示例（如 `[CQ:image,file=example.png]`）。回退到 `0f6a19c8` 后，加载会话时可能立即把这类示例替换为占位符。若回退到本 PR 之前的 `509435c2` 并保存会话，该版本重写 checkpoint 时会丢弃它无法识别的标记，再次升级并加载会话时可能把示例替换为占位符。被替换的示例可能永久丢失。

## 不持久化

音视频字节只在本轮请求的内存里存在，用完即丢弃：不写入数据库、不导入沙箱、
不进入会话 checkpoint 和日志图片缓存。请求日志和面板中的“最近一次实际请求”
只保留 `[audio omitted: …]` / `[video omitted: …]` 占位符（格式、大小、SHA-256）；
入口安全审查仅接收附件占位符。传输日志省略 CQ 附件参数和内嵌转发内容，消息段数组中的内联音视频字节替换为大小占位符。转述请求的用量计入“多模态理解”。
持久化的只有转述文本：群聊消息的转述会显示在面板会话中对应消息下方，
私聊则作为用户消息的一部分保存。

## 读取方式与限制

- 每轮（当前消息加引用）最多读取 4 段音视频，合计不超过 20 MiB；超出部分按无法读取处理。
  内联 Base64 会先按编码长度检查，超限时不会解码。
- 语音通过 `get_record`（`out_format=mp3`）请求网关转码，并使用返回的 Base64。
  QQ 原生语音是 SILK/AMR 编码，通用模型无法解码；网关没有返回转码结果时，
  会回退到消息段自带的下载地址，若拿到的仍是 SILK/AMR 则按无法读取处理。
  NapCat 需要安装 ffmpeg，并开启返回 Base64 的相关配置。
- 视频优先下载消息段中的 QQ 媒体地址，失败时调用 `get_file`。
- 音视频文件与[接收文件](qq-inbound-files.md)使用相同的受信任 QQ 下载域名和下载器；
  网关返回的本地文件路径不会被直接读取。音视频文件不会作为普通附件导入沙箱，
  也不会出现在 `received_files` 中（按需导入见 #405）。

## API 格式

- OpenAI Chat Completions：音频使用 `input_audio`，视频使用 `video_url`（Base64 data URL）。
- Gemini generateContent：音视频均使用 `inlineData`。
- Anthropic Messages 与 OpenAI Responses 不支持音视频输入。跟随主对话时会保留占位符并提示路由不可用。若专用转述模型使用这些格式，转述会失败并按无法读取处理。
- 使用 DashScope 上的 Qwen-Omni 等需要流式输出的模型时，请在模型路由中勾选 `stream` 能力标签，并使用 Chat Completions 兼容端点。
  客户端会聚合完整响应后再处理结果，QQ 仍然一次性收到回复。流式请求发往 DashScope 共享端点或[官方工作空间端点](https://www.alibabacloud.com/help/en/model-studio/qwen-api-via-openai-chat-completions)
  （例如 `https://{WorkspaceId}.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1`）上的 Qwen-Omni 系列模型时，
  `input_audio.data` 会加上 `data:;base64,` 前缀。其他 Chat Completions 请求继续发送裸 Base64。
