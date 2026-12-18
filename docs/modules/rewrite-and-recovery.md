# 请求改写与响应恢复

## 职责

本模块负责各入站协议的字段遍历与改写、自动跳过判定、响应/流式/WebSocket 的反向恢复，以及轮次状态和资源的生命周期。规则与映射的静态语义见 [规则与映射](rules-and-mappings.md)。

## 协议载荷处理

| 入站协议 | 处理字段 |
| --- | --- |
| OpenAI Chat (`openai`) | 消息正文、refusal/reasoning 文本，助手 `tool_calls`/`function_call` 参数，`role: tool`/`function` 结果 |
| OpenAI Responses (`openai-response`) | instructions、消息、refusal、reasoning 可见 summary/content，function/custom/MCP 调用与结果，shell 命令和 stdout/stderr |
| Claude (`claude`) | system 与消息正文，`tool_use.input`、`tool_result.content` 及 MCP 调用；完整 thinking/redacted/签名增量透传 |
| Gemini (`gemini`) | system instruction、parts 文本、`functionCall.args`、`functionResponse.response`，snake_case 与 `partialArgs`，缺失角色推断 |
| Interactions (`interactions`) | `system_instruction`、嵌套输入/输出步骤、`function_call.arguments`、`function_result.result`（含步骤内增量） |
| `openai-decisions` | 已知输入文本及 `questions[].instructions`，可显式注入提示/追加最后一条用户输入；选项值/问题名/结构化答案原样交付 |
| `openai-speech` | 仅映射请求 `text`；响应侧不参与恢复 |

工具 JSON 参数和结构化结果按字符串值处理，保留 JSON 键、数字精度、协议工具名、`id`/`type`、调用标识、签名及媒体字段。字符串形式的合法 JSON 对象/数组命中后可能重新排版，业务 JSON 中同名 `id`/`type` 值按标识处理。Responses `/responses/compact` 与普通请求共享文本管道，宿主返回的压缩胶囊为不透明密文，回放展开后再次进入管道。

## 自动跳过

- 路径以 `/images/generations` 或 `/images/edits` 结尾的请求。
- `metadata.source` 为 `plugin_host_model_callback` 的主机嵌套模型回调。
- 空白/未知 `SourceFormat`、音频、视频、图像、通用二进制与 multipart 载荷直接透传。
- 判定使用宿主提供的 `request_path` 和 `source` 元数据；这些跳过仍保留宿主自身行为，不视为插件错误。

## 响应恢复与流式限制

- 支持非流式 JSON、裸 JSON 流帧及 SSE；SSE 分帧保留控制行、换行格式和事件顺序，支持一个块多事件或一个事件跨块。待拼接 SSE 数据上限 1 MiB，超限后原样送出、清除文本恢复前缀，并在下个事件边界恢复处理；超限前暂存参数增量按原序交付，受影响参数槽随后透传。
- CPA Scanner 会去掉行尾/空行，插件在确认字段边界后补回换行并用空行分隔事件；流开头注释或 `id:` 含形似字段文本时等待后续字段或实际行尾。独立心跳后收到完整终止记录直接送出。
- JSON 工具参数按调用分开组装；参数闭合后仅累加 delta 的客户端也收到完整恢复结果。SSE 暂存相关事件直到闭合，原始与改写输出合计最多 1 MiB，超限按原序释放；每轮最多 128 个并行工具字段，未闭合参数合计 1 MiB；断连/取消丢弃未闭合暂存。
- 自由文本即时交付，每轮最多 128 个即时文本字段、每字段 4 KiB 前缀。可证明前缀还原（如 `testin → testout`）；已发送前缀无法撤回时保留上游拼写（如 `private → public` 的 `pub`）；完整 `.done`/结果快照可恢复原词。
- Codex WebSocket 相同正文可开启独立新轮次；有父响应的续轮可继承 `response.completed`/`response.done`/`response.incomplete` 映射；重叠响应按响应 ID、item ID 或唯一 `stream_id` 归属，归属不明保留原文。每连接最多 128 个父响应；宿主给续轮分配新 `RequestID` 时按 `CallerScope`、协议、请求/执行模型与配置快照隔离，Responses 需上游回显相同 `previous_response_id`，Interactions 使用 `previous_interaction_id`；缺调用方标识或执行器剥离父 ID 时只还原本执行命中的映射。
- 进程缓存最多 1024 个父响应映射、保留 30 分钟；在途状态最多 4096 个请求，闲置 30 分钟回收，达到容量时新请求原样通过（不再 503），已有请求继续恢复。单个双工连接最多 128 个待关联/未结束轮次，一轮工具参数字节合计上限 8 MiB（跨轮共享）。
- 改写正文时清除 `Content-Length`、`Content-MD5`、`ETag`；可恢复文本流在头初始化阶段清理。独立 `[DONE]` 块优先释放已暂存还原帧并补齐行结束符。

## 验证

- `interceptor_test.go`、`protocol_test.go`、`payload`/`response` 相关测试、`sse_regression_test.go`、`fuzz_test.go` 覆盖协议遍历、自动跳过、流式分帧、WebSocket 归属和上限降级。
- 修改协议字段、缓冲上限、跳过条件或恢复规则时同步本文、[README.md](../../README.md) 对应章节和回归/模糊测试。
