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

## 为会话选择能力

`profiles` 的名字由配置决定。随仓的 `relay` 转发请求，`notebook` 归档并按需折叠、搜索和恢复历史，`judged` 为 OMP 启用 Jev 首见判定，`migrated` 组合了 Jev、历史折叠和迁移归档的搜索与回取。存储组可以独立选择。

```sh
curl -N http://127.0.0.1:18643/v1/responses \
  -H 'Content-Type: application/json' \
  -H 'X-Foldport-Session: notebook-demo' \
  -H 'X-Foldport-Profile: notebook' \
  -H 'X-Foldport-Storage-Group: work' \
  -d '{"model":"auto/gpt-6.2-sol","input":"记住构建代号 Bluebird。","stream":true}'
```

后续请求只需带相同会话 ID。OMP 附带的 `X-Bili-Plugin` 和 `X-Bili-Plugin-Conversation` 也可标识会话。重新指定 `X-Foldport-Profile` 会持久切换组合。新会话的组依次由显式请求头、`default_storage_group`、会话 ID 的 rendezvous hash 选择。首次绑定在 `.state/sessions/` 下原子发布。已绑定会话请求更换组返回 HTTP 409。

## 插件与请求 DAG

| 插件 | 参数与作用 |
|---|---|
| `proxy` | `routes` 使用 Go ServeMux 模式，例如 `GET /v1/models`。每个实例可覆盖 `upstream`。 |
| `responses` | `route` 默认 `/v1/responses`。`context_tokens` 供规划和回填预算使用，`max_body_bytes` 限制需要解析的请求。支持普通 JSON 和 gzip。 |
| `archive` | `retention` 接受 Go duration，`48h` 保留两天，`0s` 永久保存。`promote_live: true` 可在永久保留配置下将同一会话仍有效的旧记录转为永久。 |
| `history` | 默认将完整的旧轮次折成摘录。`author: "model"` 向当前模型列出可折叠范围，由模型调用原生 `compress` 批量提交自己写的摘要。两种模式都保存原始有序 items。`trigger_bytes` 控制开始处理的请求大小。模型模式保留用户消息、签名推理、不可拆开的工具调用和最近 `keep_recent` 个 items。 |
| `compress` | `strategy` 可选 `auto`、`json`、`diff`、`log`、`text`。分别选取有代表性的记录、改动片段、诊断行或首尾文本。`defaults.min_bytes` 控制启用阈值，`defaults.max_bytes` 限制包含引用的摘录。 |
| `search` | 在当前会话仍有效的原文中按命中词数、完整短语、稀有词和词距排序；无法安全用 FTS 定位的词（如中文子串）走字面匹配。DAG 搜索排除刚归档的当前问题。设置 `route` 可开放 GET API。 |
| `retrieve` | 按 `ref` 或依赖节点的搜索结果取原文。DAG 可按预算选取摘录，GET API 按引用返回完整文本。 |
| `expand` | 按 `ref` 将整个历史块放回本次模型请求的原位置；超出节点字节预算或上下文预算时保持折叠。可选 GET 路由返回原始 items 数组，不改变会话。 |
| `mcp` | 在 `POST /mcp` 公布本组合挂载的归档工具。`history.author=model` 配合回取或展开提供 `compress`，`search` 配合 `retrieve` 提供 `search_context`。`foldport_search` 搜整个会话归档，`foldport_retrieve` 和 `foldport_expand` 按 UTF-8 字节分页。 |
| `jev` | OMP 原生工具结果的首见判定；依赖 `archive`、`retrieve`、`mcp`。`min_tool_tokens`（默认 4000）是送判阈值，`max_head_chars`（默认 96）限制引用预览，可用 `exclude_tools` 排除工具。 |
| `dag` | `graph` 是显式节点列表，`planner` 可选。模型仅从此会话组合已注册的操作里选取。每个节点可用 `args` 覆盖操作默认值。 |

归档组合将收到的用户及助手文本、字符串工具输出批量写入会话所在组；历史折叠另外保存完整的原始 items。每组有独立的 `.state/groups/<组名>/archive.sqlite`、WAL 和连接池。已有且仍有效的原文重放只查元数据。新写入和保留期提升须等该组提交，不阻塞其他组的写锁。

静态图用 `needs` 表达依赖，由 Eino `compose` 在加载配置时编译。并发请求复用图的拓扑，每次执行使用当前会话的插件和数据。下例先搜索，再取命中的原文，独立的压缩节点可以同时运行。

```json
[
  {"id":"lookup","op":"search","args":{"query":"Bluebird"}},
  {"id":"read","op":"retrieve","needs":["lookup"],"args":{"limit":2}},
  {"id":"cut","op":"compress"}
]
```

配置 `dag.planner` 后，规划模型根据最新问题的摘录、窗口余量、工具输出大小和前序结果的有界预览，为下一阶段选择节点。Foldport 检查这些操作是否已挂载，并用 Eino 编译这一阶段的 DAG。`needs` 可以引用本阶段节点或已完成阶段的节点。每个插件只收到自己声明的依赖结果。`max_stages`、`max_nodes` 和 `timeout_ms` 限制一次动态规划。预算耗尽时可采用已完成的阶段，规划失败时使用预编译的 `graph`。`X-Foldport-Plan` 指示 `model`、`model-partial`、`graph` 或 `fallback`，`X-Foldport-Nodes` 给出实际采用的节点数。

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

```sh
BILI_JEV_CCR=1 omp --no-extensions -e ./clients/omp/foldport.mjs \
  --model foldport/auto/gpt-6.2-sol
```

`BILI_JEV_CCR=1` 设在 **OMP 进程**。判定服务则由 **Foldport 进程**读取：默认 `http://127.0.0.1:3425/v1/systemone`、模型 `group/jev`，可通过 `BILI_JEV_CONFIG` 指向包含 `baseUrl`、`model`、`apiKey` 的配置；默认文件是 `~/.pi/agent/jev-harness.json`。`BILI_JEV_API_KEY` 优先于文件中的密钥。

Jev 决定的是**这次要不要把工具全文交给主模型**，不是模型的 `reasoning_effort`。原生回取工具可用、请求属于同一 OMP 会话、调用与结果完整配对时，才判断末尾首次出现的大输出。每批最多 12 个。只有 `store` 且置信度在 `[0.8, 1]`、原文可读回、判定已落盘，才发引用。超时（1.2 秒）、低置信度、未启用、归档失败都保留全文。已经按全文发过的调用不会在重放时突然变成引用；已保存的引用可跨重启复用。`previous_response_id` 等增量请求不据残缺历史做首见判定。

`FOLDPORT_BASE_URL` 可改为其他回环地址，`FOLDPORT_PROFILE` 可选另一个挂载 Responses、Jev 和 MCP 回取的组合。判断和回取都使用真实的 OMP 会话 ID，不使用共享的 prompt-cache key 或 `--provider-session-id`。原样转发的 `relay` 不是这个扩展的目标。

`migrated` 会在较长请求的末尾列出可提交的起止引用。模型用一个 `content` 参数提交一批范围，每个范围下方写摘要。默认每批摘要合计至少 50 个 UTF-16 单元，每段最多 20,000 个，可用 `min_summary_chars`、`max_summary_chars` 调整。原文和摘要提交成功后，后续请求在原位置看到摘要；用 `foldport_expand` 可分页读回这段原始 items。

`search_context` 先查本会话的折叠摘要。启用 Jev 时，搜索也会在首见判定保存的工具原文里取匹配片段，和摘要一起用 BM25 排序，再补入字面匹配和折叠原文命中。结果含匹配片段、引用和回取工具。查询在本地完成。通过导入命令更新旧迁移会话，可以补齐 Bili 工具输出的命令标题。

继承 provider 的 OMP 子代理如果没有加载会话扩展，会通过同一 Responses 端点转发请求。只有取得真实会话 ID 的适配器才开放该会话的归档工具。

## 对齐到哪里

已在真实 Responses 请求上验证折叠和原位展开、结构化工具摘录、按会话分页回取、重启后检索。受控 Jev 回包用于验证保留与替换两条分支；真实模型对某个样本是否同意替换是另一件事。可用 `X-Foldport-Jev` 看该请求是 `bypass`、`inline`、`stored` 还是 `unconfirmed`。

当前上下文改写覆盖 **Responses**。SSE 直接转发。模型摘要基于宿主重新发送的完整历史和可验证范围；多层递归压缩、Headroom 图像压缩以及其他上游协议还有差距。重启恢复已验证，连续数周运行的数据仍待积累。

## 参考项目

- [Bili Context 固定版本能力目录](docs/bili-context.md)
- [Headroom 固定版本能力目录](docs/headroom.md)
