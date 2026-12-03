# Foldport · 折津

Foldport 是独立的 Go 模型代理。客户端连接一个地址，每个会话可以选择自己的插件组合和存储组。当前的上下文处理入口是 OpenAI Responses，模型响应和 SSE 由 Go 的反向代理直接转发。

## 本机运行

需要 Go 1.23 或更高版本、CGO 和 C 编译器。中文检索使用 ICU 分词。macOS 使用系统的 `libicucore`，其他平台需要 `pkg-config` 能找到 `icu-i18n` 开发包。随仓配置使用本机 Magpie `127.0.0.1:3425`。

```sh
go build -o bin/foldport ./cmd/foldport
./bin/foldport -config foldport.json -state .state -listen 127.0.0.1:18643
```

默认 HTTP Server 是 `net/http`。在支持 netpoll 的 Linux 或 macOS（amd64、arm64）上，启动时加 `-http-server hertz` 即可选用 Hertz。两个入口共用同一个网关、插件路由和上游连接池。切换 HTTP Server 需要重启进程。

OpenAI 兼容客户端的 base URL 是 `http://127.0.0.1:18643/v1`。`GET /_foldport/health` 返回当前配置的 `generation`。修改配置后向 Foldport 进程发送 `SIGHUP`。新配置通过路由注册、能力依赖和静态图校验后接收新请求，正在传输的流继续使用原配置。`SIGTERM` 排空请求并关闭存储。

## Provider 和模型

`providers` 给每个后端分配一个名称并设定 `base_url`。`relay` 保留客户端的路径、模型和认证，使用 `auth: "passthrough"`。`chat` 和 `system_one` 各自声明 `path`，并从 `auth: "none"`、`api_key_env`、`api_key_file` 选一个认证方式。相对密钥文件路径以 `-state` 目录为基准，文件只放 Bearer 密钥。随仓配置从该目录下的 `jev-system-one.key` 读取 Jev 密钥。也可以将它改为 `api_key_env: "FOLDPORT_JEV_API_KEY"`，由 Foldport 服务进程提供环境变量。

Profile 可用 `provider` 覆盖 `default_provider`，该选择同时用于模型列表和流式推理。`models` 为辅助调用声明 `{provider, endpoint, model}`。摘要、裁剪、Planner 的 `model_ref` 指向 `chat`，首见判定和搜索重排的 `model_ref` 指向 `system_one`。具体引用可见随仓 [foldport.json](foldport.json)。Profile 继续选择插件与工作流，任务的超时和预算写在插件配置里。

每代配置共用一个 Provider 注册表。未定义的引用和协议不匹配会拒绝启动或重载。缺少显式凭据时，摘要和裁剪会拒绝装配，Planner 和 Jev 保留各自的静态规划、全文或本地排序回退。变更密钥文件后发送 `SIGHUP`。辅助调用记录 Provider、模型和结果，流式转发记录 Provider、HTTP 状态，以及上下文处理已解析的模型。

旧的顶层 `upstream` 和显式的 Chat Completions `url`、`model`、`api_key_env` 仍可读取。切换命名 Provider 时，用 `default_provider` 替换 `upstream`，将 `proxy.config.upstream` 移到 Profile 的 `provider`。从旧版迁移 Jev 时，先把原密钥放到配置指定的密钥文件或服务环境变量里，再为 `search_rerank` 和用于首见判定的 `jev` 添加 `model_ref`。使用 `tool_output_trim` 的配置须提供 `model_ref` 或完整的旧式模型和连接设置。

## 会话看板

```sh
GOMAXPROCS=1 go run -p 1 ./cmd/foldport-dashboard -state .state -omp-agent "$HOME/.omp/agent"
```

打开 `http://127.0.0.1:18645`。看板只监听本机，独立于代理进程，以只读方式打开归档库。会话列表可按存储组和 OMP 状态筛选，详情显示 Foldport 历史折叠、Bili 迁入压缩块、Jev 原文与引用数。配置 `-omp-agent` 后，标题与项目来自 OMP 索引。看板用 `lsof` 查找 OMP 进程持有的会话所有权锁，也识别旧版 OMP 打开的主会话文件。代理端口有改动时，用 `-health` 指定实际 `/_foldport/health` 地址。压缩块的字节数来自已归档的摘要和原文，逐请求的压缩率和模型上下文占用没有持久化。

看板可为有会话 ID 的请求设置全局默认 Profile，也可给单个会话设置覆盖或恢复跟随全局。优先级依次为会话覆盖、全局覆盖、客户端请求及原有会话绑定。全局选择「由客户端决定」可恢复原来的路由行为。保存后，后续模型请求和工具发现会使用新配置，存储组仍由原有绑定决定。设置保存在代理的 state 目录，重启后仍有效。若要从 `foldport.json` 删除正在使用的 Profile，先在看板中清除相关覆盖。

首次打开时后台读取会话目录。后续刷新即刻返回最近的状态快照，并按需在后台更新；关闭页面后停止发起新的扫描。

OMP 进程扫描临时失败时，看板保留一分钟内最近一次成功的会话状态，并标出原采样时间。没有近期成功的采样时，显示「未观测」。

### 故障工单

有会话 ID 的客户端可从 MCP `tools/list` 发现 `foldport_submit_ticket`。工具接收 `operation`、`summary` 和可选的 `details`，自动绑定当前会话、Profile 和存储组，返回 `ticket_id`。已报工单的错误可直接引用原编号。

Foldport 工具执行失败会在错误正文附上工单编号。会话绑定的 `POST /v1/responses` 返回 HTTP 4xx 或 5xx 时，通过 `X-Foldport-Ticket` 返回编号。自动登记保留诊断信息，不保存请求正文。流式响应已发出 HTTP 成功状态后遇到的故障，可以在后续请求通过工单工具报告。重复的未结工单累计次数，结案后再发生则创建新工单。

归档工单会区分引用缺失、引用类型错误和分页错误。按回执原样传入 `next_offset`，普通归档用 `foldport_retrieve`，折叠块可用 `foldport_expand`。压缩回执会提示跳过已覆盖的候选，过期或当前历史变化时等待新的候选。

在看板的「工单」区查看、筛选和编辑处理状态及备注。本机管理 API 提供 `GET /_foldport/tickets`、`GET /_foldport/tickets/{id}` 和 `PATCH /_foldport/tickets/{id}`。列表可传 `status`、`session` 和 `before`，按返回的 `next_before` 翻页。状态值为 `open`、`in_progress`、`resolved`。

```sh
curl 'http://127.0.0.1:18643/_foldport/tickets?status=open'
curl -X PATCH 'http://127.0.0.1:18643/_foldport/tickets/1' \
  -H 'Content-Type: application/json' \
  -d '{"status":"in_progress","note":"已复核失败会话，定位到无效区间。"}'
```

## 为会话选择能力

`profiles` 的名字由配置决定。随仓的 `relay` 转发请求，`notebook` 归档并按需折叠、搜索和恢复历史，`judged` 为 OMP 启用 Jev 首见判定，`migrated` 组合了 Jev、历史折叠和迁移归档的搜索与回取。`summary` 使用独立模型在后台生成历史摘要。存储组可以独立选择。

```sh
curl -N http://127.0.0.1:18643/v1/responses \
  -H 'Content-Type: application/json' \
  -H 'X-Foldport-Session: notebook-demo' \
  -H 'X-Foldport-Profile: notebook' \
  -H 'X-Foldport-Storage-Group: work' \
  -d '{"model":"auto/gpt-6.2-sol","input":"记住构建代号 Bluebird。","stream":true}'
```

后续请求只需带相同会话 ID。OMP 附带的 `X-Bili-Plugin` 和 `X-Bili-Plugin-Conversation` 也可标识会话。重新指定 `X-Foldport-Profile` 会持久切换组合。新会话的组依次由显式请求头、`default_storage_group`、会话 ID 的 rendezvous hash 选择。首次绑定在 `.state/sessions/` 下原子发布。已绑定会话请求更换组返回 HTTP 409。

## 单会话 SQLite 备份与恢复

本机管理接口 `/_foldport/session-backup` 使用 `X-Foldport-Session` 指定一个准确的会话 ID。`GET` 下载一份可独立打开的 SQLite，包含该会话的原文、折叠、工具回放、OMP 压缩交接和用量统计。`DELETE` 删除当前库里的这些记录，保留会话的组和 profile 绑定。`PUT` 读取备份文件，恢复原会话 ID 和归档引用。清理和导入成功返回 HTTP 204。

```sh
backup=http://127.0.0.1:18643/_foldport/session-backup
session='你的会话 ID'
curl --fail "$backup" -H "X-Foldport-Session: $session" -o session.sqlite

# 备份验证完成且会话已停写后，才执行本地清理。
curl --fail -X DELETE "$backup" -H "X-Foldport-Session: $session"

curl --fail -X PUT "$backup" -H "X-Foldport-Session: $session" \
  -H 'Content-Type: application/vnd.sqlite3' --data-binary @session.sqlite
```

普通会话使用组共享归档。导入默认使用 `exclusive` 策略，归档和后续写入使用 `.state/exclusive/<会话 ID 的 SHA-256>.sqlite` 和独立 WAL。原组仍用于运行配置和统计归属。已有共享归档须先清空才能切到独占。希望导入共享组时，`PUT` 加 `X-Foldport-Storage-Strategy: shared`。导入要求目标存在备份所用的组，新绑定还要求原 profile 可用。有请求在途、ID 或组不匹配，或者目标已有不同数据时返回 HTTP 409。

导出仅作用于指定 ID，子会话各自备份。OMP 对话文件、附件和工单由各自的存储负责。原数据的到期时间会保留。共享库删除后的空间供 SQLite 后续复用。

## 插件与请求 DAG

`internal/pluginrt` 为每个 profile 装配一份独立的服务、算子、子图、工具和协议入口注册表。Go 插件声明 `Plugin{ID, API, Requires, Optional, Provides, Setup}`，在 `Setup(Host, config)` 中按需注册。宿主先装配服务提供方，校验该 profile 的所有引用，再发布整代配置。`OnDispose` 在该代的最后一条请求及 SSE 结束后逆序释放资源。

| 插件 | 贡献的能力 |
|---|---|
| `proxy`、`responses` | `proxy` 直接转发。`responses` 解码 JSON 或 gzip，调用路由绑定的工作流，再向上游转发；支持 `context_tokens` 和 `max_body_bytes`。 |
| `archive` | 分组存储服务 `archive.store` 和 `archive.capture` 算子。`retention: "0s"` 表示永久保留，`promote_live` 可提升当前会话仍有效的旧引用。 |
| `history` | `history.project` 投影可验证的历史块。`author: "model"` 配合回取或展开能力提供 `foldport_submit_summary` 和旧版 `compress`。`token_trigger` 按窗口使用率和可折叠内容触发。 |
| `jev` | `jev.prepare` 给出 `owned` 和 `armed`，`jev.render` 应用已确认的首见决定；具名子图 `jev.first_view` 组合两步。随仓 `migrated` 在两步之间显式插入归档和历史投影。 |
| `compress` | `excerpt.compress` 根据 `defaults` 的 `strategy`、`min_bytes`、`max_bytes` 生成可回取的工具摘录。 |
| `quiet_history` | 可选。历史插件按新增的可折叠内容决定何时提示模型，已完成的静默命令和归档工具回执直接通过。 |
| `tool_output_trim` | 小模型在一次调用中分类并选择工具输出里的保留行区间。默认在 `migrated` 和 `summary` 启用，借助 `jev.prepare` 和 `jev.render` 保存原文、下发和回放带回取引用的摘录。 |
| `search`、`retrieve`、`expand` | `recall.search`、`recall.retrieve`、`history.expand` 提供 DAG 操作及各自的读取接口。搜索与回取一起启用时还提供 `recall.lookup` 子图和 `search_context` 工具。 |
| `projection`、`planner` | `context.facts` 提供当前请求的资源信息，`planner.plan` 在 `allow` 范围内生成和执行阶段，再由 `context.apply` 校验结果、预算并写回请求。 |
| `mcp` | 暴露当前 profile 实际注册的工具。每个工具声明参数和目标算子或子图。OMP 从同一份 `tools/list` 生成原生工具。 |

归档组合将收到的用户及助手文本、字符串工具输出批量写入会话所在组；历史折叠另外保存完整的原始 items。每组有独立的 `.state/groups/<组名>/archive.sqlite`、WAL 和连接池。已有且仍有效的原文重放只查元数据。新写入和保留期提升须等该组提交，不阻塞其他组的写锁。

`migrated` 使用估算的文本 token。常规提示要求自基准增长至少 22,500 token、可折叠历史达到 50,000 token。刚接触已有长历史时，窗口使用率达到 45% 且已有 50,000 token 可折叠即可提示。窗口使用率达到 75% 后按可折叠量提示，下限为 5,000 token 与窗口 1% 中较大的一项。保留用户消息、最近 3 个输入项和约 5,000 token。

模型的请求声明 `foldport_submit_summary` 时，Foldport 为本轮可压缩的区间提供短 `offer_id`。调用参数为 `{"summaries":[{"offer_id":"o_…","summary":"…","topic":"可选"}]}`。结果按提交顺序返回，每项包含 `offer_id` 和对应的归档 `ref` 或错误。失效的 ID 需要等下一轮 offer。只声明旧工具 `compress` 的客户端仍收到带哈希的区间，可继续提交 `{"content":"…"}`。两条入口生成的 `fp_…` 都可回取原文。

每轮最多提供 64 个短 ID，与单次工具提交上限一致。每段标注摘要和可选标题的字节预算，无法容纳最短摘要的片段不会作为结构化候选发出。候选默认自签发起有效 10 分钟，受更短的原文保留期约束。后续无提示请求和新批次可以继续，原文前缀变化或区间被覆盖时仅受影响的候选失效。有效期内重复提交同一摘要会返回原引用。签发和拒绝日志用 `request_id`、`batch_id` 和 `offer_id` 关联，拒绝时记录原因及工单号。网关通过 `X-Foldport-Request-ID` 响应头返回请求 ID。

使用 OMP 扩展时设 `FOLDPORT_PROFILE=summary`，可用 Magpie 的 `group/foldport-summary` 后台生成摘要。默认目标是主模型窗口的一半，可用 `history.config.summarizer.auto_target_tokens` 调整。当投影后的文本超出目标至少 4,096 token，且预计可省至少 4,096 token 时启动。每批最多 4 段，每段默认最多 24 KiB，输出上限为 768 token，每批超时 20 秒。摘要生成失败或估算收益不足时退避 10 分钟。Foldport 保留当前用户轮次，后续请求匹配原范围时才落盘和回放摘要。已提交的折叠可通过 `search_context`、`foldport_retrieve` 或 `foldport_expand` 找回。

Foldport 在实际启动后台摘要的 Responses 响应中发送 `X-Foldport-Summary: started`。交互式 OMP 收到后在底栏显示本轮触发提示，下一轮清除。

两种模式优先使用 OMP 报告的模型窗口。未收到窗口时使用 Responses 的 `context_tokens`，默认为 131,072。token 计量是本地估算，图片和文件的传输载荷不计入文本量。

Dashboard 记录经 Responses 工作流完成的请求。会话详情展示最近请求的转发时间、模型、处理前后的文本 token 估算和发出上下文构成。每轮只归因于最终请求中仍生效的历史摘要和工具结果指针。列表的累计值是开始采样后各轮节省量之和。`prompt-metrics.sqlite` 保存每个存储组和会话的累计值与最新快照，记录包含计数和请求元数据。供应商用量与费用有各自口径。

顶层 `sqlite` 以存储组名为键。`synchronous` 支持 `FULL`（默认）和 `NORMAL`。随仓配置的 `scratch` 使用 `NORMAL`，`work` 使用 `FULL`。在 WAL 模式下，`NORMAL` 保持数据库一致性，但断电或系统崩溃可能回滚最近的已提交事务。可选的 `cache_kib` 按连接设置页缓存，`0` 沿用 SQLite 默认值。两组继续使用现有的保留策略。

用 Go 1.27 或更新版本构建时，Responses 的字段扫描通过 `encoding/json/jsontext` 读取原始字节。Go 1.23 至 1.26 使用原有扫描器。

`quiet_history` 默认关闭。只想减少 `compress` 提示时，在目标 profile 的 `plugins` 中加入 `{"use":"quiet_history"}`。模型模式继续回放已提交的摘要；相同请求重试、成功的压缩回执和取回原文的操作不会单独发起新一批摘要。明确的零退出状态、通过汇总等状态回执可静默处理。带有警告、业务内容或无法判定的命令结果按有效内容处理。

`tool_output_trim` 取代旧的 `build_logs`。它对首次发给模型、能确认归属且可回取的长工具结果做一次批量分类和裁剪。随仓通过 `model_ref: "summary"` 连接 Magpie 的 `group/foldport-summary`，关闭思考，默认超时 4 秒，可配置 `timeout_ms`。单次最多提交 4 份、合计 24 KiB 的输出，每份须超过 512 字节且至少有 15 个换行符。模型只为构建、测试或运行日志返回保留行区间。Foldport 原样保留所选行、首尾和每条可识别的不同诊断，标明省略行，并附 `foldport_retrieve` 引用。原文或决策不可用、输出类型不明、裁剪收益不足时发全文。已发过全文的调用保持全文。成功裁剪的区间随首见记录保存，回放时直接重建摘录。

Jev 也会核对 BrowserOS Neo `run` 回执的 `return:` 和结构化 `value`。两份一致且附上回取引用后仍能缩短文本时，省去重复的 `return:`。保留完整的结构化结果、操作句柄和日志，原回执可用 `foldport_retrieve` 读取。错误、截断或无法确认重复的回执发全文。这个规则也识别通过 `bash` 或 `eval` 调用的 BrowserOS Neo 回执。

`routes` 把 ServeMux 路径绑定到 `endpoint` 和可选的 `workflow`。`workflows` 及插件贡献的具名子图共享算子命名空间。每个节点通过 `op` 选择一个算子或子图，`needs` 既确定顺序，也把指定节点的结果传给它。图的 `output` 选择返回给父节点的结果。子图根节点接收调用方传入的依赖结果和参数，运行时参数覆盖根节点默认参数。`when` 可读取依赖节点输出中的布尔字段。被跳过的节点返回 `null`。并行操作可以读取同一份请求，修改请求的节点须与其他读写节点显式排序。

下面的工作流可以绑定到 `responses` 入口。相同的 `recall.lookup` 子图也可以在其他图中复用。

```json
{
  "nodes": [
    {"id":"save","op":"archive.capture"},
    {"id":"recall","op":"recall.lookup","needs":["save"],"args":{"query":"Bluebird"}},
    {"id":"cut","op":"excerpt.compress","needs":["save"]},
    {"id":"apply","op":"context.apply","needs":["recall","cut"]}
  ],
  "output":"apply"
}
```

规划插件的 `allow` 指定可选算子和子图，`model` 设置 `model_ref` 及 `max_stages`、`max_nodes`、`timeout_ms`。子图按内部叶子节点计入预算。`fallback` 只使用同一份允许列表。`X-Foldport-Plan` 表示 `model`、`model-partial`、`graph` 或 `fallback`。

### 独立进程插件

随仓的 [重排插件](examples/rerank/plugin.json) 是独立的 Python 可执行程序。将 `"extensions": ["examples/rerank/plugin.json"]` 加到配置顶层，再仅为需要的 profile 增加 `{"use":"rerank"}`。清单路径相对于配置文件。重载后，该 profile 的 MCP 和 OMP 会发现 `rerank_records`。增加 `"POST /rank": {"endpoint":"rerank.http"}` 即可开放相同算子的 HTTP 入口。已绑定会话可以直接提交 `{"hits":[{"ref":"a","snippet":"ok"},{"ref":"b","snippet":"timeout"}],"prefer":"timeout"}`，响应中的引用按 `b`、`a` 排序。

在图里，把 `rerank.prefer` 放在 `recall.search` 和 `recall.retrieve` 之间，`args.prefer` 可以指定优先匹配的关键词。它把指定依赖中的搜索命中排成 `{"refs":[...]}`；回取算子按当前会话和存储组重新读取原文。

同一插件可以为不同 profile 设置不同的 `config`。示例中的 `{"use":"rerank","config":{"prefer":"timeout"}}` 设置默认优先词，单次调用可以覆盖它。清单的 `configSchema` 和工具的 `inputSchema` 支持嵌入式 JSON Schema，配置在插件启动前校验，工具参数在调用前校验。

插件进程通过标准输入输出交换按行分隔的 JSON-RPC 2.0 消息。`initialize` 核对 `api` 和 `id`，`activate` 接收 profile 配置，`invoke` 传递 `kernel`、`args`、`inputs` 和请求作用域。`$/cancelRequest` 携带待取消的请求 ID；`dispose` 释放该代插件实例。标准输出专用于协议，日志写入标准错误。`profile.start`、`profile.stop`、`request.start` 和 `request.end` 可用于生命周期观察。

### 搜索证据重排

随仓的 `migrated`、`summary` 和 `notebook` Profile 默认加载 `search_rerank`。自定义 Profile 可在 `plugins` 中搭配 `search` 和 `{"use":"search_rerank","config":{"model_ref":"jev"}}`。OMP 继续调用 `foldport_search` 和 `search_context`，工作流 `recall.search` 及 `archive.search` HTTP 路由也使用该 Profile 的配置。

重排走 `model_ref` 指定的 System One 连接。每次最多把 12 个当前会话的候选片段交给 Jev 做一次证据评分。单个 ASCII 词、标识符和无空格路径直接走本地检索，评分超时或响应无效时返回本地顺序。超时上限为 1.2 秒，网关日志 `foldport search rerank` 记录 Provider、模型、结果、候选数和耗时。

### 迁移已有配置

新版保留会话绑定和分组 SQLite 数据。旧配置里插件内嵌的 `route` 或 `routes` 移到 `profiles.<名称>.routes`；`dag.graph` 改为具名工作流或规划器的 `fallback`，并在模型入口显式绑定 `workflow`。使用当前随仓配置中的 `migrated` 和 `notebook` 可分别对照 Jev 首见路径与模型规划路径。启动时会拒绝缺失依赖、重名能力、循环子图、未排序的请求读写以及引用已移除算子的配置。

## 查询已归档的原文

```sh
curl -G http://127.0.0.1:18643/archive/search \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode 'q=Bluebird'
curl -G http://127.0.0.1:18643/archive/get \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode "ref=$REF"
```

`REF` 取自搜索命中的 `ref` 字段。读取需要同一会话和原存储组；它们用于定位数据，不是公网鉴权。HTTP 查询返回原文，DAG `retrieve` 把摘录作为历史资料交给模型，DAG `expand` 才会把整个块放回原位。

## 从 Bili 迁入一场 OMP 对话

导入器按 OMP 的真实会话 ID 读取 Bili unified SQLite 的一致快照，将该会话写入 Foldport 已绑定的存储组。下面的命令使用正在运行的 Foldport 和它的实际 `-state` 目录。`PI_SESSION_ID` 取自要迁移的 OMP 会话。

```sh
curl --fail -sS http://127.0.0.1:18643/mcp \
  -H 'Content-Type: application/json' \
  -H "X-Foldport-Session: $PI_SESSION_ID" \
  -H 'X-Foldport-Profile: migrated' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
go run ./cmd/foldport-import-bili \
  --source "$HOME/.local/share/billion-context/sessions/index.db" \
  --state .state --conversation "$PI_SESSION_ID"
```

`mNNNNN` 保留可验证的原引用，`bN` 返回块摘要，`bN:full` 返回可恢复的完整文本。`bili:message:<seq>` 保存各代消息记录。`foldport_search` 按关键词查归档，`foldport_retrieve` 按引用分页。图片的可用原始字节以 base64 保存。源库缺失的原件和无法解析的引用计入输出统计。使用 egress ledger 作为权威记录的会话需要相应的读取器，当前命令会拒绝导入可能过期的投影。

一次导入在目标库中以单个事务提交。Bili 仍在使用时可以重跑，补入新引用或更新同一导入器拥有的旧引用。目标引用发生本地修改或撞名时，本次导入回滚。归档迁入后，在原 OMP 会话选择 Foldport provider 才会切换后续模型请求。`clients/omp/foldport.mjs` 也导出 `registerFoldport(pi, {profile, modelId, baseUrl})`，可在已有 OMP 进程的会话级扩展中注册相同的上游模型。

独立二进制版 OMP 从扩展入口解析宿主 SDK。自定义入口如果导入了 `clients/omp/foldport.mjs`，先运行 `bun build ./entry.mjs --target bun --format esm --external '@oh-my-pi/pi-ai' --external '@oh-my-pi/pi-catalog/build' --outfile ./foldport-session.mjs`，再让 OMP 加载生成的文件。适配器在对话中切换模型时也会按当前配置启用归档工具。

## 用 OMP 启用 Jev 判定

从本仓启动 Foldport 后，显式加载 OMP 扩展。它默认连接 `http://127.0.0.1:18643/v1` 并选择 `judged`。扩展从 MCP 发现可用工具。选 `FOLDPORT_PROFILE=migrated` 可让当前模型调用 `compress` 和 `search_context`；如果同名工具已由其他扩展注册，Foldport 使用 `foldport_compress` 和 `foldport_search_context`。 [OMP 扩展](clients/omp/foldport.mjs)

OMP 会把同一会话最近一次成功发现的工具目录缓存 30 秒。目录刷新超时或本地 Foldport 拒绝连接时，沿用此前发现的工具，至少间隔 5 秒后可在后续轮次重试。新会话独立发现自己的工具。

OMP compact 成功后，扩展取当前分支最近一次成功主请求实际发出的 Foldport 历史摘要。它按原文引用去重，保留最多 4 条近期摘要摘录，每条最多 384 个 UTF-8 字节。交接小结随 `CompactionEntry.id` 写入 OMP 会话日志，恢复会话后也会在该条 OMP 摘要之后发给模型。再次 compact 时优先选近期摘要，并从上一份交接补齐剩余位置。切换分支和清空上下文时，以当前分支的压缩记录为准。模型可用 `foldport_expand` 按引用读取仍在保留期内的原文。

```sh
BILI_JEV_CCR=1 omp --no-extensions -e ./clients/omp/foldport.mjs \
  --model foldport/auto/gpt-6.2-sol
```

`BILI_JEV_CCR=1` 设在 **OMP 进程**，用于开启原生首见处理。`judged` 的 `jev` 插件从 `model_ref` 取得判定模型和连接。`migrated` 和 `summary` 通过 `tool_output_trim` 处理首见结果，也能独立调用 Jev 重排搜索结果。

Jev 决定的是**这次要不要把工具全文交给主模型**，不是模型的 `reasoning_effort`。原生回取工具可用、请求属于同一 OMP 会话、调用与结果完整配对时，才判断末尾首次出现的大输出。每批最多 12 个。只有 `store` 且置信度在 `[0.8, 1]`、原文可读回、判定已落盘，才发引用。超时（1.2 秒）、低置信度、未启用、归档失败都保留全文。已经按全文发过的调用不会在重放时突然变成引用；已保存的引用可跨重启复用。`previous_response_id` 等增量请求不据残缺历史做首见判定。

`FOLDPORT_BASE_URL` 可改为其他回环地址，`FOLDPORT_PROFILE` 可选另一个挂载 Responses、Jev 和 MCP 回取的组合。判断和回取都使用真实的 OMP 会话 ID，不使用共享的 prompt-cache key 或 `--provider-session-id`。原样转发的 `relay` 不是这个扩展的目标。

设置 `FOLDPORT_CLIENT_CONFIG` 可让扩展加载显式客户端配置。`models_file` 指向 OMP 模型目录 JSON，可使用相对于配置文件的路径。会话启动时，`model_routes.providers` 列出的来源会自动切到 Foldport 目录中的同名模型。`model_routes.aliases` 可为这些来源及已经选用 Foldport 的会话指定替代模型。别名目标须在目录中。

```json
{
  "base_url": "http://127.0.0.1:18643/v1",
  "profile": "migrated",
  "models_file": "foldport-models.json",
  "model_routes": {
    "providers": ["magpie"],
    "aliases": {"devin/swe-2-1": "auto/glm-5.3-flash"}
  }
}
```

`migrated` 会在触发压缩时列出可提交的起止引用，每行是一段连续范围。每份摘要从同一行复制两个完整引用。多段可以放在同一个 `content` 参数里，每个范围下方各写一份摘要。默认每批摘要合计至少 50 个 UTF-16 单元，每段最多 20,000 个，可用 `min_summary_chars`、`max_summary_chars` 调整。原文和摘要提交成功后，后续请求在原位置看到摘要。用 `foldport_expand` 可分页读回这段原始 items。

`search_context` 先查本会话的折叠摘要。启用原生首见处理时，搜索也会在已归档的工具原文里取匹配片段。Foldport 先用本地检索选候选，再按 Profile 的 `search_rerank` 配置决定是否用 Jev 重排。结果含匹配片段、引用和回取工具。通过导入命令更新旧迁移会话，可以补齐 Bili 工具输出的命令标题。

OMP 主会话和同进程子代理各自从发起请求的会话取得 ID、Profile 和工具目录。继承 provider 但未加载会话扩展的子代理仍可转发模型请求，这些请求跳过按会话的归档、折叠和统计。

### Advisor 独立会话

使用带 [Advisor 扩展接口补丁](clients/omp/omp-19.4.1-advisor.patch) 的 OMP 19.4.1，并给 Advisor 选用 `foldport/…` 模型。每个 Advisor 以自己的会话发送请求、提交摘要和回取原文。主会话和其他 Advisor 的引用分别保存在各自归档里。

从 Foldport 仓库根目录执行 `git -C /path/to/oh-my-pi apply "$PWD/clients/omp/omp-19.4.1-advisor.patch"`。OMP 依赖和构建仍按该版本的源码仓库设置。

`FOLDPORT_CLIENT_CONFIG` 中的 `advisor_profile` 默认是 `migrated`。`advisor_context_budget_tokens` 默认是 `128000`，同时作为 Foldport 计算 Advisor 折叠触发点的窗口和 OMP 本地压缩阈值的上限。实际模型窗口单独保留。Advisor 自己做原生压缩后仍可在同一归档查找旧证据。切换分支、清空上下文或重启导致 Advisor 重新构建上下文时，会创建新一代归档。

## 对齐到哪里

已在真实 Responses 请求上验证折叠和原位展开、结构化工具摘录、按会话分页回取、重启后检索。受控 Jev 回包用于验证保留与替换两条分支；真实模型对某个样本是否同意替换是另一件事。可用 `X-Foldport-Jev` 看该请求是 `bypass`、`inline`、`stored` 还是 `unconfirmed`。

当前上下文改写覆盖 **Responses**。SSE 直接转发。模型摘要基于宿主重新发送的完整历史和可验证范围；多层递归压缩、Headroom 图像压缩以及其他上游协议还有差距。重启恢复已验证，连续数周运行的数据仍待积累。

## 参考项目

- [Bili Context 固定版本能力目录](docs/bili-context.md)
- [Headroom 固定版本能力目录](docs/headroom.md)
