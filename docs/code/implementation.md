# 代码级实现与不变量

## 源码地图

| 文件 | 作用 |
| --- | --- |
| `main.go` | C ABI 导出、生命周期分发、schema 协商、版本/元数据、钩子注册与 `plugin.reconfigure` |
| `requests.go`、`history.go` | 请求状态索引、`RequestID`/调用方范围、父响应缓存、闲置与容量回收 |
| `rules.go`、`mappings.go`、`mapping_snapshot.go`、`mapping_commit.go`、`mapping_lock*.go`、`mapping_move*.go` | 规则解析、目录读取/合并/快照、目录锁与平台兼容、事务式文件提交与恢复 |
| `payload.go`、`gemini_stream.go`、`arguments.go` | 各协议字段遍历、Gemini 增量和工具参数通道 |
| `response.go`、`sse.go`、`sse_delivery.go`、`sse_snapshot.go`、`websocket.go` | 响应恢复、SSE 分帧/暂存、WebSocket 轮次归属与父响应继承 |
| `management.go`、`preview.go`、`recommend.go`、`warnings.go`、`statistics.go`、`statistics_storage.go` | 管理 API/页面、模拟预览、推荐、风险提示、统计与落盘 |
| `tools.go`、`matcher.go` | 辅助匹配与协议工具判定 |
| `cmd/package/`、`web/` | 打包工具与内嵌前端页面 |

## 必须保持的不变量

- 先 strip 后 inject，再执行目录映射；规则使用 RE2，不允许无效正则进入运行时；重复规则 ID 拒绝。
- 工具 JSON 参数只做字面量映射，保留 JSON 键、数字精度、协议工具名、`id`/`type`、调用标识、签名和原生媒体字段；字符串形式的 JSON 命中后允许重排。
- 请求状态、父响应缓存、SSE/参数暂存和统计词条都有上限；达到上限时按模块规则降级为透传/归入 `(other)`，不能无界增长。
- 无法确认轮次归属、无法撤回已发送前缀或超过暂存预算时保留上游原文；不能为了恢复而猜测另一轮映射。
- 在途与恢复状态只来自请求进入时的配置快照；`request.complete` 释放状态；重复加载同一配置保留父响应继承，实际切换配置开启新范围。
- 改写正文后的请求移除 `Content-Length`、`Content-MD5`、`ETag`；流式恢复在头初始化阶段处理；独立 `[DONE]` 补齐行结束符。
- 统计文件不写词表明文/请求/响应/最近命中列表；清零代次必须能丢弃未同步的旧增量。
- 管理写入以修订号和目录锁为准；不覆盖外部竞争文件，恢复重命名需校验暂存文件身份；不支持原生不覆盖移动时保留暂存并报告冲突。

## 测试触点

- 单元/协议：`main_test.go`、`interceptor_test.go`、`protocol_test.go`、`rules_test.go`、`preview_test.go`、`recommend_test.go`、`warnings_test.go`、`statistics_test.go`、`management_test.go`、`mapping_directory_test.go`、`sse_regression_test.go`、`fuzz_test.go`。
- ABI/打包：`native_abi_test.go`、`cmd/package/main_test.go`、`make test-abi`、`make package`。
- 前端：`web/index.test.cjs`。
- 改动涉及 CPA 宿主契约时使用官方 v8.1.31（及需要时的最低基线 v8.1.20）验证 schema 12/13/15/16 与请求体省略能力。
