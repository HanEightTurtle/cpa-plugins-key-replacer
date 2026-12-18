# CLIProxyAPI Keyword Replacer Plugin

这是一个面向 CLIProxyAPI v8.1.20 起的动态库插件，并在 v8.1.31 上使用 schema 13 起提供的请求体省略能力。

1. 使用 Go `regexp`（RE2）从协议文本字段中剥离匹配内容。
2. 按模型通配符和入站协议向 system 或最后一条 user 内容注入文本。
3. 按 JSON 映射替换请求中的正文、工具参数和工具结果，并在响应中反向恢复本轮命中的关键词。
4. 在 CPA Manager Plus 的管理菜单中管理映射、模拟替换和回显还原、核对配置是否生效，并查看命中统计和异常记录。

每个执行使用进入时的配置快照。插件用正文摘要识别 HTTP 钩子重放，通过响应和工具调用的标识关联 Codex 双工 WebSocket 的轮次。`request.complete` 释放在途状态。

## 文档

项目现状、架构、模块和代码约束见 [docs/README.md](docs/README.md)；流程划分、问题桶与两问约定见 [docs/project.md](docs/project.md#流程与问题复核)。本机部署路径、容器挂载和跨项目维护保存在本地忽略的 `AGENTS.md` 与 `.local/`，临时脚本和草稿放在忽略的 `temp/<会话 ID 或标题>/`。

## 要求

- 兼容启用动态库插件的 [CLIProxyAPI v8.1.20](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.20) 及更高版本，[v8.1.31](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.31) 是本版本的构建和验证基线
- 管理页仅支持 [CPA Manager Plus v1.14.11](https://github.com/cpamp-hq/cpamp/releases/tag/v1.14.11)，需与插件 iframe 同源。
- Go 1.26.10+
- 可用的 C 编译器（Go `c-shared` 构建模式需要 CGO）
- 动态库的 OS、架构及系统 C 库须与 CPA 运行环境兼容。此次 Linux 工具链构建的插件使用最高 `GLIBC_2.34` 符号版本，需要 glibc 2.34 或更高。CPA 自身 Linux release 的 glibc 基线为 2.17。插件的 glibc 依赖由插件构建环境决定，项目未承诺分发兼容 glibc 2.17 的插件。

插件 v0.8.2 使用 C ABI 1，注册时按宿主 RPC schema 自适应：v8.1.20 使用 schema 12，v8.1.21 至 v8.1.28 使用 schema 13，v8.1.29 使用 schema 15，v8.1.30 至 v8.1.31 使用 schema 16，最低要求 schema 12；宿主声明更高 schema 时，注册仍只返回当前编译进插件的最高 schema 16。构建依赖 CPA v8.1.31 SDK 和 `github.com/MoeForge/moego v0.1.0-alpha.6`。前置钩子根据宿主的 `SourceFormat` 处理请求，后置鉴权钩子声明 `request_interceptor_omit_body_after`；在 schema 13 及以上宿主上，响应和流式头初始化钩子还会分别按各自的 SDK 门槛声明 `response_interceptor_omit_request_bodies` 与 `stream_chunk_omit_request_bodies_on_header_init`。这些钩子只使用响应正文和缓存的轮次状态，不依赖原始或改写后的请求体，因此 v8.1.21 及更高版本宿主无需为本插件的这两个钩子复制和传输这些请求体字段。schema 14 至 16 新增的会话绑定建议、结果通知与重启恢复能力本插件未声明，现有钩子行为不变。非流式响应只处理 `Kind=execution`。

## 构建与测试

```bash
make test
node --test web/index.test.cjs
make build
make test-abi
make package
```

`make test` 默认运行 Go 竞态检测。测试工具链不支持 `-race` 时可运行 `make test TEST_FLAGS=`。`make test-web` 运行管理页的 node 测试（未安装 node 时跳过），`make test-all` 依次运行两者。`go test` 还会执行 `fuzz_test.go` 里的种子用例，需要长时间压测时用 `go test -fuzz=FuzzSplitDeliveryStable -fuzztime=30s .`。

构建产物：

- Linux：`bin/keyword-replacer.so`
- macOS：`bin/keyword-replacer.dylib`
- Windows：`bin/keyword-replacer.dll`

### 动态库测试与分发

`make test-abi` 在临时目录构建共享库，编译独立 C 宿主并通过系统加载器调用插件。它验证 ABI 1、schema 12/13/15/16 协商、内嵌管理页、请求替换、响应还原、释放缓冲区和关闭流程。普通 Go 测试也包含这个用例，`go test -short` 可跳过动态加载。

`make package` 在 `bin/dist/` 生成 `keyword-replacer_<版本>_<系统>_<架构>.zip` 和对应的 `.sha256`。ZIP 根目录仅包含动态库。插件版本及包名均取自 [VERSION](VERSION)。

[GitHub Actions](.github/workflows/build.yml) 为 Linux 和 macOS 的 amd64、arm64 以及 Windows amd64 运行测试和打包。推送与 `VERSION` 匹配的 `vX.Y.Z` 标签时，所有平台成功且校验通过后才创建 Release，并附上商店需要的 `checksums.txt`。普通分支构建不发布。

仓库可访问且已有相应平台的 Release 后，在 CPA 的 `plugins.store-sources` 追加以下 [registry.json](registry.json) 地址。清单省略固定版本，由宿主读取最新发布。

```yaml
plugins:
  store-sources:
    - "https://raw.githubusercontent.com/HanEightTurtle/cpa-plugins-key-replacer/main/registry.json"
```

### 手动安装

```bash
make install PLUGIN_DIR=/path/to/CLIProxyAPI/plugins
```

安装使用 `sha256sum` 或 `shasum` 校验，请将 `PLUGIN_DIR` 指向插件根目录。产物在 `<GOOS>/<GOARCH>` 子目录内原子替换，例如 `plugins/linux/amd64/keyword-replacer.so`。

## 默认行为与配置

插件默认不带任何规则：除了 `config_path` 目录里的关键词映射，不会增删请求正文的任何内容。此前的两条内置规则已改为可选示例，需要时在 `rules` 中显式声明：

- `remove-sensitive-markers`：从匹配模型的请求正文及工具结果中移除 `<private>...</private>`，模型范围为 `gpt-*`、`claude-*` 和 `gemini-*`。
- `inject-policy`：向五种对话协议的 system 文本末尾追加 `Follow the organization policy.`。

两者都记录在 [`config.example.yaml`](config.example.yaml) 的注释示例中。注意 `rules` 是整段替换：一旦提供，列表里没有的规则就不存在。

完整示例见 [`config.example.yaml`](config.example.yaml)。核心结构如下：

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    keyword-replacer:
      enabled: true
      priority: 100
```

默认从 CPA 容器内的 `/CLIProxyAPI/data/keyword-replacer` 加载映射。首次注册时若目录尚未建立，插件加载零条映射，管理页新增首个文件时建立目录。也可以将 [示例目录](keyword-replacer/) 复制到 CPA 的数据目录，或用 `config_path` 指定容器内的其他目录。

用文件名说明每组映射的用途，例如 `旧客户端兼容.json`、`工具名替换.json`。每个文件的顶层直接写词对。

```json
{
  "testin": "testout"
}
```

插件在注册及每次 `plugin.reconfigure` 时按优先级合并目录第一层的普通 `.json` 文件。多个文件含有同一个原关键词时，采用排在最前的文件中的值。同一文件中的原关键词必须唯一。

合并后，若不同原词指向同一个替换值，插件给这些值加上大写文件名（去掉 `.json`）和下划线。文件名中的非字母/数字字符会替换成 `_`，避免 `$`、空格、引号等进入模型可见值；消毒后的前缀冲突时追加文件名短哈希。例如 `example.json` 中的 `"xyz": "abc"` 与 `other.json` 中的 `"lmn": "abc"` 会分别发给上游 `EXAMPLE_abc` 和 `OTHER_abc`。合并视图显示最终值，文件内保存原始词对。加前缀后仍重复时，配置会报错并列出冲突文件。


### 推荐值生成

管理页默认以只读表格展示映射，支持搜索和每页 100 条分页；点击“编辑”才进入原始 JSON 编辑框。推荐值生成有两种入口：

- 批量生成：左侧输入每行一个需要保护的字符串，点击“生成推荐”后在右侧以 `原词 → 推荐值` 展示，并附两侧风险和冲突；确认“批量添加”后写入当前文件，不逐条勾选。
- 整文件生成：对当前文件的所有原词生成推荐值，先展示预览，确认后替换所有可替换条目；不可用或冲突条目自动跳过。

生成规则：仅支持 ASCII；等长；字母换成同类字母并保留大小写，数字换成数字，其他字符（包括 `-`）原样原位；所有可替换位置都会变化。相同输入和 `nonce` 生成相同结果，“换一批”只增加 `nonce`。单次最多 500 条，单条最多 4096 字节；含中文或其他非 ASCII 字符的条目会报错，整文件生成时跳过。

冲突处理：右侧重复或批次内重复视为硬冲突，不能添加；右侧等于另一个左侧只提示；左侧已存在时提示覆盖或实际生效文件。批量添加和整文件替换在确认后直接写入当前文件，写入前会先做预览。

### 风险提示

管理页在合并视图和选中文件时会检查生效映射或文件内映射，并返回 `warnings`、`warning_count` 和 `warnings_truncated`。每条提示带来源文件名 `file`（合并视图显示实际生效、即优先级最高的文件）、首尾脱敏预览，并区分两侧：

- `request_risks`：还原值（左侧原词）的风险。还原进入 tool 参数后，这些字符可能被下游解释。
- `upstream_risks`：模型可见值（右侧替换值）的风险。模型把它写进未加引号的工具参数时，这些字符可能被解释或截断。

风险分为 `shell`（shell 元字符或空白）、`quoting`（引号或反斜杠）、`control`（控制字符或换行）、`unicode`（组合、格式、不可见字符或非 ASCII 符号）。提示不阻塞保存，也不构成工具安全保证：同一个 token 在不同工具里是否安全取决于模型如何引用和工具如何解析。最多返回 100 条，`warning_count` 是总数，`warnings_truncated` 表示是否省略了后续条目。

管理页提交的修改立即生效。手动改动文件后，点击“刷新文件”检查磁盘与进程的差异，再点击“应用磁盘映射”或通过宿主重新加载插件配置。页面显示插件版本、最后加载时间、磁盘原始条数、被高优先级文件覆盖的条数和进程生效数。文件内容、名称或实际优先级变化时提示待应用。加载校验失败保留原配置，在途请求继续使用进入时的快照。

### 替换效果模拟

在管理页展开“替换效果模拟”，输入普通文本、JSON 工具参数或流式文本。默认使用当前进程的生效映射。编辑文件时可勾选“使用当前文件的未保存草稿”，按当前磁盘目录和文件优先级临时合并。修订号不一致时先刷新文件。模拟只运行字面量映射和本轮命中词的回显还原，不执行剥离、注入或模型请求，不保存样例，也不计入统计。

例如映射 `private → public` 时，`private public` 会发往上游为 `public public`，原样回显将还原为 `private private`。页面标出差异，供检查替换值。工具参数使用实际 JSON 遍历逻辑，跳过 ID、签名及媒体等受保护字段，比较时忽略 JSON 格式差异。流式模拟按 Unicode 码点拆分上游文本，复用正文增量还原逻辑。不同分块位置可能得到不同结果。

输入上限为 64 KiB，最多模拟 4096 个文本分块。正反向累计替换写入预算为 256 KiB，最多显示 100 次命中明细。以上限制仅适用于预览。

### 执行顺序

- 所有匹配的 `strip` 规则先执行，工具结果按 user 文本处理。工具调用参数只做字面量映射。
- 所有匹配的 `inject` 规则随后执行。
- 最后执行 `config_path` 目录中的字面量映射，并记录本次实际命中的映射供响应恢复。

剥离阶段始终先于注入阶段，可以避免新注入的内容被同批剥离规则删除。

### 自定义规则

`rules` 就是全部规则，插件不再另有隐式规则；不提供时该列表为空。通用管理 UI 可编辑 `config_path`。

规则通用字段：

- `id`：可选；用于配置辨识。重复 ID 会导致配置被拒绝。
- `type`：`strip` 或 `inject`。
- `enabled`：可选，默认 `true`。
- `scope.models`：模型通配符数组，支持 `*` 和 `?`；会同时匹配请求模型名和规范化模型名。省略表示所有模型。
- `scope.protocols` 省略时匹配适用该操作的所有协议。

协议名称：

- `openai-chat`（也接受宿主原始值 `openai`）
- `openai-responses`（也接受 `openai-response`）
- `claude`
- `gemini`
- `interactions`
- `openai-decisions`

`strip` 字段：

- `pattern`：Go RE2 正则表达式。匹配内容被替换为空字符串。
- `target`：`all`、`system`、`user` 或 `assistant`；默认 `all`。

Go RE2 保证线性时间匹配，不支持反向引用和前后查找等非 RE2 特性；无效表达式会在 `plugin.register` 或 `plugin.reconfigure` 阶段被拒绝。

`inject` 字段：

- `text`：注入文本。
- `target`：`system`（默认）或 `last-user`。
- `position`：`prepend` 或 `append`，默认 `append`。
- `separator`：已有文本与注入文本之间的分隔符，默认两个换行；显式设置为 `""` 可不加分隔符。

如果目标文本字段已经包含完整的注入文本，该规则不会再次插入。`last-user` 只检查选中的最后一条 user 消息，包含该消息的各个文本 part。

`config_path` 字段：

- 可选字符串，默认 `/CLIProxyAPI/data/keyword-replacer`，可由 CPA Manager Plus 的通用配置编辑器设置。
- 指向 CLIProxyAPI 容器内可读的映射目录，建议使用绝对路径。
- 每份 JSON 的顶层是字符串到字符串的映射对象。

热配置校验失败时，进程继续使用上一次成功加载的配置。已经读取或创建过的当前目录丢失时，即使原先是空目录，热重载也会报错，映射管理接口返回 HTTP 409 `config_unavailable`。恢复目录后，需要重新读取目录修订号。切换到缺失路径会保留上一次配置。切换到现有空目录会清空生效映射。

## 映射目录的限制与自愈

- 目录第一层最多 64 个 `.json` 文件，合计不超过 32 MiB，合并后最多 200000 条映射。超出时插件拒绝加载并在管理接口返回 409 `config_unavailable`，避免在 CPA 进程内把内存吃光。
- 合并视图超过 4 MiB 时不返回正文，响应带 `"truncated": true`；单文件超过 4 MiB 仍可重命名、排序、删除，只是不能在面板里编辑。
- 目录锁等待上限为 1 秒，超时返回 409 `mapping_busy`；文件系统不支持 `flock`（部分 FUSE、SMB、NFS 挂载）时降级为不带跨进程锁继续工作。
- 无法解析的 `.order.pending` 会被改名为 `.order.pending.rejected*` 并继续按磁盘现状加载；仍被暂存目录持有的文件会先抢救为 `recovered-N.json`。一小时后仍无人引用的 `.keyword-replacer-txn-*` 目录和 `.keyword-replacer.tmp-*` 文件会被清理。

## CPA Manager Plus 管理菜单

插件启用后会注册一个 `Keyword Replacer` 菜单，页面地址为：

```text
/v0/resource/plugins/keyword-replacer/settings
```

CPA 自 v8.1.25 起公告：内置 `/v0/management` 接口计划于 2027 年 1 月 1 日 00:00 UTC 下线（[上游说明](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/README_CN.md)），插件自定义的管理接口和插件资源路径不受影响。本插件的管理页和下述接口地址在 v8.1.31 上保持不变。

CPAMP v1.14.11 会在插件菜单中以 iframe 加载页面。登录同源的 CPAMP 时启用“记住密码”，插件页会读取该版本写入的 `cli-proxy-auth` v2 登录信息，向同源 Management API 发送 `Authorization: Bearer`。在 Manager Server 模式下，管理代理负责将通过鉴权的插件请求转发给 CPA。登录失效时可回到 CPAMP 重新登录。

文件清单先显示，可立即从下拉框选择文件。页面同时异步读取默认的只读合并预览，预览包括完整的当前生效映射。合并视图或选中文件的编辑框上方会显示风险提示；提示只用于排查，不阻止保存。选择文件后，晚到的预览会被忽略。已有草稿时，切换文件、新增、重新加载均可选择保存并继续、放弃并继续或取消。保存遇到冲突、超时或网络失败时保留草稿，并暂停后续操作。放弃时，目标操作成功后才替换文本。重命名和调整顺序会保留草稿，删除确认会提示该文件有未保存的修改。

用“调整顺序”上移或下移文件，越靠上优先级越高。文件顺序保存在 `.order` 中。手动添加的未列名文件按文件名排在指定顺序之后。管理页新增文件追加到末尾，重命名保留原位，删除最后一份后写入 `[]`。

多个插件进程共享目录时，注册、热加载、管理读取和提交通过同一把目录锁串行访问。Linux 和 macOS 锁定目录描述符，Windows 使用基于目录标识的命名互斥锁。操作中的 `.order.pending` 记录文件身份、摘要和计划顺序，后续访问会恢复中断的操作。新文件落盘、重命名和发布暂存记录分别使用 Linux `renameat2(RENAME_NOREPLACE)`、macOS `renamex_np(RENAME_EXCL)`、Windows `MoveFileW`。目标被占用时保留竞争文件，原文件还原到原名。恢复重命名时，如果旧名已被外部新文件占用，插件会核对暂存文件身份，在目标名可用时完成原重命名。两个名称都被占用时，插件保留暂存数据并报告冲突。管理写入需要目录写权限和文件系统对原生不覆盖移动的支持。

插件自有管理接口

- `GET /v0/management/keyword-replacer/mapping-files?view=list` 返回目录 `config_path`、按优先级排序的 `files` 和目录 `revision`。默认 GET 返回完整的只读生效映射 `content`，并带 `warnings`、`warning_count`、`warnings_truncated`。用 `?file=<URL 编码的文件名>` 读取选中的文件及其字节数 `size`，响应同样带风险提示。选中超过 4 MiB 的文件时返回 `editable:false`、`content:null` 且不检查该文件的风险，但仍可重命名、删除和排序；合并视图仍会检查这些映射。
- `POST /v0/management/keyword-replacer/mapping-files` 接收 `action` 和 `revision`。`create`、`update`、`rename`、`delete` 用 `file` 指定文件。`create` 可附 `content`，默认创建 `{}`。`update` 需要 `content`，`rename` 需要 `new_name`。`reorder` 用 `order` 提交从高到低的完整文件名列表，可用 `file` 指定响应选中的文件。成功后返回新目录状态，包含同上的风险提示字段。修订号过期返回 HTTP 409 `config_changed`，目标同名返回 HTTP 409 `file_exists`。
- `mapping-files` 的读取响应含 `status`，其中 `active`、`disk`、`in_sync`、`invalid` 和 `loaded_at` 表示已加载数量、磁盘数量、一致性、磁盘合并错误和加载时间。清单请求不解析有变更的文件。将 `{"action":"reload","revision":"当前修订号"}` 提交到同一接口会重新校验并应用磁盘映射，不改写词表。
- `POST /v0/management/keyword-replacer/preview` 接收 `{"text":"private public","mode":"text"}`。`mode` 可选 `text`、`tool` 或 `stream`，流式模式需给出正整数 `chunk_size`。模拟草稿时另传 `file`、`revision` 和 `content`。响应包含 `masked`、`restored`、`equal`、`count` 及 `hits`。文本命中位置使用 UTF-8 字节偏移，工具参数的偏移为 -1。
- `GET /v0/management/keyword-replacer/stats` 读取进程指标、目录累计计数和存储状态。附加 `?view=details` 查看文件、模型、协议、字段分类、最近命中和诊断。再传 `file` 和从 1 开始的 `page` 可读取指定文件的生效词条，每页 100 条。仅此明细查询从当前映射读取原词，超过 512 字节时只显示首尾预览。
- `POST /v0/management/keyword-replacer/stats/reset` 需提交 `{"confirm":true}`。成功后清零本进程计数、最近命中和当前目录的累计统计，不删除映射，不影响在途还原。
- `POST /v0/management/keyword-replacer/recommend` 接收 `{file, overwrite, items:[{value, nonce}]}`，返回推荐替换值、两侧风险和冲突。`items` 最多 500 条，单条 `value` 最多 4096 字节；`overwrite` 用于整文件生成，忽略“原词已存在”和同文件旧替换值冲突。

4 MiB 是单份可编辑正文的字节上限。上传正文超限时返回 HTTP 413。磁盘上的合法大文件仍参与运行时匹配、目录修订和操作前的合并校验。单文件保存与独立排序使用单文件原子替换。

统计口径：

- `mask_operations` 统计实际命中字面量映射的新请求或双工新轮次，同一正文的钩子重放只计一次。
- `unmask_operations`：实际完成反向恢复的非流式响应数或流式响应分块数。
- `active_requests` 统计当前保留重放或恢复状态的请求数。
- `mapping_count`：当前进程已加载的映射数。

前两项保留原有进程口径，重启后归零。`total_mask_operations`、`total_unmask_operations` 和 `hits` 按映射目录累计。`hits` 按字面量每次实际替换计数，同一轮的重复词逐次计数。请求轮数与响应分块数单位不同，不能相除得到还原率。

“命中分析与诊断”按需读取详情。点击文件可查看当前生效词条的次数和最后命中时间。每个词按文件名和原词标识，改名后单独累计。移除词条不扣减历史总量。最多保留 20 万个词条标识，达到上限后新增词仍计入总量并产生容量提示。超过 128 个不同模型名后新模型归入 `(other)`。最近 50 个命中轮次仅存于内存，只保留时间、模型、协议、命中数量和字段类型。

诊断按可观察到的事件计数，包括无法解析的载荷、请求或轮次容量不足、工具或 SSE 缓存超限、分块序号中断、轮次不明确，以及已发送前缀导致无法还原的增量。模型没有回显某个替换值时，插件无法据此判断还原失败。

累计数据在首次变化约 30 秒后和插件正常关闭时写入 `config_path/.keyword-replacer.stats`，异常退出可能丢失尚未保存的增量。记录包含模型名、协议、字段及诊断汇总，词条键为文件名和原词的 SHA-256 摘要，文件不含词表明文、请求正文、响应正文或最近命中列表。摘要不提供加密保护。多进程使用目录锁合并增量，其他进程的变化在下次写入时同步。清零会更新统计代次，尚未同步的旧代次增量会丢弃。统计文件不可读或写入失败时，面板显示提示并继续内存计数，不阻断请求。

## 协议载荷处理

| 入站协议 | 文本和工具字段 |
| --- | --- |
| OpenAI Chat `openai` | 消息正文、refusal 和 reasoning 文本，助手 `tool_calls` 和 `function_call` 参数，`role: tool` / `function` 的结果。 |
| OpenAI Responses `openai-response` | instructions、消息、refusal、reasoning 的可见 summary / content，function / custom / MCP 调用与结果，以及 shell 命令和 stdout / stderr。 |
| Claude `claude` | system 和消息正文，`tool_use.input`、`tool_result.content` 及对应的 MCP 调用。完整 thinking、redacted thinking 和签名增量透传，客户端可原样回传签名块。 |
| Gemini `gemini` | system instruction、parts 文本、`functionCall.args` 和 `functionResponse.response`，同时识别 snake_case 与原生 `partialArgs`。缺失角色优先从有效的函数调用或结果对象推断，其次按上下文交替推断。 |
| Interactions `interactions` | `system_instruction`（原生接口使用字符串）、嵌套输入与输出步骤、`function_call.arguments` 和 `function_result.result`，包括步骤内的参数增量。 |

工具的 JSON 参数和结构化结果按字符串值处理，保留 JSON 键、数值精度、协议工具名、`id` / `type`、调用标识、签名及原生媒体字段。业务 JSON 中同名的 `id` / `type` 值也按标识处理。字符串形式的合法 JSON 对象或数组命中后可能重新排版。Responses 的 `function_call_output.output` 支持协议定义的字符串和内容 part 数组。`/responses/compact` 与普通 Responses 请求共用同一文本管道：映射和规则在压缩摘要生成前生效；宿主返回的压缩胶囊是不透明密文，客户端回放时由宿主展开后再次进入该管道。

`openai-decisions` 处理已知的输入文本及 `questions[].instructions`。显式注入规则可给各问题追加提示或向最后一条用户输入追加文本。选项值、问题名和结构化答案原样交付。`openai-speech` 仅映射请求 `text`。

## 自动跳过

下列请求不执行剥离、注入或字面量替换：

- 请求路径以 `/images/generations` 结尾的图像生成请求。
- 请求路径以 `/images/edits` 结尾的图像编辑请求。
- `metadata.source` 为 `plugin_host_model_callback` 的嵌套主机模型回调请求。

上述判定使用宿主提供的 `request_path` 和 `source` 元数据。`/responses/compact` 不再跳过，按 OpenAI Responses 请求处理。字面量映射在协议 JSON 解码后执行，引号、反斜杠和换行均按实际字符匹配。空白或未知的 `SourceFormat`、音频、视频、图像、通用二进制及 multipart 载荷直接透传。

## 无需重启的热配置

CPA 的通用插件配置 API 会保存配置并异步触发 `plugin.reconfigure`，进程无需重启。下列 `/v0/management/plugins/...` 地址属于 CPA 内置管理 API，受前面 2027-01-01 下线公告影响，但 v8.1.31 仍然可用：

```bash
curl -X PUT \
  http://127.0.0.1:8317/v0/management/plugins/keyword-replacer/config \
  -H "Authorization: Bearer <MANAGEMENT_KEY>" \
  -H "Content-Type: application/json" \
  --data-binary @plugin-config.json
```

也可使用：

- `GET /v0/management/plugins/keyword-replacer/config`：读取当前配置。
- `PATCH /v0/management/plugins/keyword-replacer/config`：浅合并顶层字段。
- `PUT /v0/management/plugins/keyword-replacer/config`：完整替换插件配置。

在 CPA v8.1.25 及以上版本可改用 v8 配置树中的同一段配置：

```bash
curl -X PATCH \
  http://127.0.0.1:8317/v8/management/config/plugins/configs/keyword-replacer \
  -H "Authorization: Bearer <MANAGEMENT_KEY>" \
  -H "Content-Type: application/json" \
  --data-binary '{"config_path":"/CLIProxyAPI/data/keyword-replacer"}'
```

- `GET /v8/management/config/plugins/configs/keyword-replacer`：读取插件配置。
- `PUT`：替换该插件配置对象。
- `PATCH`：递归合并对象，整体替换列表和标量；这与旧接口只合并顶层字段不同，含嵌套对象的配置不要直接照搬旧请求体。v8 PATCH 保留显式 `null`，要删除单个字段请对该字段路径发 `DELETE`。
- `DELETE`：删除整段插件配置。

`DELETE` 只删除配置，不删除动态库文件；删除后插件默认禁用。`PUT` 完整替换时如需保持启用，请保留 `"enabled": true`。下面的在途请求保证仅适用于插件保持启用的配置热更新，不包括禁用或卸载插件。

插件自己的 `/v0/management/keyword-replacer/*` 与 `/v0/resource/plugins/keyword-replacer/settings` 属于公告豁免的插件自定义接口，不需要迁移。

管理接口同时接受 `X-Management-Key: <MANAGEMENT_KEY>`。插件保持启用时，配置更新只影响后续新请求；已在途请求继续使用进入时缓存的转换和响应恢复方案。

CPA v8.1.29 起提供 `GET /v8/management/plugins` 的运行时信息与 `/v8/management/plugin-routes/<id>/<subpath>` 原子调用入口，v8.1.31 上行为不变。后者把 `<id>` 后的 `<subpath>` 映射到插件已注册的 `/v0/management/<subpath>`，需要携带 `X-CPA-Plugin-Generation`（取自 `runtime_generation`），并可附带 `X-CPA-Plugin-SHA256` 校验二进制摘要；对应本插件的地址形如 `/v8/management/plugin-routes/keyword-replacer/keyword-replacer/mapping-files`。本插件原有的 `/v0/management/keyword-replacer/*` 与 `/v0/resource/plugins/keyword-replacer/settings` 继续可用。

示例 `plugin-config.json`：

```json
{
  "enabled": true,
  "priority": 100,
  "config_path": "/CLIProxyAPI/data/keyword-replacer"
}
```

## 响应恢复与流式限制

- 支持非流式 JSON、裸 JSON 流帧及 SSE。SSE 分帧保留控制行、换行格式和事件顺序，支持一个块含多个事件或一个事件横跨多个块。待拼接的 SSE 数据上限为 1 MiB，超限后原样送出，清除文本恢复前缀，并在下个事件边界恢复处理。超限前暂存的参数增量按原顺序交付，受影响的参数槽随后原样透传。
- CPA 的 Scanner 执行器会去掉行尾和空行。插件在确认字段边界后补回换行，并用空行分隔事件。流开头的注释或 `id:` 可能包含形似字段的文本，此时会等待后续字段或实际行尾。独立心跳后收到完整的终止记录时会直接送出。
- JSON 工具参数按调用分开组装。参数闭合后，只累加 delta 的客户端也能得到完整的恢复结果。SSE 暂存相关事件直到参数闭合，原始和改写输出合计最多保留 1 MiB，达到上限时按原顺序释放原始事件。每轮最多跟踪 128 个并行工具字段，未闭合参数合计最多暂存 1 MiB。超限时该调用的后续参数透传，完整结果快照仍可独立恢复。断连或取消会丢弃尚未闭合的暂存数据。
- 普通正文和自由文本自定义工具输入即时交付。对于 `testin → testout`，分块收到 `test`、`out` 时可以还原为 `test`、`in`。对于 `private → public`，已送出的 `pub` 无法撤回，因此 `pub`、`lic` 两个自由文本 delta 会保留上游拼写。完整的 `.done` 或结果快照可以恢复原词。每轮最多跟踪 128 个即时文本字段，每个字段最多保留 4 KiB 的前缀。
- Codex WebSocket 的相同正文可以开启独立新轮次。有明确父响应的续轮可以继承 `response.completed`、`response.done` 或 `response.incomplete` 记录的映射。重叠响应按响应 ID、已绑定的 item ID 或可唯一确定的 `stream_id` 归属。归属不明时保留原文，避免套用另一轮映射。每连接最多保留 128 个父响应。
- 宿主可给同一 WebSocket 的后续轮次分配新 `RequestID`。这类续轮和跨 HTTP 请求的续轮按 `CallerScope`、协议、请求模型、执行模型与配置快照隔离。Responses 需要上游回显相同的 `previous_response_id`，Interactions 使用 `previous_interaction_id`。缺少调用方标识或执行器剥离了 Responses 父 ID 时，只还原该执行本身命中的映射。重复加载同一配置保留继承关系，实际切换配置会开启新的范围。进程缓存最多 1024 个父响应映射，保留 30 分钟。
- 改写正文时清除 `Content-Length`、`Content-MD5` 和 `ETag`。可恢复的文本流在宿主的头初始化回调阶段清理这些头。
- 在途状态最多保留 4096 个请求。新请求进入时定期回收已闲置 30 分钟的记录，持续收到分块会刷新活跃时间。达到容量上限时新请求原样通过（不再返回 HTTP 503），已有请求继续恢复。单个双工连接最多保留 128 个待关联或尚未结束的轮次，一轮的工具参数字节合计上限为 8 MiB（跨轮共享），超限后该调的后续参数透传。
- 请求体无法解析为 JSON 对象时原样放行；缺 `RequestID` 时同样放行，不会因为插件自身的问题让请求失败。
- 独立的 `[DONE]` 块会优先释放已暂存并完成还原的帧，并补齐行结束符，避免别名直接落到客户端。

## 官方参考

- [CLIProxyAPI 插件示例](https://github.com/router-for-me/CLIProxyAPI/tree/v8.1.31/examples/plugin)
- [请求生命周期插件示例](https://github.com/router-for-me/CLIProxyAPI/tree/v8.1.31/examples/plugin/request-lifecycle)
- [插件 ABI 方法定义](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/sdk/pluginabi/types.go)
- [插件 API 类型定义](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/sdk/pluginapi/types.go)
- [官方插件配置 API](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/internal/api/handlers/management/plugins.go)
- [官方协议格式标识](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/sdk/translator/formats.go)
