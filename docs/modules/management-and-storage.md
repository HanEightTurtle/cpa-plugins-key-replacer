# 管理面、统计与热配置

## 职责

本模块负责插件管理接口与内嵌页面、映射目录提交、模拟预览、命中统计及统计存储，以及配置热更新/进程关闭时的行为。映射文件格式、合并和风险提示见 [规则与映射](rules-and-mappings.md)。

## 管理页面与接口

- 页面：`/v0/resource/plugins/keyword-replacer/settings`，在 CPAMP 插件菜单 iframe 中加载；同源登录时读取 CPAMP v1.14.11 的 `cli-proxy-auth` v2 信息发送同源 Management API `Authorization: Bearer`，Manager Server 模式下由管理代理转发，登录失效可回 CPAMP 重登。
- CPA v8.1.25 起公告内置 `/v0/management` 将于 2027-01-01 UTC 下线，但插件自定义管理接口与资源路径不受影响；v8.1.31 上地址不变。插件自有接口也支持 `X-Management-Key`。
- 管理接口（前缀 `/v0/management/keyword-replacer`）：
  - `GET /mapping-files?view=list`：目录、排序文件和 `revision`；默认返回只读合并映射、warnings；`?file=` 返回选中文件和大小，超 4 MiB 标 `editable:false` 且不检查该文件风险但仍可重命名/删除/排序。
  - `POST /mapping-files`：按 `action`（create/update/rename/delete/reorder/reload）和 `revision` 提交；成功后返回新目录状态和风险字段；修订号过期 409 `config_changed`，同名 409 `file_exists`，草稿预览用 `file`+`revision`+`content` 临时合并。
  - `GET /stats`（可选 `?view=details`、`file`、`page`）：进程指标、目录累计计数、存储状态；明细按文件分页每页 100 条，原词超过 512 字节只显示首尾预览。
  - `POST /stats/reset`：需 `{"confirm":true}`，清零进程计数、最近命中和当前目录累计；不删除映射、不影响在途还原。
  - `GET/POST /preview`：`mode` 为 `text`/`tool`/`stream`（流式需正整数 `chunk_size`），返回 `masked`/`restored`/`equal`/`count`/`hits`；只运行字面量映射和本轮回显还原，不执行 strip/inject、不保存样例、不计入统计；输入上限 64 KiB、最多 4096 分块、正反向累计 256 KiB、最多 100 条命中。
  - `POST /recommend`：见 [规则与映射](rules-and-mappings.md#风险提示与推荐值)。
- 页面提交立即生效；手动改盘后“刷新文件”检查磁盘与进程差异，再“应用磁盘映射”或让宿主重载。加载校验失败保留原配置。

## 统计口径与存储

- 进程口径：`mask_operations` 为实际命中字面量映射的新请求或双工新轮次（同正文钩子重放只计一次）；`unmask_operations` 为完成的非流式响应数或流式分块数；`active_requests` 为当前保留状态的请求数；`mapping_count` 为当前进程已加载映射数。前两项重启归零，不能据此计算还原率。
- 累计口径：`total_mask_operations`、`total_unmask_operations`、`hits` 按映射目录累计；`hits` 按字面量每次实际替换计数，同轮重复词逐次计数。词条以文件名+原词标识，改名后单独累计，移除不扣减历史总量；最多保留 20 万个词条标识，达到上限新增仍计入总量并提示。超过 128 个不同模型名后新模型归入 `(other)`；最近 50 个命中轮次只在内存，保留时间、模型、协议、命中数和字段类别。
- 诊断按可观察事件计数：无法解析载荷、容量不足、工具/SSE 缓存超限、分块序号中断、轮次不明确、已发送前缀导致无法还原的增量。模型未回显替换值时无法判断还原失败。
- 累计文件 `config_path/.keyword-replacer.stats` 约首次变化 30 秒后和正常关闭时写入；异常退出可能丢失未保存增量。记录只含模型名、协议、字段与诊断汇总、词条键（文件名+原词 SHA-256），不含词表明文、请求/响应正文或最近命中列表；摘要不提供加密保护。
- 多进程通过目录锁合并增量，其他进程变化在下次写入时同步；清零更新统计代次，未同步旧代次增量丢弃；统计文件不可读或写失败时面板提示并继续内存计数，不阻断请求。

## 热配置与版本流程

- CPA 通用插件配置 API 保存后异步触发 `plugin.reconfigure`，无需重启；`/v0/management/plugins/keyword-replacer/config` 与 v8.1.25+ 的 `/v8/management/config/plugins/configs/keyword-replacer`（GET/PUT/PATCH/DELETE）可改插件配置；v8 PATCH 递归合并对象、整体替换列表和标量，显式 `null` 保留，删除叶字段用 DELETE。v8.1.29 起提供 `/v8/management/plugin-routes/keyword-replacer/<subpath>` 原子调用（需 `X-CPA-Plugin-Generation`，可选 `X-CPA-Plugin-SHA256`），v8.1.31 上保持可用。
- 插件保持启用时配置更新只影响后续新请求；在途请求使用旧快照。`DELETE` 只删配置不删动态库文件，删除后默认禁用；`PUT` 完整替换时保持启用以保留在途保证。
- `VERSION` 是插件版本唯一来源；`make package` 生成 zip 与 `.sha256`，CI 按标签校验并发布 Release/checksums.txt；`registry.json` 供 CPA 商店读取。

## 验证

- `management_test.go`、`preview_test.go`、`recommend_test.go`、`statistics_test.go`、`protocol_test.go` 覆盖接口校验、修订冲突、模拟、推荐、统计合并与清零。
- `web/index.test.cjs` 与 `node --test` 覆盖管理页交互；修改接口字段或统计口径时同步本文、[README.md](../../README.md) 与对应测试。
