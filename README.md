# Foldport · 折津

Foldport 是独立的 Go 模型代理。客户端连接一个地址，每个会话可以选择自己的插件组合和存储组。当前的上下文处理入口是 OpenAI Responses，模型响应和 SSE 由 Go 的反向代理直接转发。

## 本机运行

需要 Go 1.23 或更高版本、CGO 和 C 编译器。随仓配置使用本机 Magpie `127.0.0.1:3425`。

```sh
go build -o bin/foldport ./cmd/foldport
./bin/foldport -config foldport.json -state .state -listen 127.0.0.1:18643
```

OpenAI 兼容客户端的 base URL 是 `http://127.0.0.1:18643/v1`。`GET /_foldport/health` 返回当前配置的 `generation`。修改配置后向 Foldport 进程发送 `SIGHUP`。新配置通过路由注册、能力依赖和静态图校验后接收新请求，正在传输的流继续使用原配置。`SIGTERM` 排空请求并关闭存储。

## 为会话选择能力

`profiles` 的键由使用者命名，`plugins` 决定这个名字的全部行为。配置文件中的 `relay` 只转发 `/v1/`。`notebook` 挂载 Responses、归档、三个上下文操作、两个查询端点和规划器。添加或改名只需修改配置。`storage_groups` 单独声明，可供多个配置共用。[示例配置](foldport.json)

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
| `compress` | 从已归档的字符串工具结果中保留首尾和诊断行，附上原文引用。`defaults.min_bytes` 和 `defaults.max_bytes` 分别设置启用阈值和每个摘录的字节上限。 |
| `search` | 在当前会话原文中匹配全部空白分词，按最新记录返回引用和片段。设置 `route` 可同时开放 GET API。 |
| `retrieve` | 按 `ref` 或依赖节点的搜索结果取原文。DAG 可按预算选取摘录，GET API 按引用返回完整文本。 |
| `dag` | `graph` 是显式节点列表，`planner` 可选。模型仅从此会话组合已注册的操作里选取。每个节点可用 `args` 覆盖操作默认值。 |

Responses 先把输入中的用户及助手文本、字符串工具输出批量提交到会话所在组，再运行 DAG。输入中其他类型的项随请求转发。每组有独立的 `.state/groups/<组名>/archive.sqlite`、WAL 和连接池。已有且仍有效的原文重放只查元数据。新写入和保留期提升须等待该组提交。

静态图用 `needs` 表达依赖。下例先搜索，再取命中的原文，与两者独立的压缩节点可以同时运行。

```json
[
  {"id":"lookup","op":"search","args":{"query":"Bluebird"}},
  {"id":"read","op":"retrieve","needs":["lookup"],"args":{"limit":2}},
  {"id":"cut","op":"compress"}
]
```

配置 `dag.planner` 后，Foldport 调用指定的 Chat Completions 端点。规划模型收到最新问题的摘录、请求大小估算、可用窗口、工具输出大小及前序结果的有界预览，按阶段返回节点。每阶段先验证操作、依赖和环，再并发运行已就绪的节点。`max_stages`、`max_nodes` 和 `timeout_ms` 限制一次动态规划。预算耗尽时可采用已完成阶段；规划失败时运行配置中的 `graph`。`X-Foldport-Plan` 指示 `model`、`model-partial`、`graph` 或 `fallback`，`X-Foldport-Nodes` 给出实际采用的节点数。

## 查询已归档的原文

```sh
curl -G http://127.0.0.1:18643/archive/search \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode 'q=Bluebird'
curl -G http://127.0.0.1:18643/archive/get \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode "ref=$REF"
```

`REF` 取自搜索命中的 `ref` 字段。会话身份和存储组共同限定可取回的记录。当前实现归档请求中实际送达的文本，保留原始 SSE 传输；客户端用 `previous_response_id` 省略的历史只能从先前已归档的输入中检索。归档检索、原文恢复和工具摘录已接入请求路径。参考项目的分层会话摘要、多模态压缩等能力列在源码盘点中。

## 参考项目

- [Bili Context 固定版本能力目录](docs/bili-context.md)
- [Headroom 固定版本能力目录](docs/headroom.md)
