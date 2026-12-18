# 规则与映射

## 职责

本模块维护 `rules`（strip/inject）和 `config_path` 目录中的字面量映射：解析、校验、合并、优先级、风险提示、推荐值以及目录级容量限制。请求字段如何被遍历和改写见 [改写与恢复](rewrite-and-recovery.md)。

## 规则语义

- `rules` 是完整列表，不提供时为空；不保留隐式内置规则。规则字段包括 `id`、`type`（`strip`/`inject`）、`enabled`、`scope.models`（`*`/`?` 通配，匹配请求模型和规范化模型）、`scope.protocols`（省略匹配所有适用协议）。
- `strip`：`pattern` 为 Go RE2 正则，匹配替换为空；`target` 为 `all`、`system`、`user`、`assistant`。无效正则在注册/重配置时拒绝。
- `inject`：`text` 注入文本，`target` 为 `system`/`last-user`，`position` 为 `prepend`/`append`，`separator` 默认两个换行，可为空串。目标文本已包含完整注入文本时不重复插入。
- 协议名：`openai-chat`（宿主原始值 `openai`）、`openai-responses`（`openai-response`）、`claude`、`gemini`、`interactions`、`openai-decisions`。规则重复 ID 会拒绝配置。
- 执行顺序固定：所有匹配 `strip` → 所有匹配 `inject` → 目录字面量映射。

## 映射目录

- 默认路径 `/CLIProxyAPI/data/keyword-replacer`，可由 `config_path` 指定；首次注册目录不存在时加载零条映射，管理新增文件时建立目录；目录缺失或切到缺失路径时保留上一次配置，切到现有空目录才清空生效映射。
- 只加载第一层普通 `.json` 文件；按 `.order` 中的文件名顺序优先，未列名文件按文件名排在后面。同文件内原词必须唯一；多文件重复原词取优先级最高文件的值。
- 合并后不同原词指向同一替换值时，给值加“大写文件名（去 `.json`、非字母数字替换 `_`）加下划线”的前缀；消毒后前缀冲突时附加文件名短哈希；加前缀仍重复则报错并列出冲突文件。合并视图显示最终值，文件保存原始词对。
- 容量上限：第一层最多 64 个 `.json` 文件、合计 32 MiB、合并最多 200000 条映射。超出拒绝加载并返回 `config_unavailable`；合并视图超过 4 MiB 不返回正文（`truncated: true`），单文件超过 4 MiB 仍可重命名/排序/删除但不能在面板编辑。
- 目录锁等待 1 秒，超时返回 409 `mapping_busy`；文件系统不支持 `flock` 时降级为无跨进程锁继续工作。`.order.pending` 无法解析时改名为 `.rejected*` 并按磁盘现状加载；暂存目录持有的文件先抢救为 `recovered-N.json`；一小时后无引用的 txn 目录和 tmp 文件被清理。

## 风险提示与推荐值

- 风险提示分 `request_risks`（还原值可能进入工具参数）和 `upstream_risks`（模型可见替换值可能被解释或截断）；类别为 `shell`、`quoting`、`control`、`unicode`。只提示不阻塞保存，最多返回 100 条并给出总数与截断标志。
- 推荐值生成仅支持 ASCII、等长、字母同类换字母保留大小写、数字换数字、其他字符原位且所有可替换位置都变化；相同输入和 `nonce` 结果稳定。批量最多 500 条、单条最多 4096 字节；整文件生成先预览再替换，不可用/冲突项跳过。
- 冲突处理：右侧重复或批次内重复为硬冲突不可添加；右侧等于另一个左侧仅提示；左侧已存在提示覆盖或实际生效文件。

## 验证

- `rules_test.go`、`warnings_test.go`、`recommend_test.go`、`mapping_directory_test.go`、`management_test.go` 覆盖规则解析、目录合并/优先级、锁与事务恢复、风险提示和推荐值。
- 修改上限、优先级或冲突规则时同步本文、[README.md](../../README.md) 的对应章节和测试。
