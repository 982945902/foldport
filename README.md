<div align="center">

<img src="docs/assets/banner.svg" alt="Foldport · 折津" width="100%" />

<p>
  <img src="https://img.shields.io/badge/Go-1.23%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.23+" />
  <img src="https://img.shields.io/badge/Protocol-OpenAI%20Responses-10A37F?style=flat-square" alt="OpenAI Responses" />
  <img src="https://img.shields.io/badge/HTTP-net%2Fhttp%20%7C%20Hertz-38BDF8?style=flat-square" alt="HTTP" />
  <img src="https://img.shields.io/badge/Storage-SQLite%20WAL%20%2B%20ICU-F59E0B?style=flat-square&logo=sqlite&logoColor=white" alt="SQLite WAL" />
  <img src="https://img.shields.io/badge/Tools-MCP%20%2B%20OMP-818CF8?style=flat-square" alt="MCP + OMP" />
</p>

<p>
  <a href="#快速开始">快速开始</a> •
  <a href="#架构总览">架构总览</a> •
  <a href="#内置-profile">内置 Profile</a> •
  <a href="#会话看板与故障工单">会话看板</a> •
  <a href="#单会话-sqlite-备份与恢复">冷备恢复</a> •
  <a href="#插件与请求-dag">插件与 DAG</a> •
  <a href="#omp-集成与-bili-迁入">OMP 集成</a>
</p>

</div>

---

**Foldport（折津）** 是一个独立的 Go 模型代理与上下文治理网关。客户端只需连接同一个本机地址，每个会话即可按需装配独立的插件组合（Profile）、上下文工作流（DAG）与分组 SQLite 归档库；当前上下文改写入口覆盖 **OpenAI Responses**，模型响应与 SSE 由 Go 反向代理直接透传。

### 核心特性

| 能力 | 说明 |
|---|---|
| **按会话动态装配** | 同一入口支持多套 `profiles`，通过请求头或看板为单会话/全局切换能力组合，支持 `SIGHUP` 无损热重载与在途流平滑排空 |
| **可验证上下文折叠** | 历史区段按需折叠、原位展开（`foldport_expand`）、摘要提交（`foldport_submit_summary`）与后台摘要（`summary`），保留完整原始 items |
| **工具输出治理（Jev / Trim）** | 针对长工具输出做首见判定与智能行区间裁剪，支持 BrowserOS Neo 回执去重、证据重排（`search_rerank`）与原文分页回取 |
| **分组归档与单会话冷备** | 按存储组隔离 `archive.sqlite` + WAL + ICU 中文分词；支持单会话独立导出、清理与独占/共享策略恢复 |
| **插件 DAG 与 MCP 统一暴露** | 内置 Go 插件与独立进程 JSON-RPC 2.0 插件共享算子命名空间，MCP `tools/list` 与 OMP 原生工具同源发现 |
| **只读会话看板与工单** | 独立本机 Web 看板实时查看折叠、压缩块、Token 节省与 OMP 会话锁状态，内置故障工单闭环 |

---

## 架构总览

```mermaid
flowchart LR
  subgraph Clients["客户端"]
    OAI["OpenAI Responses 客户端"]
    OMP["OMP / Advisor 扩展"]
  end

  subgraph Gateway["Foldport 网关 (:18643)"]
    HTTP["net/http 或 Hertz 入口"]
    RT["Profile Runtime & 插件注册表"]
    DAG["请求 DAG / Planner"]
    MCP["MCP /archive /_foldport"]
  end

  subgraph Data["状态与外部依赖"]
    SQLite[("分组 SQLite WAL<br/>+ ICU 分词")]
    Ext["独立进程插件<br/>(JSON-RPC 2.0)"]
    Up["上游 Providers<br/>(Magpie / 辅助模型)"]
  end

  Dash["只读会话看板 (:18645)"]

  OAI & OMP --> HTTP
  HTTP --> RT --> DAG
  DAG <--> SQLite
  DAG <--> Ext
  DAG --> Up
  OMP <--> MCP <--> SQLite
  Dash -. 只读归档 & /_foldport/health .-> SQLite
  Dash -. 管理覆盖 & 工单 .-> MCP
```

---

## 快速开始

### 环境要求

- **Go 1.23+**、CGO 与 C 编译器（Go 1.27+ 自动启用 `encoding/json/jsontext` 原始字节扫描；Go 1.23–1.26 使用原有扫描器）
- **ICU 中文分词**：macOS 使用系统 `libicucore`，其他平台需 `pkg-config` 可发现 `icu-i18n` 开发包
- 随仓 [foldport.json](foldport.json) 默认对接本机 Magpie `127.0.0.1:3425`

### 构建与启动

```sh
go build -o bin/foldport ./cmd/foldport
./bin/foldport -config foldport.json -state .state -listen 127.0.0.1:18643
```

> [!TIP]
> 默认 HTTP Server 为 `net/http`；在支持 netpoll 的 Linux / macOS（`amd64`、`arm64`）上附加 `-http-server hertz` 即可启用 Hertz。两者共享同一套网关、插件路由与上游连接池（切换需重启进程）。

- **OpenAI Base URL**：`http://127.0.0.1:18643/v1`
- **健康检查**：`GET /_foldport/health`（返回当前配置的 `generation`）
- **热重载**：修改配置或密钥文件后发送 `SIGHUP`——通过路由注册、能力依赖与静态图校验后切换新请求，在途流继续沿用旧代配置并在结束后逆序 `OnDispose`
- **优雅退出**：发送 `SIGTERM` 排空在途请求并关闭存储

### 发送第一条会话请求

```sh
curl -N http://127.0.0.1:18643/v1/responses \
  -H 'Content-Type: application/json' \
  -H 'X-Foldport-Session: notebook-demo' \
  -H 'X-Foldport-Profile: notebook' \
  -H 'X-Foldport-Storage-Group: work' \
  -d '{"model":"auto/gpt-6.2-sol","input":"记住构建代号 Bluebird。","stream":true}'
```

后续请求只需携带相同的 `X-Foldport-Session`（也兼容 OMP 附带的 `X-Bili-Plugin` / `X-Bili-Plugin-Conversation`）。

- 重新传入 `X-Foldport-Profile` 会持久切换该会话的 Profile。
- 新会话存储组优先级：**显式请求头** → `default_storage_group` → **会话 ID 的 rendezvous hash**，首次绑定在 `.state/sessions/` 下原子发布；已绑定会话请求更换组会返回 **HTTP 409**。

---

## 内置 Profile

随仓 [foldport.json](foldport.json) 预置了 5 套 Profile，可按会话自由组合：

| Profile | 核心定位 | 典型用途 |
|---|---|---|
| `relay` | 原样透传上游请求与认证（`auth: "passthrough"`） | 仅做统一网关代理，不改写上下文 |
| `notebook` | 归档、按需折叠、搜索与恢复历史，支持模型规划（Planner） | 轻量长期笔记与上下文回取 |
| `judged` | 为 OMP 启用 Jev 原生首见判定 | 过滤大工具输出、按需回取原文 |
| `migrated` | 组合 Jev、`tool_output_trim`、历史折叠、迁移归档搜索与重排 | OMP 主力日用与 Bili 迁入会话 |
| `summary` | 独立模型在后台自动生成历史摘要 + 工具裁剪 + 搜索重排 | 长会话无感自动压缩（主模型免手动提交） |

---

## Provider 与模型配置

每代配置共享一份统一的 Provider 注册表（未定义引用或协议不匹配会拒绝启动与重载）：

- **`providers`**：为后端命名并配置 `base_url`。`relay` 使用 `auth: "passthrough"` 透传路径、模型与认证；`chat` 与 `system_one` 声明 `path` 并选择 `auth: "none"`、`api_key_env` 或 `api_key_file`（相对路径以 `-state` 目录为基准，文件仅存 Bearer 密钥）。
  - 随仓默认从 `-state` 目录下的 `jev-system-one.key` 读取 Jev 密钥，也可改为 `api_key_env: "FOLDPORT_JEV_API_KEY"`。
- **`models`**：为辅助调用声明 `{provider, endpoint, model}`——摘要、裁剪、Planner 的 `model_ref` 指向 `chat`，首见判定与搜索重排指向 `system_one`。
- **Profile 覆盖**：Profile 可用 `provider` 覆盖 `default_provider`（同时作用于模型列表与流式推理）；任务超时与预算写在插件配置中。
- **缺凭据行为**：缺少显式凭据时，摘要和裁剪拒绝装配；Planner 与 Jev 自动回退到静态规划、全文或本地排序。辅助调用记录 Provider/模型/结果，流式转发记录 Provider/HTTP 状态/已解析模型。

<details>
<summary><strong>从旧版配置迁移 Provider 与 Jev</strong></summary>

- 旧顶层 `upstream` 及显式 Chat Completions `url` / `model` / `api_key_env` 仍兼容读取。
- 切换命名 Provider：用 `default_provider` 替换 `upstream`，并将 `proxy.config.upstream` 迁至 Profile 的 `provider`。
- 迁移 Jev：先将原密钥放入指定密钥文件或服务环境变量，再为 `search_rerank` 与首见判定 `jev` 补充 `model_ref`。
- 使用 `tool_output_trim` 时需提供 `model_ref` 或完整的旧式模型与连接设置。

</details>

---

## 会话看板与故障工单

### 启动只读看板

```sh
GOMAXPROCS=1 go run -p 1 ./cmd/foldport-dashboard -state .state -omp-agent "$HOME/.omp/agent"
```

访问 `http://127.0.0.1:18645`（仅监听本机，独立于代理进程，只读打开归档库；代理端口变更时通过 `-health` 指定实际 `/_foldport/health` 地址）：

- **会话总览与详情**：按存储组与 OMP 状态筛选，展示历史折叠、Bili 迁入压缩块、Jev 原文与引用数，以及最近请求的模型、处理前后文本 Token 估算与累计节省量（持久化在 `prompt-metrics.sqlite`）。
- **动态 Profile 覆盖**：支持全局默认 Profile 与单会话覆盖，优先级为 **会话覆盖 → 全局覆盖 → 客户端请求 → 原会话绑定**；选择「由客户端决定」恢复默认路由。配置保存在 state 目录，重启持久（删除 `foldport.json` 中在用 Profile 前请先在看板清除覆盖）。
- **OMP 状态观测**：通过 `lsof` 识别 OMP 进程持有的会话所有权锁及旧版主会话文件；首次打开后台加载，后续刷新秒出缓存快照并按需后台更新；扫描临时失败保留 1 分钟内最近一次成功状态，否则显示「未观测」。

### 故障工单闭环

- **客户端主动上报**：带会话 ID 的客户端可通过 MCP `tools/list` 发现 `foldport_submit_ticket(operation, summary, details?)`，自动绑定当前会话、Profile 与存储组并返回 `ticket_id`。
- **自动登记**：工具执行失败会在错误正文附工单号；会话绑定的 `POST /v1/responses` 返回 4xx/5xx 时通过响应头 `X-Foldport-Ticket` 返回编号（仅留诊断信息，不保存请求正文）。未结重复工单自动累计次数，结案后再发则新建。
- **管理 API**：

```sh
# 列表查询（支持 status=open|in_progress|resolved、session、before 分页）
curl 'http://127.0.0.1:18643/_foldport/tickets?status=open'

# 更新状态与备注（同时提供 GET /_foldport/tickets/{id}）
curl -X PATCH 'http://127.0.0.1:18643/_foldport/tickets/1' \
  -H 'Content-Type: application/json' \
  -d '{"status":"in_progress","note":"已复核失败会话，定位到无效区间。"}'
```

> 归档工单细分引用缺失、引用类型错误与分页错误：按回执原样传入 `next_offset`，普通归档用 `foldport_retrieve`，折叠块用 `foldport_expand`；压缩回执提示跳过已覆盖候选，过期或历史变化时等待新候选。

---

## 单会话 SQLite 备份与恢复

本机管理端点 `/_foldport/session-backup` 通过 `X-Foldport-Session` 精确操作单个会话（包含原文、折叠、工具回放、OMP 压缩交接与用量统计）：

```sh
backup=http://127.0.0.1:18643/_foldport/session-backup
session='你的会话 ID'

# 1. 导出可独立打开的单会话 SQLite
curl --fail "$backup" -H "X-Foldport-Session: $session" -o session.sqlite

# 2. 校验备份且会话停写后，清理本地记录（保留组与 Profile 绑定，返回 204）
curl --fail -X DELETE "$backup" -H "X-Foldport-Session: $session"

# 3. 恢复原会话 ID 与归档引用（返回 204）
curl --fail -X PUT "$backup" -H "X-Foldport-Session: $session" \
  -H 'Content-Type: application/vnd.sqlite3' --data-binary @session.sqlite
```

- **独占 vs 共享策略**：导入默认采用 `exclusive`（写入 `.state/exclusive/<session-sha256>.sqlite` 与独立 WAL，原组仍用于配置与统计归属；已有共享归档须先清空）。如需导入共享组，在 `PUT` 时附 `X-Foldport-Storage-Strategy: shared`。
- **一致性与边界**：存在在途请求、ID/组不匹配、或目标已有冲突数据时返回 **HTTP 409**；目标组须已存在，新绑定还要求原 Profile 可用。子会话各自独立备份；OMP 对话文件、附件与工单由各自存储管理；原数据保留期随备份保留。

---

## 插件与请求 DAG

`internal/pluginrt` 为每个 Profile 独立装配服务、算子、子图、工具与协议入口。Go 插件声明 `Plugin{ID, API, Requires, Optional, Provides, Setup}`，由宿主先装配服务提供方并完成整代静态校验后发布。

### 内置插件一览

| 插件 | 提供的能力与职责 |
|---|---|
| `proxy` / `responses` | `proxy` 直接透传；`responses` 解码 JSON/gzip 并执行路由绑定的工作流后转发上游，支持 `context_tokens` 与 `max_body_bytes` |
| `archive` | 分组存储服务 `archive.store` 与 `archive.capture` 算子（`retention: "0s"` 永久保留，`promote_live` 提升有效旧引用） |
| `history` | `history.project` 投影可验证历史块；`author: "model"` 提供 `foldport_submit_summary` 及兼容旧版 `compress`，`token_trigger` 按窗口与可折叠量触发 |
| `jev` | `jev.prepare`（产出 `owned`/`armed`）+ `jev.render`（应用首见决定），组合为具名子图 `jev.first_view`；`migrated` 在两步之间插入归档与历史投影 |
| `compress` | `excerpt.compress` 按 `defaults` 的 `strategy` / `min_bytes` / `max_bytes` 生成可回取工具摘录 |
| `quiet_history` | 可选；仅按新增有效可折叠内容决定是否提示压缩，自动放行静默成功命令与归档工具回执 |
| `tool_output_trim` | 小模型单次批量分类与裁剪长工具输出（默认在 `migrated` / `summary` 启用），保留诊断与首尾并附 `foldport_retrieve` 引用 |
| `search` / `retrieve` / `expand` | `recall.search`、`recall.retrieve`、`history.expand` 算子与读接口；搜索与回取同启时自动注册 `recall.lookup` 子图与 `search_context` 工具 |
| `search_rerank` | 基于 `model_ref`（System One / Jev）对当前会话最多 12 个搜索候选做证据评分重排（默认在 `migrated` / `summary` / `notebook` 启用） |
| `projection` / `planner` | `context.facts` 提供请求上下文事实，`planner.plan` 在 `allow` 范围内生成阶段计划，`context.apply` 校验预算并写回请求 |
| `mcp` | 暴露当前 Profile 实际注册的工具清单，OMP 直接从同一 `tools/list` 生成原生工具 |

### 工作流 DAG 示例

`routes` 将 ServeMux 路径绑定到 `endpoint` 与可选 `workflow`；节点用 `op` 选择算子或子图，用 `needs` 声明数据依赖与顺序，用 `when` 按依赖输出的布尔字段做条件分支（跳过返回 `null`）：

```json
{
  "nodes": [
    {"id": "save", "op": "archive.capture"},
    {"id": "recall", "op": "recall.lookup", "needs": ["save"], "args": {"query": "Bluebird"}},
    {"id": "cut", "op": "excerpt.compress", "needs": ["save"]},
    {"id": "apply", "op": "context.apply", "needs": ["recall", "cut"]}
  ],
  "output": "apply"
}
```

<details>
<summary><strong>展开：历史折叠策略、短 ID 提交流程、后台摘要、Tool Output Trim、SQLite 与独立进程插件规范</strong></summary>

#### 1. 历史折叠阈值与 `foldport_submit_summary`
- **`migrated` 触发阈值**（本地文本 token 估算，优先使用 OMP 报告窗口，默认 `context_tokens = 131,072`，图片/文件载荷不计入）：
  - 常规提示：自基准增长 `>= 22,500` token 且可折叠历史 `>= 50,000` token。
  - 初次接触已有长历史：窗口使用率 `>= 45%` 且可折叠历史 `>= 50,000` token。
  - 高水位（使用率 `>= 75%`）：可折叠量达到 `max(5,000 token, 窗口 1%)` 即提示。
  - 始终保留用户消息、最近 3 个输入项与约 5,000 token。
- **结构化短 ID 协议**：客户端声明 `foldport_submit_summary` 时，Foldport 为本轮区间签发短 `offer_id`（每轮最多 64 个，默认 10 分钟有效，受更短原文保留期约束）；调用 `{"summaries":[{"offer_id":"o_…","summary":"…","topic":"可选"}]}` 按顺序返回 `offer_id` 与 `ref`/错误，有效期内重复提交返回原引用。旧客户端只声明 `compress` 时仍兼容起止引用 + `{"content":"…"}`（默认整批 `>= 50` UTF-16 单元、单段 `<= 20,000`，可用 `min_summary_chars` / `max_summary_chars` 调整）。日志通过 `request_id`（响应头 `X-Foldport-Request-ID`）、`batch_id`、`offer_id` 关联。

#### 2. 后台自动摘要（`FOLDPORT_PROFILE=summary`）
- 通过 Magpie `group/foldport-summary` 在后台生成摘要，默认目标为主模型窗口一半（可通过 `history.config.summarizer.auto_target_tokens` 调整）。
- 当投影后文本超出目标 `>= 4,096` token 且预计可省 `>= 4,096` token 时启动：每批最多 4 段、单段最多 24 KiB、输出上限 768 token、单批超时 20s；失败或收益不足退避 10 分钟。
- 实际启动后台摘要时返回响应头 `X-Foldport-Summary: started`（交互式 OMP 底栏显示本轮提示）。保留当前用户轮次，后续匹配原范围时落盘并回放。

#### 3. 工具输出裁剪（`tool_output_trim`）与 BrowserOS Neo 去重
- `tool_output_trim` 取代旧 `build_logs`：借助 `jev.prepare` / `jev.render` 对首次出现、归属明确且可回取的长工具输出（单份 `> 512` 字节且 `>= 15` 换行符；单批最多 4 份、合计 `24 KiB`）调用 `model_ref: "summary"`（关思考，默认超时 4s，`timeout_ms` 可配）选择保留行区间，原样保留首尾与每条不同诊断并附 `foldport_retrieve` 引用；不可用/类型不明/收益不足时发全文，已发全文不回退，裁剪结果随首见记录复用于回放。
- Jev 自动核对 BrowserOS Neo `run` 回执（含经 `bash` / `eval` 调用）中的 `return:` 与结构化 `value`：内容一致且附回取引用后能缩短时省去重复 `return:`，保留完整结构化结果、句柄与日志。

#### 4. `quiet_history`、Planner、搜索重排与 SQLite 参数
- **`quiet_history`**：默认关闭，在目标 Profile `plugins` 加入 `{"use":"quiet_history"}` 启用；零退出/通过汇总等状态回执静默处理，带警告或业务内容按有效内容处理。
- **Planner**：`allow` 限制可选算子/子图（子图按内部叶子计入预算），`model` 配置 `model_ref` / `max_stages` / `max_nodes` / `timeout_ms`，`fallback` 共享同一允许列表；响应头 `X-Foldport-Plan` 标明 `model` / `model-partial` / `graph` / `fallback`。
- **搜索证据重排（`search_rerank`）**：每次最多 12 个候选，超时上限 1.2s；单 ASCII 词/标识符/无空格路径直走本地检索，超时或异常回退本地顺序；日志 `foldport search rerank` 记录 Provider/模型/结果/候选数/耗时。
- **SQLite 存储组参数**：顶层 `sqlite` 按组名配置 `synchronous`（`FULL` 默认 / `NORMAL`，随仓 `work` 用 `FULL`、`scratch` 用 `NORMAL`）与可选每连接 `cache_kib`（`0` 沿用默认）；每组独立 `.state/groups/<组名>/archive.sqlite` 与写锁，互不阻塞。

#### 5. 独立进程插件（JSON-RPC 2.0 over stdio）
- 示例见 [examples/rerank/plugin.json](examples/rerank/plugin.json)（独立 Python 可执行程序）。
- 在配置顶层加入 `"extensions": ["examples/rerank/plugin.json"]`（相对配置文件路径），并在目标 Profile 中加入 `{"use":"rerank","config":{"prefer":"timeout"}}`；可绑定 `"POST /rank": {"endpoint":"rerank.http"}`，或将 `rerank.prefer` 串联在 `recall.search` 与 `recall.retrieve` 之间。
- `configSchema` 与 `inputSchema` 支持嵌入式 JSON Schema（启动/调用前校验）。
- 协议为按行分隔的 JSON-RPC 2.0（`stdout` 专用于协议，`stderr` 写日志）：`initialize` → `activate` → `invoke(kernel, args, inputs, scope)` / `$/cancelRequest` → `dispose`，并支持 `profile.start` / `profile.stop` / `request.start` / `request.end` 生命周期通知。

#### 6. 旧工作流配置迁移
- 保留原有会话绑定与分组 SQLite 数据；旧插件内嵌的 `route`/`routes` 迁至 `profiles.<名称>.routes`，`dag.graph` 改为具名工作流或 Planner `fallback` 并在模型入口显式绑定 `workflow`（可对照随仓 `migrated` 与 `notebook`）。启动自动拦截缺失依赖、重名能力、循环子图、未排序请求读写与已移除算子。

</details>

---

## 查询已归档原文

```sh
curl -G http://127.0.0.1:18643/archive/search \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode 'q=Bluebird'

curl -G http://127.0.0.1:18643/archive/get \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode "ref=$REF"
```

- 需使用相同会话 ID 与原存储组（用于数据定位，非公网鉴权）。
- **三种读回语义区别**：HTTP `/archive/get` 返回原文；DAG `retrieve` 以历史资料摘录交给模型；DAG `expand` 将完整块原位展开回历史位置。

---

## OMP 集成与 Bili 迁入

### 使用 OMP 扩展启动

加载 [clients/omp/foldport.mjs](clients/omp/foldport.mjs)（默认连接 `http://127.0.0.1:18643/v1`、Profile 为 `judged`；设 `FOLDPORT_PROFILE=migrated` 或 `summary` 切换组合；在 **OMP 进程** 设 `BILI_JEV_CCR=1` 开启原生首见判定）：

```sh
BILI_JEV_CCR=1 omp --no-extensions -e ./clients/omp/foldport.mjs \
  --model foldport/auto/gpt-6.2-sol
```

也可通过 `FOLDPORT_CLIENT_CONFIG` 指定显式客户端配置文件（自动将 `model_routes.providers` 切至 Foldport 目录同名模型或 `aliases` 替代模型）：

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

<details>
<summary><strong>展开：Jev 判定规则、OMP Compact 交接、Advisor 独立会话、独立二进制打包与 Bili 迁入命令</strong></summary>

#### Jev 原生首见判定规则
- Jev 决定的是**本次是否把大工具输出全文交给主模型**（不影响 `reasoning_effort`）。
- 仅在原生回取工具可用、同一 OMP 会话、调用与结果完整配对时，对末尾首次出现的大输出判定（每批最多 12 个）。
- 仅当判定 `store`、置信度在 `[0.8, 1]`、原文可读回且落盘成功才替换为引用；超时（1.2s）、低置信度、未启用或归档失败均发全文。已发全文的调用重放时不突然变引用；已保存引用跨重启复用。`previous_response_id` 增量请求不做首见判定。
- 响应头 `X-Foldport-Jev` 标明本次状态：`bypass` / `inline` / `stored` / `unconfirmed`。

#### OMP 工具发现、Compact 交接与子代理
- 工具目录按会话缓存 30s；刷新超时或连接拒绝时沿用旧目录，至少间隔 5s 重试；如与已有扩展重名，自动降级为 `foldport_compress` 与 `foldport_search_context`。
- OMP compact 成功后，扩展取当前分支最近一次成功主请求实际发出的折叠摘要（按引用去重，最多 4 条、每条 `<= 384` UTF-8 字节），随 `CompactionEntry.id` 写入会话日志并在恢复后发给模型；`foldport_expand` 可读回仍在保留期内的原文。
- `search_context` 先查本会话折叠摘要，启用首见处理时亦查已归档工具原文，再按 `search_rerank` 配置决定是否由 Jev 重排。
- 主会话与同进程子代理各自从发起会话取 ID/Profile/工具目录；仅继承 provider 未加载会话扩展的子代理仍可转发请求，但跳过按会话归档、折叠与统计。
- 独立二进制版 OMP 自定义入口如导入 `clients/omp/foldport.mjs`，需先执行：
  ```sh
  bun build ./entry.mjs --target bun --format esm \
    --external '@oh-my-pi/pi-ai' --external '@oh-my-pi/pi-catalog/build' \
    --outfile ./foldport-session.mjs
  ```

#### Advisor 独立会话（OMP 19.4.1）
- 应用补丁 [clients/omp/omp-19.4.1-advisor.patch](clients/omp/omp-19.4.1-advisor.patch)：
  ```sh
  git -C /path/to/oh-my-pi apply "$PWD/clients/omp/omp-19.4.1-advisor.patch"
  ```
- 给 Advisor 选用 `foldport/…` 模型后，每个 Advisor 以独立会话发请求、提交摘要与回取原文，与主会话及其他 Advisor 归档隔离。
- `FOLDPORT_CLIENT_CONFIG` 支持 `advisor_profile`（默认 `migrated`）与 `advisor_context_budget_tokens`（默认 `128000`，同时作为折叠触发窗口与 OMP 本地压缩阈值上限，不改动实际模型窗口）；切换分支、清空或重启重建上下文时自动创建新一代归档。

#### 从 Bili 迁入已有 OMP 对话
```sh
# 1. 在运行的 Foldport 上为会话绑定 migrated Profile
curl --fail -sS http://127.0.0.1:18643/mcp \
  -H 'Content-Type: application/json' \
  -H "X-Foldport-Session: $PI_SESSION_ID" \
  -H 'X-Foldport-Profile: migrated' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

# 2. 单事务导入 Bili unified SQLite 一致快照
go run ./cmd/foldport-import-bili \
  --source "$HOME/.local/share/billion-context/sessions/index.db" \
  --state .state --conversation "$PI_SESSION_ID"
```
- 保留 `mNNNNN` 原引用、`bN` 块摘要、`bN:full` 完整文本与 `bili:message:<seq>` 历代记录，可用图片原始字节以 base64 保存；支持在 Bili 仍在用时增量重跑（本地修改或撞名时整事务回滚）；拒绝导入以 egress ledger 为权威源的过期投影。
- 迁入后在 OMP 会话切换至 Foldport provider 生效；`clients/omp/foldport.mjs` 同时导出 `registerFoldport(pi, {profile, modelId, baseUrl})` 供已有 OMP 进程动态注册上游模型。

</details>

---

## 当前边界与参考资料

- **已验证能力**：真实 Responses 请求上的历史折叠与原位展开、结构化工具摘录、按会话分页回取、重启后检索，以及受控 Jev 回包验证的保留/替换分支（通过 `X-Foldport-Jev` 观测）。
- **当前限制**：上下文改写聚焦 **OpenAI Responses**（SSE 直接透传）；多层递归压缩、Headroom 图像压缩与其他上游协议尚未覆盖；长周期（连续数周）运行数据持续积累中。
- **固定版本能力对照**：
  - [Bili Context 固定版本能力目录](docs/bili-context.md)
  - [Headroom 固定版本能力目录](docs/headroom.md)
