# Headroom 能力目录

本目录供 Foldport（折津）设计独立 Go 代理时查阅。对象是 `headroomlabs-ai/headroom` 的快照 `6a50f22cb38df8a57ff628db6540a54932bb786e`。Python 和 TypeScript 包清单在该提交均标为 `0.45.0`。下文的「默认」指明具体入口，「可选」包括显式配置、安装扩展依赖或客户端支持等条件。源树存在、注册到某个入口、在默认请求路径实际执行是三种不同的证据。本文采用静态源码盘点，未运行服务、评测或验证第三方发布包，也不表示 Foldport 已实现这些能力。[上游总览][readme] · [Python 包][pyproject] · [npm 包][npm] · [Rust workspace][workspace]

归属列用于判断在独立代理中的落点。`core` 是协议、请求生命周期和一致性契约，`plugin` 是可替换实现或外部适配器，`DAG strategy` 是按输入条件选择、排序或短路的处理策略，`host or operations` 是进程、客户端安装、诊断和评测。跨层能力在同一行列出两个归属。

## 运行入口和默认值

| 入口 | 能力、默认与边界 | 归属 |
|---|---|---|
| Python 库 | `compress(messages, model=...)` 返回压缩后的消息、前后 token 数和诊断信息。`CompressConfig` 可设 `target_ratio`、最小长度、保护的近期代码、分析意图、冻结前缀、用户/系统消息、模型。裸 API 默认跳过用户消息，`protect_recent=4` 仅保护近期代码，`min_tokens_to_compress=250`。`densify`、`expand_compacted`、`is_compacted` 支持可逆密排，`compress_spreadsheet` 处理工作簿。`HeadroomClient.chat.completions.create/simulate`、`.messages.create/stream/simulate` 提供有上游调用和无上游调用两条路径。`HeadroomConfig.mode` 有 `audit`（配置类默认，只观察）、`optimize`、`simulate`。可查看块类型、浪费信号、逐消息决策、变换差异和缓存指标。[公开导出][pyapi] · [压缩 API][compress] · [客户端][client] · [配置类型][config] | core |
| Python HTTP 代理 | `headroom proxy`，默认回环地址与端口 8787。CLI 默认 `cache`，旧名 `cache_mode`、`cost_savings`；`token` 及旧名 `token_mode`、`token_savings`、`token_headroom` 提高压缩优先级。单独构造 `ProxyConfig` 的 `mode` 初值为 `token`。`--no-optimize` 可作透传对照。配置页与 CLI 的保存档 `coding`（默认，缓存优先）、`agent-90`（强制 Kompress）、`balanced`、`general` 同时影响消息保护、目标保留率、工具搜索和去重等。档名中的数字为目标。`conservative/moderate/aggressive` 又是 SmartCrusher 的逐工具抽样偏置。三套模式不可互换。[CLI][proxycli] · [代理配置][proxymodel] · [档位实现][profiles] · [SDK 配置][config] | core / DAG strategy |
| Rust 库和代理 | `headroom-core` 提供类型化转换、tokenizer、relevance、CCR、缓存冻结、认证成本策略、rollout 等 Rust API。`headroom-proxy --upstream …` 是独立 axum 二进制，处理 HTTP/1.1、HTTP/2、SSE、WebSocket、超时、头部与主机重写、优雅退出。该 CLI 的 `--compression` 默认 false，`--compression-mode` 默认 `off`，要执行活跃区变换需选 `live_zone` 并开启拦截；`--stats` 默认 false。配置源码优先于 `RUST_DEV.md` 的早期阶段说明。Rust 核心 Cargo 默认特性 `ml`，Redis 另选。独立进程、库的编译能力、Python 扩展分别核对。[核心导出][rcore] · [核心特性][rcargo] · [代理参数][rconfig] · [启动分支][rmain] · [路由][rproxy] | core / host or operations |
| Python 原生扩展 | wheel 通过 maturin/PyO3 装入 `headroom._core`。绑定包括 SmartCrusher、TextCrusher、日志、diff、搜索、JSON minify、标签保护/还原、内容检测、逐行打分、错误信号和 Responses 活跃区压缩。Python 的 SmartCrusher 包装器调用 Rust。Python 的 FastAPI、记忆、MCP 和 Click 各有自己的注册入口。[扩展注册][pyo3] · [SmartCrusher 包装][crusher] · [打包][pyproject] | plugin |
| TypeScript SDK | `headroom-ai` 的 `compress`、`simulate`、`HeadroomClient` 通过 HTTP 使用代理；客户端暴露 chat/messages、流式收集、CCR retrieve/tool call、健康、统计、缓存管理。另有消息格式转换、SSE 解析、钩子、`SharedContext`、路径工具。包子路径 `./openai`、`./anthropic`、`./gemini`、`./vercel-ai`；Vercel AI SDK 提供 `headroomMiddleware`、`withHeadroom`、`compressVercelMessages`。使用方需可访问代理。[导出][ts] · [HTTP 客户端][tsclient] · [包入口][npm] | plugin |
| 部署形态 | 本机库、一进程代理、TCP 或 `--uds` Unix socket、跨语言 sidecar、上游网关回调、Docker、持久服务/定时任务。`--stateless` 控制文件写入，`HEADROOM_OFFLINE=1` 控制联网，两者用途独立。`HEADROOM_WORKSPACE_DIR` 和项目路径控制状态位置。Python 3.11+；`proxy`、`proxy-prod`、`ml`、`memory`、`vector`、`memory-stack`、`code`、`html`、`image`、`spreadsheet`、`relevance`、`otel`、`redis`、`tray`、`reports`、`evals` 等 extras 决定依赖。[CLI][proxycli] · [文件约定][paths] · [安装清单][pyproject] | host or operations |

## 代理协议与上下游

以下路径按协议归组。独立压缩、内容透传、鉴权或格式转换在实现中各有分支，支持某条路由不能推导出该路由支持所有变换。

| 协议族 | 请求入口和行为 | 归属 |
|---|---|---|
| Anthropic Messages | `/v1/messages`、Azure Foundry `/anthropic/v1/messages`、本机 oMLX `/omlx/v1/messages`、Factory 的 `/api/llm/a/v1/messages`；Factory 其他 `/api/…` 流量可透传。`/v1/messages/count_tokens`、`GET/HEAD /api/hello` 直通。支持流式和非流式、内容块/工具/思考块、cache control、beta headers。Anthropic 兼容上游也可单独覆盖地址与头。[路由挂载][pyroutes] · [声明表][specs] · [Anthropic handler][anth] | core / plugin |
| OpenAI Chat、模型、媒体 | `POST /v1/chat/completions`、Copilot `/chat/completions`、IBM Bob `/inference/v1/chat/completions` 进入聊天处理器；`GET /v1/models`、`/v1/models/{model_id}` 处理模型元数据。Embeddings、moderations、audio/transcriptions、audio/speech 走对应透传，`/v1/images/generations`、`/v1/images/edits` 有专门路由；图片生成与压缩输入图片是两个功能。`/{path:path}` 承接剩余请求。[声明表][specs] · [挂载和兜底][pyroutes] · [图片端点][imgwire] | core / plugin |
| OpenAI Responses 与 Codex | HTTP 根 `/v1/responses`、`/v1/codex/responses`、`/backend-api/responses`、`/backend-api/codex/responses`、`/responses`；前四个也有 WebSocket 和 GET/POST/DELETE 子路径。处理 Responses `input` 项、工具输出、长连接、SSE、Codex/ChatGPT 订阅与普通 API 目标。`/v1/live`、`/v1/codex/live`、`/backend-api/live`、`/backend-api/codex/live` 注册 Codex Live WebSocket；另有 `/v1/alpha/search` 兼容路由。[Responses 路径表][responses] · [Codex Live][live] · [挂载][pyroutes] | core / plugin |
| Google 原生与 Vertex | Gemini `/v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:countTokens`；列模型、模型详情、`:embedContent`、`:batchEmbedContents`、`cachedContents` 创建/查询/删除。Cloud Code CLI `/v1internal:streamGenerateContent` 与 `/v1/v1internal:streamGenerateContent`。Vertex 项目/地域/publisher/model 路径处理 Gemini generate、stream、count，以及 Anthropic `:rawPredict`、`:streamRawPredict`，部分允许省略版本。区分模型格式、上游主机和云凭据。[声明表][specs] · [路由挂载][pyroutes] · [目标选择][providers] | plugin |
| Bedrock、批处理 | Python 处理 `/model/{model_id:path}/invoke`、`/invoke-with-response-stream`，可设 region/profile/端点。OpenAI `/v1/batches` 创建/列举/查询/取消；Anthropic `/v1/messages/batches` 含结果下载；Gemini `:batchGenerateContent`、`/v1beta/batches/{batch_name}` 支持结果、取消和删除。批处理器维护请求 ID 与 CCR 上下文、处理按请求返回的结果。[挂载][pyroutes] · [批路由][specs] · [批结果处理][batch] | plugin / core |
| Rust 分界 | 原生 chat、Responses、可配置 Responses streaming、Conversations 列表/条目透传；Anthropic Messages 等由转发层识别活跃区。原生 Bedrock Invoke/Converse 及两类 stream 路径涉及 SigV4 和 AWS 凭据，须经开关或相应构建；原生 Vertex Anthropic 路径须开启并提供 ADC，默认限制上游为 Google HTTPS 域。Python 的 Gemini、Cloud Code、批次、MCP 与管理 API 不因此成为 Rust 原生端点。[Rust router][rproxy] · [CLI 和默认值][rconfig] · [活跃区函数][rlive] | core / plugin |
| 后端选择 | Python 默认 `--backend anthropic` 直连，另有 `bedrock`、`openrouter`、`litellm-<provider>`、`anyllm`/`anyllm-<provider>`。OpenAI 兼容端点可指向 DeepSeek、Together、OpenRouter、自建推理服务，模型元数据也含 Cohere、Google、LiteLLM 适配。直连协议、库级 `Provider` 和经 LiteLLM/any-llm 的供应商覆盖范围分别计算。企业 OAuth2 client-credentials 是独立扩展包。[运行注册][providers] · [上游适配文件][providerdir] · [OAuth2 插件][oauth] | plugin |
| 网关契约 | `POST /v1/compress` 可只返回优化结果，也可接带 `gateway` 能力块的整次请求，返回 provider `body`、`turn_id`、`route`、`obligations`、`headers`。网关负责真正访问模型，再用 `POST /v1/compress/response` 归还响应以结算用量、处理挂起的 CCR 再请求。支持 Chat、Messages、Responses，Gemini 与 Bedrock Converse 有原生消息视图。`create_app` 默认安装契约，可用 `HEADROOM_GATEWAY_CONTRACT=0` 关闭。Kong 等是调用这一契约的部署形式。[扩展注册][gateway] · [状态机][gatewayturn] · [原生视图][gatewaynative] | core / plugin |

## 变换、选择与会话状态

| 功能族 | 能力与变体 | 归属 |
|---|---|---|
| 检测与执行 | `TransformPipeline` 默认先走 `CacheAligner` 再到 `ContentRouter`；可替换 transform 列表。检测区分 JSON 对象数组、源码、搜索、构建日志、统一 diff、HTML、表格、配置、普通文本。混合文本可切块递归处理；密集单行、错误、已压缩标记、受保护读结果、排除工具、输入过小、无收益、超时或模型不可用各自影响决策。活跃区更新保留消息顺序，旧 `IntelligentContextManager`/`RollingWindow` 删历史阶段已退役。[管线][pipeline] · [检测][detect] · [分派][router] · [限制][limits] | DAG strategy |
| 注册表核对 | `CompressionStrategy` 全集为 `code_aware`、`smart_crusher`、`json_minifier`、`search`、`log`、`kompress`、`text`、`diff`、`html`、`tabular`、`config`、`mixed`、`passthrough`。内置 compressor descriptor/invoker 名为 `smart_crusher`、`kompress`、`code_aware`、`search`、`log`、`tabular`、`config`、`html`、`image`。`headroom.compressor` 扩展提供 descriptor、MIME 和调用接口，`--compressor` 参与筛选；枚举、注册、外部发现与运行选择各有独立代码。[枚举与内置表][router] · [插件契约][creg] · [CLI][proxycli] | plugin / DAG strategy |
| JSON 与确定性压缩 | SmartCrusher 识别重复 schema、稀有值、异常、边界和查询相关锚点，按冗余度、预算和工具偏置动态选择保留行；可压成列头与 CSV 行，嵌套 JSON 和混合块有独立处理。小对象等可只去空白或原样保留。`densify`、SDK `mode="agent"`、代理 `--lossless` 面向无 CCR 调用方，以可逆格式压缩、回解校验和无标记输出为主；避免把抽样结果当成独立可逆编码。[SmartCrusher][crusher] · [配置][config] · [无 CCR 变换][lossless] · [SDK][compress] | DAG strategy |
| 自然语言与相关性 | TextCrusher、Kompress v2 按块/按 token 保留关键信息。`target_ratio` 针对 Kompress；保护数字、标识符、路径、标签等。可关闭 ML、控制回退、预热/离线缓存、限时/限并发；本地支持 ONNX 和相应模型运行栈，显式 `HEADROOM_KOMPRESS_ENDPOINT` 可送远端推理，本地仍持有 CCR。`BM25Scorer`、`EmbeddingScorer`、`HybridScorer` 可用于相关度排序、预算与基于问题及工具参数的 KEEP/DROP 切分。模型与 API 令牌计数独立，Python 支持 tiktoken、Hugging Face、Mistral、估算器。[Kompress][kompress] · [远程推理][remote] · [相关性切分][relsplit] · [tokenizer][tok] | DAG strategy / plugin |
| 源码、搜索与补丁 | AST 压缩保留导入、签名、类型和异常分支，折叠函数体，docstring 可 full/first_line/remove。Python 枚举 Python、JS、TS、Go、Rust、Java、C、C++、Perl、C#、PHP、Bash/Shell；语法包可用性、解析验证和语言熔断决定实际路径。Rust `CodeLanguage` 枚举到 C/C++，另有 Unknown。代码感知在 Python proxy CLI 默认开，库和裸配置不共享这个默认。搜索压缩按文件/匹配分组保留代表结果，diff 按文件/hunk 保留修改和必要上下文，日志去重复、保留优先级与报错。`HEADROOM_INTERCEPT_ENABLED` 的 AST Read 拦截另受 rollout 控制。[Python 代码压缩][codepy] · [Rust 枚举][coders] · [算法目录][transforms] · [发布通道][rollout] | DAG strategy |
| 表格、配置、HTML、图片 | CSV/TSV、Markdown 表、固定宽度表转记录后进入结构化压缩；XLSX 通过 `compress_spreadsheet` 读取工作表。YAML/TOML/INI 分层压缩；HTML 提取正文、剔除模板噪声。图像按问题与内容选 `preserve`、`full_low`、`crop`、`transcode`，涉及细节级别、裁剪、缩放、瓦片、可选模型/OCR、解码保护，具体执行取决于依赖、provider 和路由。OpenAI 可调 `detail`，Anthropic/Gemini 可改尺寸。[表格等实现][transforms] · [图片实现][imageimpl] · [技术与适配表][image] | DAG strategy / plugin |
| Rust 变换架构 | Rust 核心的 `ReformatTransform`、`OffloadTransform`、`CompressionPipeline` builder 将重排、估计冗余和是否将原文存入 CCR 分开。重排实现为 `JsonMinifier`、`LogTemplate`。offload 模块导出 `JsonOffload`、`LogOffload`、`DiffOffload`、`DiffNoise`、`SearchOffload`、`ProseFieldOffload`。TOML 定义重排目标比、体积增长和回退阈值。代理按协议调用 `compress_anthropic_live_zone[_with_ccr]`、`compress_openai_chat_live_zone`、`compress_openai_responses_live_zone`，各入口自行选择实际组合。[管线契约][rpipe] · [导出表][offloads] · [阈值][rtoml] · [热路径][rlive] | core / DAG strategy |
| 可改写块、批处理与历史压缩器 | `CompressionUnit` 封装可变文本、来源、保护条件和路由结果，保留外围协议结构。`build_compression_batches` 把相容短块合并处理，按边界拆回并校验，失败保留输入。`compute_optimal_k` 用新增 bigram 覆盖的拐点估计抽样量，并处理 CJK。旧的 `UniversalCompressor` 仍留在 Python 源树，模块已标弃用，当前入口见 `ContentRouter`。[单元约束][units] · [分批与回填][batches] · [自适应保留量][sizer] · [历史模块说明][legacy] | DAG strategy |
| 历史、热前缀和重复 | `prepare_turn`/`finalize_turn` 对已发送前缀回放完全相同的内容，对新增区域压缩；网关 sidecar 与观察到 provider 回执的路径采用各自冻结策略。`CacheAligner` 只检测系统前缀中时间戳/UUID 等波动成分。Read 生命周期用文件被改写、被新 Read 取代等证据替换陈旧结果；跨轮相同片段可变为指向较早原文的引用。`read_maturation` 将新读暂存到文件静默后再压缩，受冻结模式限制。上下文保护器留出输出空间、避免压缩掩盖客户端自动整理阈值。[会话引擎][session] · [检测器][align] · [Read 与去重实现][transforms] · [窗口保护][guard] | core / DAG strategy |
| 系统块、工具与输出 | Anthropic 服务端 Tool Search 可延迟工具定义（相关路径默认启用），工具 schema 压缩、描述截短/删除可按策略控制。`HEADROOM_SYSTEM_COMPACT`、`HEADROOM_COLD_RECOMPACT`、`HEADROOM_THINKING_COMPACT` 分别对应显式系统块压缩、冷前缀重算、历史推理内容压缩，受模型/认证/缓存条件限制。输出侧 `HEADROOM_OUTPUT_SHAPER=1` 对 Messages/Chat/Responses 的适用回合追加简洁度指令；可固定级别、由历史学习或设置会话 holdout。输出节省是反事实估算，有对照组时可报告实测区间。[Anthropic handler][anth] · [系统块实现][syscomp] · [schema][toolcomp] · [输出设置与评估][readme] | DAG strategy |

## CCR、缓存、路由与记忆

| 功能族 | 对独立代理有意义的契约 | 归属 |
|---|---|---|
| CCR 回取 | 存下**原始**内容，压缩结果附哈希；会话/租户归属、TTL、存储容量及后端可用性决定能否回取。`POST /v1/retrieve`、`GET /v1/retrieve/{hash_key}`、`POST /v1/retrieve/tool_call`、`GET /v1/retrieve/stats`。工具定义针对 provider 序列化，`HEADROOM_CCR_TOOL_INJECTION=eager/lazy` 默认 eager；可选系统说明、行内解标、关闭回取工具或关闭响应处理。代理可捕获回取调用、取原文、补回 tool result 并重发；流式回合还受缓冲与协议支持限制。跨轮 tracker 按新查询主动展开相关哈希。多请求 batch 有独立上下文。[端点][server] · [工具注入][ccrinj] · [响应和流][ccrresp] · [跨轮跟踪][ccrctx] | core / DAG strategy |
| CCR 存储与反馈 | Python 全局 `get_compression_store()` 默认 SQLite，直接 `CompressionStore()` 默认为内存。显式 `HEADROOM_CCR_BACKEND` 可选 memory、SQLite、Redis；MongoDB 等走 `headroom.ccr_backend` 外部 entry point。Rust 另有 `InMemoryCcrStore`、`SqliteCcrStore`、feature-gated Redis。记录压缩/检索事件、字段线索、策略检索率，产生逐工具压缩建议；TOIN 聚合工具签名、租户、认证模式、模型族的观测，支持导入/导出、查看 pattern。观测数据、原始 CCR 内容、可重用压缩结果分别有存储入口。[Python 后端规则][ccrstore] · [Rust 后端][rstore] · [本地反馈][feedback] · [TOIN][toin] | core / plugin |
| 提示缓存与结果缓存 | `CacheOptimizerRegistry` 允许按 provider 注册优化器。`CacheStrategy` 有 `prefix_stabilization`（OpenAI 前缀）、`explicit_breakpoints`（Anthropic cache_control）、`cached_content`（Google 缓存资源）、`none`；监测命中、前缀长度、动态段与 TTL 经济性。SDK `SemanticCache` 支持精确/可选 embedding 相似查询、命名空间、TTL/LRU；Python 代理同名缓存按规范化消息哈希缓存可重放结果，拒绝错误体。另有压缩结果缓存、会话热点、`HEADROOM_COMPRESS_SESSION_STORE` 多副本共享状态、Redis backend 和 session affinity。`headroom-cache-ttl` 用观察数据估算有效窗口。[缓存策略与实现][cachedir] · [SDK 语义缓存][sem] · [代理缓存][proxysem] · [共享会话][sharedsessions] | core / plugin |
| 请求路由、成本与配额 | `HEADROOM_MODEL_ROUTER_ENABLED`、`HEADROOM_MODEL_ROUTES`、`HEADROOM_MODEL_ROUTER_LOG_ONLY` 支持关闭（默认）、只记决策、改写 model；有序规则按输入大小、来源模型、是否带工具等条件首匹配。扩展可通过 `request.state.headroom_route` 发布 `RouteAdvice` 指定 provider 及模型。另有按认证/订阅和 cache read/write 成本约束压缩、项目归属、成本账本、预算时段/估算值 count-ignore-block、RPM/TPM、重试、订阅窗口及 Codex/Copilot 额度跟踪。[模型路由][modelroute] · [跨提供方建议][advice] · [成本策略][costpolicy] · [代理选项][proxycli] · [订阅][subscriptions] | core / DAG strategy |
| 多层长期记忆 | 显式 `--memory` 或 Python `with_memory`。`HierarchicalMemory` 支持 `user/session/agent/turn` 生命周期、保存、批量、过滤、全文/混合检索、更新、取代关系和历史、删除与范围清理。与数据库放置 `--memory-storage project/user/global` 是不同维度。可选在请求中注入相关记忆、暴露工具、从流量提取事实、实体关系与去重。底层 local、Mem0 适配和相应 Qdrant 设置有独立依赖。`memory_save/search/update/delete/list` 可供包装器使用；独立 memory MCP 仅注册 `memory_search`、`memory_save`。[记忆 API][memorycore] · [代理配置][proxymodel] · [后端与适配][memorydir] · [MCP 工具][memmcp] | core / plugin |
| 检索与持久化 | `MemoryConfig` 默认 SQLite、FTS5、`auto` 向量索引（可用则 sqlite_vec，否则 HNSW），嵌入选 `local`（该配置类默认）、`onnx`、`openai`、`ollama`。外部 store/vector/text 走 `headroom.memory_store`、`headroom.memory_vector`、`headroom.memory_text`。可用图索引、实体与关系、缓存、分层提升。Markdown bridge 辨认 Claude Code、ChatGPT、generic 或 auto，做分节、哈希去重、导入导出；另有 Claude Code/Codex 同步适配和 Claude/Codex/Cursor/generic writer。`SharedContext.put/get/get_entry/keys/stats/clear` 是带原文、压缩版本和 TTL 的多代理交接 API。请求指标另有 JSONL/SQLite 与可注册的存储后端。[记忆配置][memcfg] · [桥与适配目录][memorydir] · [共享上下文][shared] · [指标存储][storage] | plugin / core |

## MCP、客户端与插件

| 接入方式 | 具体入口、目标与差异 | 归属 |
|---|---|---|
| CCR MCP | `headroom mcp serve` 默认 stdio，也可 `--transport http --path /mcp`（Streamable HTTP）。工具为 `headroom_compress(content)`、`headroom_retrieve(hash)`、`headroom_stats()`；`HEADROOM_MCP_READ` 打开 `headroom_read(file_path, fresh, …)`，首次读原文、重复读返回标记，并限制根目录。`--proxy-url` 指向对应 CCR 库，旧 `--direct` 已弃用。`mcp install/uninstall/reconcile/status` 管理宿主注册、冲突与安装台账；registrar 有 Claude、Codex、Grok、OpenCode、Antigravity。普通 MCP 上游工具包装另有压缩结果与统计接口。[工具定义][mcp] · [MCP CLI][mcpcli] · [注册器][mcpreg] · [框架导出][integrations] | plugin / host or operations |
| `wrap` 目标 | 命令注册覆盖 `claude`、`codex`、`copilot`、`vscode`（Copilot）、`vscode-claude`、`cursor`、`aider`、`vibe`、`kimi`、`grok`、`grok-build`、`antigravity`、`cline`、`continue`、`hermes`、`openclaw`、`opencode`、`omp`、`droid`、`zcode`；声明注册补 `goose`、`openhands`、`bob`、`openclaude`。可采用只改子进程环境、写宿主配置、装 MCP、注入 provider config、启动/复用代理或打印 URL 供手工设置等不同方式。Cursor/ZCode 有设置页步骤，Factory Droid 只对相应 Anthropic 模型回合做压缩；Cortex Code 在 README 为库接入。`unwrap` 仅针对有相应撤销处理的目标，临时环境无需撤销。Claude 支持可选 `--memory`、`--code-graph`、`--1m`、`--tool-search`；订阅登录与 HTTP base URL 分开处理。[命令注册][wrap] · [声明目标][wrapreg] · [兼容表][readme] | plugin / host or operations |
| 持久安装和恢复 | `install apply/status/start/stop/restart/remove/agent run/agent ensure`，`deploy`，`init claude/copilot/codex/openclaw/hook ensure`。preset 为 `persistent-service`、`persistent-task`、`persistent-docker`；runtime 为 Python/Docker，scope 为 provider/user/system，按目标选择启动环境、配置变更、备份与回退。平台可用 launchd、systemd、定时任务或 Windows Task Scheduler，Docker 启动脚本的能力单列。环境 builder 覆盖 Aider、Antigravity、Claude、Codex、Copilot、Cortex Code、Cursor、Grok、Grok Build、OpenCode；配置范围 handler 为 Claude、Codex、OpenClaw、OpenCode。`recover codex` 迁移/修复对话可见性，`copilot-auth login/status` 管理订阅凭据。[安装模型][installmodels] · [目标注册][installreg] · [安装 CLI][installcli] · [平台覆盖矩阵][platform] | host or operations |
| 框架适配 | Python 的 LangChain/LangGraph 支持模型、Runnable、callback/history、RAG document compressor、工具包装、流式 metrics 与 LangSmith；LiteLLM callback、Agno model/pre/post hooks、CrewAI/AutoGen 工具包装、Strands model/HookProvider/`HeadroomBundle`、MCP 客户端/代理包装、ASGI/FastAPI `CompressionMiddleware` 均有各自入口。共享上下文文档还给出 OpenAI Agents SDK 等工作流示例；示例接入和已打包适配器分别核对。[框架导出与目录][intdir] · [Strands 接口][strands] · [多代理示例][sharedguide] | plugin |
| 宿主包与技能 | `plugins/openclaw` 是 ContextEngine 插件，含代理启动/重试与 Codex 路由选项；`plugins/opencode` 含 provider 配置及原生拦截插件；`plugins/hermes` 提供原生 `headroom_retrieve`。`headroom-agent-hooks` 用 `SessionStart`/`PreToolUse` 确认代理就绪，`headroom-snip` 在 Claude Code 可视化每次压缩，`headroom-skill` 及 `skills/headroom/SKILL.md` 提供安装/选型指导，`headroom-oauth2` 提供上游认证。`--code-graph` 用外部 `codebase-memory-mcp` watcher；Serena 集成另有 MCP 安装/协调支持。[插件目录][plugins] · [技能][skill] · [hooks][hookdoc] · [图 watcher][graph] | plugin / host or operations |
| 可编程扩展 | `CompressionHooks` 和 `headroom.pipeline_extension` 是不同接口；后者显式选择已安装扩展，12 个阶段为 `setup`、`pre_start`、`post_start`、`input_received`、`input_cached`、`input_routed`、`input_compressed`、`input_remembered`、`pre_send`、`post_send`、`response_received`、`outcome_observed`。另有 `headroom.proxy_extension`、CLI 扩展、压缩器、后端及 `headroom.learn_plugin` 注册，分别决定是否发现及启用。扩展能实施认证/路由的部分以具体 contract 为准。[pipeline 注册][stages] · [proxy 注册][extensions] · [CLI 注册][cliext] · [学习插件][learnreg] | core / plugin |

## 运维、学习与评测

| 功能族 | 能力与可核对入口 | 归属 |
|---|---|---|
| 健康、配置、运维 HTTP | Python `/livez`、`/readyz`、`/health`、`/admin/upstream`、`POST /admin/runtime-env`、`/debug/tasks`、`/debug/ws-sessions`、`/debug/warmup`、`/debug/memory`、`/cache/clear`。UI `/dashboard`、`/dashboard/static`、`/dashboard/settings`；`/settings/schema`、GET/POST `/settings`、`/settings/apply`。绑定策略、代理 token、回环管理、外部上游信任、请求体限制、HTTP 代理/系统 CA、UDS、多 worker、重试/超时、积压和暖机有独立控制。Rust 对应 `/healthz`、`/healthz/upstream`、`/rollout/status`、`/metrics`，启用 stats 后有 `/stats`、`/stats/timeseries`、`/stats/events`、`/dashboard`。[Python server][server] · [启动选项][proxycli] · [安全模型][security] · [Rust router][rproxy] | host or operations |
| 效果、配额和诊断 | `/stats`、`/stats-lifetime`、`/stats-history`、`/stats/reset`、`/transformations/feed`、`/subscription-window`、`/quota`、`/metrics`、`POST /v1/usage`；`/v1/feedback[/{tool_name}]`、`/v1/telemetry` 及 export/import/tools/指定 signature、`/v1/toin/stats`、`patterns`、`pattern/{hash_prefix}`。按请求、会话、项目、模型、供应商观察输入/缓存/输出、费用、估算和反馈；`inspect` 结合 `--log-messages` 对比改写前后，`perf` 输出 text/json/csv。Prometheus、OpenTelemetry 指标和 traces、Langfuse/OTLP，以及 Grafana 示例可另接。`HEADROOM_TELEMETRY` 的本地聚合默认关闭；匿名上传 beacon 单独默认开启，受 `HEADROOM_BEACON=off`、`DO_NOT_TRACK`、离线等条件约束。[端点][server] · [指标/追踪][obs] · [beacon 判定][beacon] · [检查命令][inspect] | host or operations |
| 历史学习 | `headroom learn` 读取失败会话、重复纠错和循环；内置 Claude、Codex、Gemini、Grok、OpenCode 扫描器，支持项目/全局选择、预览和 `--apply`，默认写 `CLAUDE.local.md`，可选 agent 对应规则文件。`learn --verbosity` 推断简洁度，`--llm-judge` 可选。代理 `--learn`/`--min-evidence` 的流量学习与一次性 CLI 扫历史是不同入口。潜在改善须用新会话验证。[学习实现][learndir] · [参数和写入][learncli] · [输出评估][readme] | DAG strategy / host or operations |
| CLI 命令索引 | 启动部署 `proxy`、`dashboard`、`wrap`、`unwrap`、`init`、`install`、`deploy`、`mcp`、`tray`、`update`；诊断 `doctor`、`inspect`、`audit-reads`、`perf`、`savings`、`output-savings`、`agent-savings`、`telemetry`、`verify-hf-cache`、`rollout status`、`capture network-diff`、`recover codex`、`copilot-auth`；分析 `learn`、`evals`；记忆 `memory list/show/stats/edit/repair-supersession/delete/prune/purge/reindex/export/import`（依赖可用性影响注册）。外部工具 `sg` (ast-grep)、`diff` (difftastic)、`loc` (scc)，`tools list/doctor/install` 管理有平台与 SHA-256 固定的工具包，另含 codebase-memory-mcp。独立脚本名 `headroom-cache-ttl`。[主命令表][cli] · [子命令目录][clidir] · [工具清单][tools] · [包脚本][pyproject] | host or operations |
| Bench、eval、回归 | `python -m headroom.evals` 有分层套件、可列数据集、无模型 compression-only、before/after、LLM judge、报告和 CI 回归判定。覆盖 `hotpotqa`、`natural_questions`、`triviaqa`、`msmarco`、`squad`、`bfcl`、`toolbench`、`tool_outputs`、`longbench`、`narrativeqa`、`codesearchnet`、`humaneval` 等。`headroom evals memory/memory-v2`（兼容命令 `memory-eval`、`memory-eval-v2`）以 LoCoMo 测检索和模型自主保存/查找，另有 `probes` 真实会话保留率、`adversarial` 鲁棒性网格。`benchmarks` 还有 CCR 回取/过期、前缀缓存、模式与场景、国际化、延迟/成本/最坏情形。Rust 有 Criterion、`headroom-parity`/`parity-run`、本地 `headroom-simulators`。README 的四个代理用例所报输入节省 21%–57% 是上游特定样本结果。[套件][evals] · [评测命令][evalcli] · [基准目录][bench] · [workspace][workspace] · [原始结果][readme] | host or operations |
| 发布和证据边界 | `stable`（默认）、`beta`、`canary`、`dev` 是已安装产物的行为通道。该提交四个注册开关为 stable 可选 `proxy_output_shaper`、`bedrock_openai_prompt_caching`，beta 可选 `read_maturation`，canary 可选 `tool_result_interceptors`。可查看决策原因、显式开关和来源。Linux/macOS/Windows 有单列的 covered/partial/gap/blocked 矩阵；不从 README 的兼容勾号推导平台、订阅认证、流式和压缩的全面等价。Teams/Enterprise 宣传、`REALIGNMENT` 与设计提案、试验脚本和宿主第三方插件不能单独证明 OSS 默认功能。[通道与注册表][rollout] · [平台证据][platform] · [能力限制][limits] | host or operations |

[readme]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/README.md
[pyproject]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/pyproject.toml
[npm]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/sdk/typescript/package.json
[workspace]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/Cargo.toml
[pyapi]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/__init__.py
[compress]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/compress.py
[client]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/client.py
[config]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/config.py
[profiles]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/agent_savings.py
[proxycli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/proxy.py
[proxymodel]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/models.py
[rcore]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/lib.rs
[rcargo]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/Cargo.toml
[rconfig]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-proxy/src/config.rs
[rmain]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-proxy/src/main.rs
[rproxy]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-proxy/src/proxy.rs
[pyo3]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-py/src/lib.rs
[crusher]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/smart_crusher.py
[ts]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/sdk/typescript/src/index.ts
[tsclient]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/sdk/typescript/src/client.ts
[paths]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/filesystem-contract.mdx
[pyroutes]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/proxy_routes.py
[specs]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/route_specs.py
[anth]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/handlers/anthropic.py
[imgwire]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/openai_images.py
[responses]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/openai_responses.py
[live]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/codex/live.py
[providers]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/registry.py
[batch]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/ccr/batch_processor.py
[providerdir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers
[oauth]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/plugins/headroom-oauth2/README.md
[gateway]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/gateway_extension.py
[gatewayturn]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/gateway_turn.py
[gatewaynative]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/gateway_native.py
[pipeline]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/pipeline.py
[detect]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/content_detector.py
[router]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/content_router.py
[limits]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/limitations.mdx
[creg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/compressor_registry.py
[lossless]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/lossless_compaction.py
[kompress]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/kompress_compressor.py
[remote]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/kompress_remote.py
[relsplit]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/relevance_split.py
[tok]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/tokenizers
[codepy]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/code_compressor.py
[coders]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/transforms/code_compressor.rs
[transforms]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms
[imageimpl]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/image
[image]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/image-compression.mdx
[rpipe]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/transforms/pipeline/mod.rs
[rtoml]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/config/pipeline.toml
[offloads]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/transforms/pipeline/offloads/mod.rs
[units]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/compression_units.py
[batches]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/compression_batches.py
[sizer]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/adaptive_sizer.py
[legacy]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/compression/universal.py
[rlive]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/transforms/live_zone.rs
[session]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/session_engine.py
[align]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/cache_aligner.py
[guard]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/context_guard.py
[syscomp]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/system_compaction.py
[toolcomp]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/tool_schema_compaction.py
[server]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/server.py
[ccrinj]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/ccr/tool_injection.py
[ccrresp]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/ccr/response_handler.py
[ccrctx]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/ccr/context_tracker.py
[ccrstore]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cache/backends/__init__.py
[rstore]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/crates/headroom-core/src/ccr/backends/mod.rs
[feedback]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cache/compression_feedback.py
[toin]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/telemetry/toin.py
[cachedir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cache
[sem]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cache/semantic.py
[proxysem]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/semantic_cache.py
[sharedsessions]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cache/shared_sessions.py
[modelroute]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/model_router.py
[advice]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/route_advice.py
[costpolicy]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/transforms/compression_policy.py
[subscriptions]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/subscription
[memorycore]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/memory/core.py
[memorydir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/memory
[memmcp]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/memory/mcp_server.py
[memcfg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/memory/config.py
[shared]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/shared_context.py
[storage]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/storage
[mcp]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/ccr/mcp_server.py
[mcpcli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/mcp.py
[mcpreg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/mcp_registry/__init__.py
[integrations]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/integrations/__init__.py
[wrap]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/wrap.py
[wrapreg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/wrap_registry.py
[installmodels]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/install/models.py
[installreg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/providers/install_registry.py
[installcli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/install.py
[platform]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/platform-feature-matrix.json
[intdir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/integrations
[strands]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/integrations/strands/__init__.py
[sharedguide]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/shared-context.mdx
[plugins]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/plugins
[skill]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/skills/headroom/SKILL.md
[hookdoc]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/agent-hooks.mdx
[graph]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/graph/watcher.py
[stages]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/pipeline.py
[extensions]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/proxy/extensions.py
[cliext]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/extensions.py
[learnreg]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/learn/registry.py
[security]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/docs/content/docs/security-model.mdx
[obs]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/observability
[beacon]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/telemetry/beacon.py
[inspect]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/inspect.py
[learndir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/learn
[learncli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/learn.py
[cli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/main.py
[clidir]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli
[tools]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/tools.json
[evals]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/evals/README.md
[evalcli]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/cli/evals.py
[bench]: https://github.com/headroomlabs-ai/headroom/tree/6a50f22cb38df8a57ff628db6540a54932bb786e/benchmarks
[rollout]: https://github.com/headroomlabs-ai/headroom/blob/6a50f22cb38df8a57ff628db6540a54932bb786e/headroom/rollout.py
