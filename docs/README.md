# 项目文档

`docs/` 记录当前已落地的项目状态和跨环境复用的知识，不包含本机路径、部署账号、临时调查或历史发布说明。先按层级判断内容归属；同一约束只在能决定它的最高层写一次，低层文档用链接引用。

| 层级 | 文档 | 记录内容 | 不重复记录 |
| --- | --- | --- | --- |
| 项目级 | [project.md](project.md) | 项目定位、当前版本与兼容基线、范围与非目标、安全数据边界、仓库/文档约定、流程与问题复核 | 模块参数细节、函数级实现 |
| 架构级 | [architecture.md](architecture.md) | 插件与 CPA 的边界、请求改写与响应恢复链路、映射快照与配置归属、管理接口与页面 | 单个规则字段、源码行级流程 |
| 模块级 | [modules/rules-and-mappings.md](modules/rules-and-mappings.md) · [modules/rewrite-and-recovery.md](modules/rewrite-and-recovery.md) · [modules/management-and-storage.md](modules/management-and-storage.md) | 规则与映射、请求改写与流式恢复、管理与统计存储各自的职责、接口、失败语义和验证方式 | 上层已声明的约束 |
| 代码级 | [code/implementation.md](code/implementation.md) | 源码地图、并发与状态不变量、边界分支、测试触点 | 上层约束的复述 |

本机部署路径、容器挂载和跨项目维护放在本地忽略的 `AGENTS.md` 与 `.local/`；会话临时脚本与文档放在忽略的 `temp/<会话 ID 或标题>/`。正式结论落地后再更新对应层级文档。

## 主题索引

| 主题 | 入口 |
| --- | --- |
| 项目范围、版本基线、文档约定 | [project.md](project.md) |
| 通用流程、特殊场景、问题桶与两问 | [流程与问题复核](project.md#流程与问题复核) |
| 插件与 CPA 边界、改写与恢复流程、管理面 | [architecture.md](architecture.md) |
| strip/inject 规则、映射目录、合并与优先级、风险提示 | [modules/rules-and-mappings.md](modules/rules-and-mappings.md) |
| 请求字段处理、自动跳过、响应恢复、流式与 WebSocket | [modules/rewrite-and-recovery.md](modules/rewrite-and-recovery.md) |
| 管理 API/页面、统计存储、热配置与进程限制 | [modules/management-and-storage.md](modules/management-and-storage.md) |
| 源码地图、不变量、回归与压测入口 | [code/implementation.md](code/implementation.md) |
| 构建、安装、默认配置与完整字段说明 | [README.md](../README.md) |

## 文档核对

- 修改兼容基线、ABI/schema 或 SDK 门槛时，同步 [project.md](project.md#当前状态与兼容基线)、[architecture.md](architecture.md) 与回归测试。
- 修改规则、映射优先级、协议字段或自动跳过时，同步 [modules/rules-and-mappings.md](modules/rules-and-mappings.md)、[modules/rewrite-and-recovery.md](modules/rewrite-and-recovery.md) 与对应测试。
- 修改恢复上限、WebSocket 归属、统计或管理接口时，同步剩余模块文档与 `interceptor_test.go`、`sse_regression_test.go`、`management_test.go`。
- 配置字段、默认值和用户操作说明以 [README.md](../README.md) 为准；本目录只记录归属和跨模块约束。
