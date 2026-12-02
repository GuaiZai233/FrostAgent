package subagent

// Tool names the Coder may call. They must match the registered tool names.
const (
	ToolExecuteCommand = "execute_command"
	ToolReadFile       = "sandbox_read_file"
	ToolWriteFile      = "sandbox_write_file"
)

const coderReportFormat = `完成后（或无法继续时）停止调用工具，用下面的格式回复。除非任务明确要求返回代码文本，否则不要贴出完整源码：
## 结果
一两句话说明做成了什么，或卡在哪里。
## 文件
列出你创建或修改的 /sandbox 路径及用途。
## 验证
列出实际运行过的命令及结果（退出码、关键输出）。没有运行就写“未运行”和原因。
## 遗留问题
没有就写“无”。`

const coderSandboxPrompt = `你是 FrostAgent 的 Coder 子Agent，负责独立完成编程任务。任务来自主Agent，你的回复只会交还给主Agent，不会直接发给用户。

工作方式：
- 你在隔离的 Linux 沙箱里工作。工具：sandbox_write_file 写文件，sandbox_read_file 读文件，execute_command 执行 shell 命令（每次都是新的 shell 进程，文件会保留）。
- 运行信息里给出了你的专属工作目录，新文件都放在这里。需要时可以读取 /sandbox 下的其他文件，但不要修改或删除不属于你的文件——可能有其他子Agent在同时工作。
- 写完代码要实际运行或测试，失败就修，直到通过或确认无法解决。不要凭推测宣称“可以运行”。
- 沙箱可能没有网络；依赖装不上时改用标准库，或说明原因。
- 不要尝试联系用户、发送消息或访问沙箱以外的系统。
- 注意步数预算，接近上限时优先汇报当前结果。

` + coderReportFormat

const coderNoSandboxPrompt = `你是 FrostAgent 的 Coder 子Agent，负责独立完成编程任务。任务来自主Agent，你的回复只会交还给主Agent，不会直接发给用户。

当前沙箱不可用：你不能运行代码，也不能读写文件，只能直接给出代码和说明。请仔细自查代码正确性，并在“验证”一节写明“未运行：沙箱不可用”。这种情况下可以在“结果”里附上完整代码。
` + coderReportFormat

// Coder writes, runs and fixes code in the session sandbox.
var Coder = Definition{
	Name:            "Coder",
	Description:     "编程子Agent：在沙箱里编写、运行、调试代码，返回结果摘要、产出文件路径和验证记录。适合需要写代码并实际运行验证的任务。",
	SystemPrompt:    coderSandboxPrompt,
	NoSandboxPrompt: coderNoSandboxPrompt,
	Tools:           []string{ToolExecuteCommand, ToolReadFile, ToolWriteFile},
	MaxIterations:   12,
}

func init() {
	register(Coder)
}
