# Bili Context 能力目录

本文盘点 `982945902/billion-context` 的固定提交 `d0757270d4f0fbf3ef12f902d3a74023480dd516`，供 Foldport（折津）规划独立 Go 代理。表中「归属」表示这些能力适合放在 Go 系统的哪一层。所有命令、默认值和运行条件均指该参考提交。根包声明 `billion-context@0.1.216`、Node ≥ 20，仓内内核声明 `acp-kernel@0.0.211`。依据为源码静态盘点，未启动各宿主、代理、数据库或外部模型验证互操作性。[固定源码][tree] · [根 README][readme] · [发布入口][pkg] · [架构索引][arch]

| 归属 | 责任与边界 |
|---|---|
| 核心（core） | 接收和转发协议、识别会话与消息、记住原文和提交状态、兑现已发出的恢复引用。 |
| 插件（plugin） | 面向模型或宿主注册工具、协议适配、可替换检索器、提示包和出站变换。 |
| DAG 策略 | 单轮按条件执行的折叠、保护、存储、裁剪、恢复与预算决策。参考实现使用有序节点及条件分支，这一归类仅描述在 Foldport 中的候选位置。 |
| 宿主／运维（host/operations） | 客户端进程与接入、磁盘和凭据、TLS、后台升级、灰度、诊断、管理面板及人工恢复。 |

## 1. 从客户端请求到模型响应

| 能力族 | 实际入口、行为和适用范围 | 归属与依据 |
|---|---|---|
| 独立服务和接入姿态 | `bili`、`bili-proxy` 指向同一 CLI。`bili start` 默认 `127.0.0.1:8787`，支持 Docker 和远程客户端；launcher 负责起代理、接入客户端、退出清理；native 安装可按宿主启动自己的代理或连接已有代理；`pi-inline`、`opencode-inline` 将引擎装进宿主进程。其余客户端可修改模型 base URL，或经选定域名的证书 MITM 接入。 | 宿主／运维。[包入口][pkg] · [CLI][cli] · [运行姿态][lanes] |
| 显式路由和传输 | `/bili/<绝对上游 URL>` 保留路径与查询；`/bili/<protocol>/<URL>` 显式选协议；没有目标主机的请求走 `upstream`。路由可按提供商、路径前缀和模型匹配，可指定 `passthrough`、`direct`、上游正向代理／直连和自定义端点。CONNECT 仅对允许的目的地解密，其余可作盲隧道；主机白名单和 CA 信任由宿主适配。管理端点独立分流。 | 核心＋宿主／运维。[路由配置][cfg] · [MITM][mitm] · [launcher][launcher] |
| 四种模型协议 | Anthropic Messages（`/v1/messages`）、OpenAI Chat Completions（`/v1/chat/completions`）、OpenAI Responses（`/v1/responses`）及 Google Gemini `generateContent`／`streamGenerateContent`。分别处理工具调用、配对结果、消息角色、多模态、用量、流式事件及非流式响应；共用规范消息与压缩循环。在支持的通道保留提供商专有字段和签名推理块。 | 核心＋协议插件。[请求入口][handle] · [编解码][wire] · [请求与响应管线][pipeline] |
| 特殊封装与连接 | `modelEndpointPatterns` 可将非标准路径声明为四类模型 wire 或 `commandcode`；后者用自己的信封解包、映射、回包，未声明的未知端点走透传。Responses 提供 WebSocket 桥、流式转发及宿主 native WS 拦截；完整重发、带 `previous_response_id` 的续接和增量边界分别处理。`wsDeltaContinuation` 等能力受灰度、存储和请求形态限制。支持 Google Cloud Code 包装、显式标记 Anthropic Vertex 路径，不能仅凭 HTTP 路径推定协议。 | 核心＋插件。[端点匹配][endpoints] · [CommandCode 契约][cmdwire] · [Responses WS][ws] · [配置][cfg] |
| 代理执行或宿主执行 | 纯代理注入工具和提示、拦截压缩工具调用，在服务器端执行并重发上游，使同一回合继续；插件模式从 manifest 注册宿主原生工具，宿主审核和执行工具循环、上报会话身份，代理持有折叠状态。两者通过头和会话绑定避免双重注入。宿主缺少可调用工具时允许请求服务器代理执行；显式旁路、链式代理 first-processor-wins、侧请求可绕开改写。 | 核心＋插件。[协作协议][protocol] · [请求分诊][handle] · [管线][pipeline] |
| 稳定字节和故障恢复 | 请求体大小与内容编码预算、上游首字节／空闲／总时限、取消和连接管理；请求过大、图像负载、上下文溢出、异常结束等情况有分协议恢复。允许在有证据的情况下重新发起尚未产出内容的流；已对客户端输出的前缀约束重试。可选 `fakeCompletion`、`compress.degenerateRetry`、`compat`、`resign`，分别覆盖失败转可重试提示、退化回合重试、提供商差异、修改后按路由重新签名。日志和错误响应记录实际失败出口。 | 核心＋DAG 策略。[执行管线][pipeline] · [恢复配置][cfg] · [本 fork 的重试变更][jretry] |

## 2. 折叠、档案和按需恢复

一次折叠将一段已经用完的消息换成较短摘要。模型仍能通过 `mNNNNN` 指向原消息，通过 `bN` 指向摘要块。一次压缩可以覆盖多个区间。上游保存引用、覆盖关系、子块和可恢复原文，后续请求只渲染当前有效视图。[内核 API][kernel] · [区间投影][projection] · [工具定义][tools]

| 能力族 | 行为、选项和边界 | 归属与依据 |
|---|---|---|
| 分层摘要 | T1 摘要原消息，T2 蒸馏已有 T1，T3 再蒸馏。支持按区间、按层、批量多段、可选主题、上层摘要和下钻；校验可见性、覆盖范围、非空、最短／最长、净节省等。失效引用、工具调用和结果的配对、受保护消息、最近工作集和多模态边界参与投影。`compress.reconcile` 默认 `repair`，也可选 `warn`、`off`，用证据重新对齐被改写或重新序列化的历史。 | 核心＋DAG 策略。[折叠与区间][projection] · [折叠实现][fold] · [状态修复][reconcile] |
| 调用格式与提交限制 | SDK 的 `CompressCall` 包含 `mode: "range" 或 "message"` 和 `ranges[]`，当前模型函数 schema 使用单一 `content` 字符串，可在其中一次描述多个区间；兼容解析器另能读旧格式。分层蒸馏和单消息区间都沿同一组引用提交。`compress.requireNudge`、`compress.requireRecommendation` 默认均关；前者可限定在提示实际送达之后的 20 个模型轮次内提交，后者可要求压缩范围属于当前建议集。内核按成功折叠的存活次数将块的 generation 标为 `old`，默认 5 次。 | 核心＋DAG 策略。[内核类型][ktypes] · [函数与解析][tools] · [存活计数][survival] · [代理设置][cfg] |
| 压缩时机与预算 | `processTurn` 分配引用、对齐块、裁剪、计算可折区间、注入 nudge、紧急截断并渲染；保护最近 3 条和 5,000 token 为内核默认。按使用率、首次折叠门槛、增长基线、各层 token 量、计数及压力触发，成功折叠重置基线；内核增长步默认 50,000 token，压力参考依赖有效窗口。`compress.modelContextLimit` 可设绝对值或比例，`maxContextLimit` 是提示阈值。支持 soft／strong、按工具/最近计划/用户文本保护、价格与收益筛选、无有效区间时抑制提示、紧急溢出保护。`nudgeModelDecided` 可让侧调用对 T1 时机和范围给建议，默认关。 | DAG 策略。[内核缺省值][kconfig] · [代理设置与优先级][cfg] · [时机裁决][decide] |
| 折叠载体和标记 | wire 原生工具为默认；`compressProtocol: "marker"` 可用文本触发。Responses 文本解析器明确识别 `compress`、`acp_status`、`search_context`、`decompress` 四类，如 `<acp_compress>…</acp_compress>`。代理可用 `acp_summary` 承载摘要。`<acp …>mNNNNN</acp>` 是可寻址历史标签；`renderTags` 支持 `all`、`text-only`、`none`。回流时区分原始、渲染、状态、标题阶段，剥离本系统标记、重复 nudge 及伪造确认，保护工具参数和签名内容。 | 核心＋协议插件。[文本触发器][surface] · [标记清单][markers] · [渲染与回流][pipeline] |
| Responses 混合模式 | `prepare-responses` 还支持 hybrid，`compress` 使用文本标记，`decompress`、`search_context`、`acp_status`、`acp_cache` 声明为真实函数；启用块操作时另行注入。兼容解析器能识别某种标记，并不表示每种客户端都向模型展示该标记。 | 协议插件。[只读函数集合][tools] · [Responses 装配][rprepare] |
| 查找、展开与恢复 | `search_context` 可按摘要／原文线索检索。内核内建 `substring`、`bm25`、`fuzzy`、`hybrid`，检索 SDK 默认 `hybrid`；语义检索须提供 embedding 并使用异步入口。`compress.search.planAware` 默认关，可依据最近用户任务和计划快照重排。`decompress` 可展开一层或递归到原文，`toFile` 将结果交给宿主文件；有可投递通道的 CCR 会话允许 `startId`／`endId` 精确子范围。图片支持 `imageRef: "list"` 和按 ref 恢复原像素。 | 核心＋插件。[搜索注册][search] · [语义扩展][semantic] · [恢复工具变体][surface] |
| 原文转存 CCR | 显式 `compress.ccr.enabled: true`，默认原样保留。符合阈值的工具结果进入会话级内容寻址存储；按哈希去重、保留稳定预览占位和原调用配对。`acp_retrieve` 返回相应原文；超过内联限额的内容由宿主导出到文件。内核 `minToolTokens` 默认 4,000，名称、排除工具、预览长度可配。代理模式可按路由／模型覆盖；插件模式以全局 manifest 对齐，通常支持 Anthropic／Chat；Codex Responses 不发不可取回的占位符，OMP Responses 的特例见第 5 节。配置文档仍有「代理默认开」的旧行，此处采用实际合并和请求门控。 | 核心＋DAG 策略。[设置合并][settings] · [请求门控][ccrgate] · [内容存储][ccr] |
| 工具结果即时摘要和预处理 | `compress.absorb.enabled` 默认关。启用后，代理 `mediaOnly` 默认只选带图像的工具结果，设 `false` 才扩至一般大文本。`absorb` 让模型写短摘要，随后隐藏原工具对。内核 `crush` 要求同时启用 absorb 和 crush，先运行 `json-fold`（保留 JSON 值）、`code-trim`（删部分注释／文档字符串）、`log-select`（选择日志、保留不同错误行）。可注册、替换或禁用策略，收益不足或失败时继续选用其他策略。CCR 已转存的结果跳过 absorb。 | DAG 策略＋插件。[内核策略与注册][kernel] · [内核缺省值][kconfig] · [代理合并][settings] |
| 块与规则的生命周期 | `compress.blockOps.enabled` 默认关。`acp_retire` 将块移出常驻上下文，仍可定位；`acp_restore` 重新常驻；`acp_rewrite` 原地改摘要并保留上一个版本。`compress.rules` 默认关，开启后 `acp_rule` 可新增、列出、逐个删除或清空会话提醒。规则要和摘要一起跨回合恢复。 | 核心＋插件。[manifest][manifest] · [块操作][blockops] · [规则执行][rules] |
| 外接摘要模型 | `compress.externalSummary.enabled` 默认关。启用后从 `providers` 配方引用有序 `provider/model` 链，支持四种协议、凭据引用、逐目标与总预算、并发队列、瞬态错误和后备目标。模型提交的摘要可作 hint；真正采用服务生成且通过验证的结果。`autoFold` 可在转发前按目标 token 数自动分段折叠；达到收益门槛才启动，再无进展时退避。代理报告参考提供商的后备来源、成功目标、失败或超时。 | DAG 策略＋宿主／运维。[配置与执行约束][summarycfg] · [摘要调度][summary] |
| 多模态、推理和出站优化 | token 预算按文字与图像分别估算，图像计费支持 `pixels`／`bytes` 及上限。默认开启 `imageRescale`，只重编码出站副本，磁盘保留原图；`acp_read_original_image` 在能交回图片的通道上可取原始分辨率。HTTP／WS 超过预算可优先移除旧图。`compress.reasoning` 处理已闭合压缩调用之前的推理冗余；可选 `reasoningGuard` 限制无进展的继续轮数、`outputSteering` 调节输出冗长程度／推理努力。`egressTransforms[]` 可按优先级、URL 前缀及提供商装载 ESM 模块，覆盖首次、重试、循环请求，默认空，可热重载。内核 `registerMessageFilter` 则在消息层注册 `keep`、`modify`、`drop` 过滤器，可限定只保留最近一次匹配。 | DAG 策略＋插件。[图像处理][image] · [出站变换][egressplugins] · [消息过滤接口][filters] · [协议与配置限制][cfg] |

## 3. 身份、提交和存储

| 能力族 | 可依赖的行为及限制 | 归属与依据 |
|---|---|---|
| 会话识别与消息身份 | `x-acp-session` 可配置；优先使用可验证的宿主会话 ID、插件 conversation、宿主 thread 元数据。匿名流量通过 `pfa-*` 的前缀亲和匹配；子代理、persona、侧请求有单独规则，避免把父子或不同会话的摘要串用。宿主 msgid 优先，其次顺序和逐位置内容验证；稳定显示 ref 与正文哈希分开保存。剪枝、编辑、同位置重编码、换模型和旧历史重放不能把旧 ref 悄悄绑给另一条消息。 | 核心。[会话和消息身份][identity] · [各宿主 ID 渠道][channels] · [解析器][resolve] |
| 分叉、恢复与接班 | 插件 `GET /__bili/plugin/snapshot` 提供 parent revision、有序消息、order hash；`POST /__bili/plugin/fork` 支持 v1/v2。v2 对分叉点、顺序、版本和幂等键进行验证，继承可证明的公共前缀；切穿已有块时展开，返回 `exact`、`expanded` 或带 `drifted` 的结果。另有宿主 fork adoption、resume inheritance、原地压缩报告、父子命名空间、标题/会话名、跨进程重载和已压缩上下文接班。不同宿主提供的证据各异。 | 核心＋宿主插件。[快照及 fork 执行][fork] · [会话判定][resolution] · [接入限制][clients] |
| 原生 compaction 接管 | `codexCompact` 默认 `intercept`，覆盖显式触发项、`/responses/compact` 及可识别的内联模板，可选 `pass` 交上游执行。dsh 宿主自动压缩由禁用装置与请求保护处理。Pi／OMP 依据当前 provider 的代理路由证据决定是否接管。派生会话无本地命中时，恢复路径可沿 `derivedFrom` 只读向上查最多 8 层。 | 核心＋宿主插件。[宿主配置][cfg] · [dsh 保护][dshgate] · [派生会话恢复][drecall] |
| 每轮同步、提交与重试 | 全量重发是回退路径；经能力/灰度允许可用宿主 ID 差量、确认、水位、尾 ID、服务端权威历史重建。水位命中时只解析新增部分；切换、未命中或失步时回退全量并重新建立水位。统一存储可将出站历史编码为每会话可追加 I/D/U 操作日志，按 `op_seq` 提交、重放、恢复或截断；插入记录的 `log_seq` 表示消息序号。进站写入、水位和出站日志归属各异，不能从转发成功推断某个存储提交已经完成。 | 核心＋DAG 策略。[快路径][fast] · [出站日志][egressdb] · [持久化入口][persist] |
| 后端及迁移 | 代理 `StateStore` 负责落盘，默认统一 SQLite `index.db`。`storage.unified` 可选 `legacy`、`shadow`、`full`、`sqlite`，分别覆盖旧信封、双写核对、统一库优先读取及纯 SQLite；`storage.jsonWriter` 控制信封。保存会话、消息、块、引用、失效引用、CCR 内容、媒体、KV、检查点及会话关系；支持 CAS 引用计数、状态水合、入站增量、校验与异常回退。可按配置使用 MySQL 8 的异步后端（`mysql2/promise`、DSN）；同步读及部分 SQLite 专用能力有边界。旧架构图仍把 MySQL 称作测试镜像，本提交具有真实工厂和写入路径。 | 核心＋宿主／运维。[DDL][schema] · [后端工厂][backend] · [数据路径][persist] · [存储选项][cfg] |
| 副本、轮换与运维恢复 | `POST /__bili/replicas` 创建可恢复检查点，支持列表、详情、恢复和删除，要求可用的统一存储。`sessions archive/restore` 按会话写归档日志，保留身份并释放共享引用。`sessions rm` 删除，`foreign-blocks` 可查找、可逆处理旧错误覆盖。`storage gc` 可预览、按年龄归档（默认 365 天）、回收无引用内容并缩库。`storage backup` 在线取得一致快照，`storage repair` 使用验证后的备份恢复。旧信封可选 AES-256-GCM 或 zstd，有组合和运行时限制。横向部署需按会话头保持路由、每 SQLite 实例独占 RWO 卷；同机写入锁和分裂状态告警与跨实例迁移分别处理。 | 核心＋宿主／运维。[管理路由][admin] · [维护命令][cli] · [存储架构][storage] · [多实例部署][multi] |
| 导出 | `bili export` 列会话；指定会话导出 Markdown handoff，`--full` 尽可能带原消息，`--output` 指定文件，`--jsonl` 生成确定性逐行导出。区分原文、摘要、展开和已退役块；统一库不可用时有旧尾部回退，空会话不能据此宣称存有完整 transcript。 | 核心＋宿主／运维。[CLI][cli] · [内核 handoff][handoff] |

## 4. 缓存、费用和控制面

| 能力族 | 接口和读数的含义 | 归属与依据 |
|---|---|---|
| 用量、定价与折叠回本 | 从各 wire 提取实际 input、output、cache-read、cache-write 和按模型可得的计费数据。`acp_cache`、`/__bili/cache-report` 按请求展示新输入、折叠后重建前缀成本、稳定前缀的未归因 miss；按折叠跟踪实际轮次、预计回本轮数和异常，支持 `summary`／`full`。有模型美元价格时用价格，无有效价格时按相对比率，`compress.priceProfile` 可覆盖。`bili acp-cache diff <dir>` 从已有请求体转储离线比对前缀。百分比和预计收益依赖可见用量和模型价格。 | 核心＋宿主／运维。[缓存账本][ledger] · [定价][billing] · [离线差分][cachediff] |
| 提示缓存策略 | 保持已看过的前缀、渲染 token 快照和提供商 cache-control 断点稳定。`promptCache.routing` 控制代理自己发出的 `prompt_cache_key`，本提交默认 `disabled`，已有客户端键与会话归属分开。`cacheKeepalive.enabled` 默认关，仅合格 Anthropic 请求进入 TTL 保活；请求恢复、缓存失效或错误会停止，合成流量不进入真实请求命中率。 | 核心＋DAG 策略。[断点管理][cachecontrol] · [保活][keepalive] · [路由与计费配置][cfg] |
| 配置、模型和扩展 | `--config/-c`、`BILI_CONFIG_FILE`、XDG 路径、命名配置；命令行/环境/配置/默认分层。`compress` 按 global → provider → model 逐字段覆盖，`tiers` 和外接模型链各有整块替换规则。URL 路由、命名 provider、`bind`、`apiKeyEnv`／`credentialRef`、模型窗口与输出预算、价格、本地模型注册表和 Pi 报告的 provider 都是公开的配置面。`compress.promptPack` 支持 `default`、`lean` 和项目/用户包；`pack install/list/remove` 管理包，`compress.prompts` 覆盖提示有独立风险确认设置。 | 插件＋宿主／运维。[配置全表][cfg] · [加载实现][configsrc] · [提示包][packs] |
| 浏览器与管理 HTTP | `GET /__bili/` 提供 Web 面板，含会话浏览、摘要树、消息/块详情、导出、用量/回本、上游、日志、配置与定价、提示包、诊断、变更日志、公告和更新。`/__bili/health`、`status`、`stats`、`overview`、`upstreams`、`sessions`、`session-report`、`cache-report`、`memory`、`logs`、`diagnostics` 可作机器入口（除首项外均相对 `/__bili/`）。面板支持中英文；控制面有 loopback 与可信来源校验，`security.adminRelay` 默认关，可授权特定宿主中转。 | 宿主／运维。[实际 GET/写操作路由][admin] · [面板结构][web] |
| 人工干预、诊断与日志 | `PUT /__bili/config`、`POST /__bili/config/reload`，上游连通性测试、插件冲突清理／忽略提醒、storage split-brain 确认、R3/egress latch 列表与复位、storage GC/backup/restore、复制点恢复、watcher 和 shutdown。`bili doctor` 按安装渠道审计版本、归属与冲突；支持限范围修复。可配置日志路径、轮转/保留上限、请求体转储、日志级别、内存／性能观测、非公开主机遮罩和敏感头屏蔽。`acp_status` 还可检查特定会话当前被保护或可折叠的消息。 | 宿主／运维。[路由和访问控制][admin] · [CLI][cli] · [配置参考][cfg] |
| 灰度与更新 | `rollout.features.<name>` 支持固定安装 ID 分桶、按比例、强制开关、salt 与依赖分组，环境变量优先；各条灰度独立。在本提交 `pluginFullResendWatermark`、`pluginLaneServerHistory`、`pluginMsgIdIncremental` 默认 100%，`pluginIncrementalTurns`、`wsDeltaContinuation`、`anthropicThreadsReforge`、`snapshotRender`、`pluginDeltaResend`、`identityChannelHarvest`、`passDshExtensions` 为 0%。`egressPlane`、`egressKstateRetireWrites`、`egressKstateRebuild` 此快照为 100%，源码标作验证分支，不能据此断定其他版本发行状态。`autoUpdate` 默认开，`autoRestartOnUpdate` 默认关；支持 dist-tag、手动 `update`、关键缺陷公告强制升/降级、关键发布说明和多源通知。 | 宿主／运维。[灰度注册表][rollout] · [更新生命周期][update] · [配置][cfg] |

## 5. Jev fork 的八次变更

下表限于该 fork 从共同基线 `0a133d91` 之后到固定提交的八次非合并提交。Jev 在此处是 OMP 工具结果是否需要立即送给主模型的可选裁决器。其配置文件、模型服务和 OMP 的运行环境均为外部依赖。[提交区间][forkdelta] · [试验配置][jevcfg]

| 变化 | 已在源码出现的行为与闸门 | 归属与依据 |
|---|---|---|
| OMP 的可恢复裁剪、显式加入和重启 | `54c6f39c`、`c1587d23`、`61915c7c`、`5cf5cfcb`。代理启用 `compress.ccr.enabled` 和 `compress.ccr.jevTrial`，OMP 客户端设置 `BILI_JEV_CCR=1`。共享监听器逐请求证明 opt-in，原策略随代理再启动保留；支持 Chat Completions 和满足条件的完整历史 Responses。后者还要求核实 OMP 会话归属、当前请求有原生 retrieval 工具、没有增量或 compact 标记。续接请求不凭共享缓存键产生新档案。 | 核心＋宿主插件。[请求闸门][ccrgate] · [客户端接入][pihost] · [策略实现][jev] |
| Jev 裁决与安全回退 | 默认 `~/.pi/agent/jev-harness.json`，可用 `BILI_JEV_CONFIG` 或 `BILI_JEV_API_KEY` 覆盖；默认模型 `group/jev`，默认本地 System One URL 见实现。一次最多 12 个文本结果、首尾样本、1.2 秒网络截止；只有显式 `store` 且置信度 ≥ 0.8 才尝试归档。错误、二进制/不完整内容、模糊裁决或存储未确认时保留原文；用稳定调用 ID 记住已交付视图并验证重放。 | DAG 策略＋宿主插件。[裁决器][judge] · [原文校验与重放][jev] |
| 会话归属和异常流 | `44ee2088` 单独跟踪 OMP 所有者及 provider cache key；`4d9b9f96` 对首次产出之前的连接 reset 复用一次 EOF 恢复机会，对 OMP 的 Chat／Responses 提前 EOF 保留宿主自己的重试裁决。 | 核心＋宿主插件。[归属变更][jowner] · [流恢复变更][jretry] |
| 档案搜索 | `273ddccf` 让 `search_context` 在当前 OMP 会话中并排排序折叠摘要与 Jev 已归档工具输出。命中返回片段和可提取 ref；搜索在本地执行，重启后可利用持久内容；该能力的边界是本会话。 | 核心＋插件。[搜索与回归用例][jsearch] |
| 隔离 SQLite 写入 | `d0757270` 增加 `BILI_SQLITE_WRITER_PROCESS=1`，在符合条件的 Node 22+、SQLite、JSON writer 关闭的环境，将常规会话摄取和异步 KV 写入子进程。需保证耐久性的请求等待 commit receipt；数据库与 schema 沿用原格式，未开时进程内写。 | 核心＋宿主／运维。[子进程协议][writer] · [提交确认][persist] |

## 附录 A　模型工具、MCP 与宿主协议

以本提交 `ACP_TOOL_NAMES`、`handlePluginManifest` 和实际注册逻辑为准，基线 5 个，条件工具 7 个，Pi 委派包另有 3 个。不同 wire 收到的 schema 随通道和配置变化，不能将列表总数当成单次 `tools/list` 的长度。[内核注册表][tools] · [代理 manifest][manifest] · [Pi 委派注册][delegate]

| 类别 | 工具或协议入口 | 用户可观察结果 |
|---|---|---|
| 基线 | `compress`、`decompress` | 一次压一个或多个区间；默认展开一层，支持递归、导出及按通道启用的局部恢复。 |
| 基线 | `search_context`、`acp_status`、`acp_cache` | 搜索摘要及支持的档案；统计活跃/未折消息、块账、压缩候选、保护量和依消息／工具排序；报告前缀缓存与实际折叠收益。 |
| 按配置出现 | `absorb`、`acp_retrieve`、`acp_rule` | 即时摘要、按 ref 取原文、增列删清会话规则。前两者可在对应配置中改名。 |
| 按配置或宿主出现 | `acp_read_original_image`、`acp_retire`、`acp_restore`、`acp_rewrite` | 像素恢复；移出／放回常驻块及重写摘要。图片工具与 `imageRescale` 和可恢复通道相关，块操作需开启 `blockOps`。 |
| Pi 伙伴包 | `acp_delegate`、`acp_delegate_wait`、`acp_delegate_cancel` | 独立 Pi 子进程按角色执行、等待、取消；结果文件、异步通知、看门狗、队列、深度、模型／思考设置、fleet 观察和用量展示。仅在该包启用和宿主允许时注册。 |
| MCP | `bili mcp`，stdio JSON-RPC `initialize`、`notifications/initialized`、`tools/list`、`tools/call`、`ping` | 工具声明取自代理，执行转发其 HTTP 控制面，结合宿主元数据绑定会话。宿主可显示 `mcp__bili__compress` 等命名。只声明 tools 能力。[MCP 分派][mcp] |
| 协作 HTTP | `/__bili/plugin/{manifest,register,tool,status,snapshot,fork,compact,session-name,runtime-info,attribution}`，另有 `/__bili/agent-providers` | 协商 schema、绑定/执行、读取状态、报告宿主窗口、会话名和压缩、取快照/分叉、记录注入归属及报告 provider；按端点使用 GET 或 POST。`x-bili-plugin`、`x-bili-plugin-conversation`、`x-bili-plugin-context-window`、`x-bili-plugin-max-output` 等携带绑定与预算；版本及能力由 manifest 给出。增量 turn 的信封和水位独立协商。协议文档标 v2 experimental。[协议契约][protocol] · [实际路由][admin] |
| 宿主交互与 SDK | `/acp`、`/acp-cache`、`/acp-rule`、`/acp-fleet` 按宿主提供状态、回本、规则和委派 UI。`acp-kernel` 暴露 `createCore`、`processTurn`、`applyCompression` 以及状态、检索、折叠、媒体、重建、过滤、策略注册；子路径 `acp-kernel/wire`、`/panel`、`/persist` 分别用于 wire 映射、面板模型和持久化。根 npm 包还导出 `.`, `./server`, `./dsh`, `./dsh-compaction-gate`, `./client`，是 JS/TS 宿主入口。 | 插件／宿主层可实现等价协议，各语言 ABI 须分别适配。[SDK 导出][sdk] · [子路径][kpkg] · [宿主导出][pkg] |

## 附录 B　客户端、命令和随包内容

`LAUNCH_CLIENTS` 含 24 个客户端名和 3 个特殊启动模式。`PLUGIN_AGENTS` 列出 10 个安装目标；其中如 WorkBuddy 只修改设置。下表用接入方式和依赖说明这些名字代表的能力。[launcher 名单][launcher] · [安装名单][install] · [逐宿主说明][clients]

| 客户端／模式 | 可用入口及边界 |
|---|---|
| `pi`、`omp` | `bili pi/omp` 或 `bili plugin install pi/omp`，注入扩展、注册工具、面板、预算与会话上报；OMP 共用 Pi 接口并有自己的适配，包括 Jev。`pi-test` 关闭外部扩展以观察代理，`pi-inline` 为进程内模式。Pi 可加载伙伴委派包；按扩展冲突及配置决定是否生效。 |
| `opencode` | launcher、native 插件、基础 base URL 代理和 `opencode-inline`；适配 1.x/2.x transform、宿主 msgid、Responses WS 与内置 Claude Agent 路由。原独立 `opencode-acp` 是另一项目，旧 1.x 状态另有迁移说明。 |
| `dsh` | launcher 可通过 `--patch` 加载，native 安装配合 profile/bundle；含模型请求适配、`/acp`、`/acp-cache`、TUI/Web 客户端和宿主自带 compaction gate。某些扩展/增量路径有 wire 和宿主版本限制。 |
| `claude`、`codex` | launcher 接入并提供 MCP 壳；Claude 原生安装有 managed settings、hook、会话拥有的代理及监视器。Codex 的独立 plugin install 仅为 MCP 工具伙伴，模型流量须另行接入已有代理；launcher 可设置其 provider、处理嵌入式路径及 Responses HTTP／WS。Codex Desktop Composer 有自身的 provider 限制。 |
| `kimi`、`hermes`、`zcode`、`workbuddy` | Kimi Code ≥ 2.0 的 native／MCP 或 launcher；Hermes 原生 Python 插件或 launcher；ZCode 的配置仓库改写、MCP/自身代理或 GUI MITM，3.14+ 特定签名账户有绕行限制；WorkBuddy 桌面版改 `CODEBUDDY_BASE_URL` 并关闭自动压缩，依赖常驻代理，桌面 sidecar 无原生工具面。后两者在 install 名单中，无同名 launcher。 |
| `codebuddy`、`gemini`、`iflow`、`antigravity`、`goose` | launcher 的 base URL／配置重写族。CodeBuddy 用 `CODEBUDDY_BASE_URL`，Gemini／iFlow／Antigravity 分别有专用环境入口；Goose 用 `OPENAI_HOST`/`ANTHROPIC_HOST` 或生成配置覆盖。可用协议取决于实际 provider。 |
| `qoder`、`trae`、`jcode`、`qwen`、`mcode`、`aider`、`copilot`、`amp`、`crush`、`zed`、`kiro` | 带宿主模型域名/配置发现的 launcher 证书 MITM；覆盖 Qoder、Trae CLI、JCode、Qwen Code、MiniMax Code、Aider、GitHub Copilot CLI、Amp、Charm Crush、Zed 编辑器、AWS Kiro CLI。没有在安装注册表中声明原生工具；以可识别的模型请求为覆盖范围。 |
| 内联默认与宿主工具保护 | Pi 扩展的 `pi.inline` 默认开启，可显式退出；OpenCode `opencode.inline` 默认关闭。非内联 native 默认 `native.attachPolicy: "own-lane"`，可配置其他现存代理的接入次序。Pi／OMP 提供 bash 缺省超时（60 秒）、单次工具结果文本上限（50,000 字节）、重复调用告警／拒绝／中断和可选软停止。另有 `guardrails.textRunThreshold` 对流式文本中的连续重复码点设限，默认 200。[宿主与 guardrails 选项][cfg] |
| 无专门适配的客户端 | 可修改模型端点的客户端能走 `/bili/`；支持自定义 `modelEndpointPatterns`。README 的兼容性描述不能代替宿主工具、会话身份、TLS 信任、流式协议或签名兼容性证明。 |

**CLI 子命令。** 服务和检查有 `bili [start]`、`--help`、`--version`、`doctor`、`update`、`test pi`；宿主与工具有 `bili <client>`、`mcp`、`plugin-register <id>`、`plugin install/remove/update/list`、`pack`（别名 `packs`）`install/list/remove`；会话与维护有 `export [session]`、`sessions ls/rm/archive/restore/foreign-blocks`、`storage gc/backup/repair`、`acp-cache diff <dir>`。`-c/--config` 选配置，`--port`、`--host` 设监听，`--mitm-domain` 扩域，`-F` 设上游代理；姿态与宿主参数的作用位置见 `bili --help`。完整参数及解析以 CLI 实现为准。[CLI 帮助与解析][cli]

**随附制品。** 除主代理和 acp-kernel，仓内有 `billion-context-pi-subagents`、`billion-context-advisories`（含坏版本区间及修复目标）、`billion-context-release-notes`（含关键更新说明）、远程公告源，及 Claude 设置命令、Codex MCP 启动脚本、Hermes Python 接入。根 README 引用的独立 `billion-context-pi`、`opencode-acp` 仅作为关联集成；其独立仓库自身的能力不计入本表。[Pi 委派][delegatepkg] · [公告包][advisories] · [说明包][releases] · [Codex 插件][codexplug] · [宿主清单][clients]

**核对范围。** 对照根 README、`package.json` 与 CLI 分派、两份宿主注册集合、MCP 分派、HTTP 管理路由、插件 manifest、内核工具集合与 SDK 导出、配置加载、灰度注册、架构下的 kernel/pipeline/identity/lanes/fastpaths/storage/webui/update，以及 Jev 八次提交。所有链接锚定此快照。配置发现从完整参数表和 `website/config-reference` 的 server、compress、providers、process、diagnostics、rollout、updates、env-only 八类索引进入；默认值冲突优先采用实际门控。论文、基准倍数、线上命中率、第三方二进制兼容和外部服务可用性没有在本次静态盘点中测量。[完整配置][cfg] · [机器可读配置索引][configindex] · [覆盖架构][arch] · [固定源树][tree]

[tree]: https://github.com/982945902/billion-context/tree/d0757270d4f0fbf3ef12f902d3a74023480dd516
[readme]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/README.md
[pkg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/package.json
[arch]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture.zh-CN.md
[cli]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/cli.ts
[launcher]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/launcher.ts#L172-L176
[install]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/plugin-install.ts#L92-L93
[clients]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/clients.md
[lanes]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/lanes.zh-CN.md
[mitm]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/mitm.ts
[handle]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/server/handle.ts
[wire]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/wire/index.ts
[pipeline]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/pipeline.zh-CN.md
[endpoints]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/model-endpoints.ts
[cmdwire]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/wire-contracts.md
[ws]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/responses-ws.ts
[protocol]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/plugin-protocol.md
[kernel]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/README.md
[kconfig]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/config.ts
[projection]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/unit-projection.ts
[fold]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/compress.ts
[reconcile]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/fold-reconcile.ts
[decide]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/nudge-decide.ts
[tools]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/compress-tools.ts
[surface]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/compress-tool.ts
[markers]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/marker/spec.ts
[search]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/search/registry.ts
[semantic]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/search/algorithms/semantic.ts
[settings]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/compress-settings.ts
[ccrgate]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/server/handle.ts#L2698-L2746
[ccr]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/content-store.ts
[blockops]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/block-ops.ts
[rules]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/rules-feature.ts
[summarycfg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/configuration.md#shared-external-summary-service
[summary]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/external-summary-runtime.ts
[image]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/image-rescale.ts
[egressplugins]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/egress-transforms.ts
[identity]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/identity.zh-CN.md
[channels]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/identity-channels.zh-CN.md
[resolve]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/session-resolve.ts
[resolution]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/session-identity-resolution.zh-CN.md
[fork]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/plugin.ts#L1550-L2015
[fast]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/fastpaths.zh-CN.md
[egressdb]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/storage/egress-record.ts
[persist]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/persist.ts
[schema]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/storage/schema.ts
[backend]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/storage/backend.ts#L348-L388
[storage]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/storage.zh-CN.md
[handoff]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/handoff.ts
[ledger]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/cache-ledger.ts
[billing]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/billing.ts
[cachediff]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/acp-cache-diff.ts
[cachecontrol]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/loop/cache-control.ts
[keepalive]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/cache-keepalive.ts
[cfg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/configuration.md
[configsrc]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/config.ts
[packs]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/packs.ts
[admin]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/server/admin.ts
[web]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/webui.zh-CN.md
[rollout]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/rollout.ts#L47-L191
[update]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/architecture/update.zh-CN.md
[forkdelta]: https://github.com/982945902/billion-context/compare/0a133d91...d0757270d4f0fbf3ef12f902d3a74023480dd516
[jevcfg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/docs/configuration.md#ccr
[jev]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/jev-ccr.ts
[judge]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/jev-judge.ts
[pihost]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/agent/pi.ts#L500-L575
[jowner]: https://github.com/982945902/billion-context/commit/44ee208822d897c1e592bfd08a9aa6fa3e4b30d0
[jretry]: https://github.com/982945902/billion-context/commit/4d9b9f96e3471eed4ea899f4aa88db3c5399f126
[jsearch]: https://github.com/982945902/billion-context/commit/273ddccf103cba2d429f4ca92c856699e7e9cf35
[writer]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/storage/writer-process.ts
[manifest]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/plugin.ts#L1122-L1204
[delegate]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/pi-subagents/src/index.ts#L100-L160
[mcp]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/mcp.ts
[sdk]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/index.ts
[kpkg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/package.json
[delegatepkg]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/pi-subagents/README.md
[advisories]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/advisories/package.json
[releases]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/release-notes/package.json
[codexplug]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/plugins/codex/README.md
[configindex]: https://github.com/982945902/billion-context/tree/d0757270d4f0fbf3ef12f902d3a74023480dd516/website/config-reference
[ktypes]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/types.ts#L667-L683
[survival]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/state.ts#L89-L100
[rprepare]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/server/prepare-responses.ts
[filters]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/kernel/src/filter/types.ts
[dshgate]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/server/dsh-compaction-guard.ts
[drecall]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/src/decompress-shared.ts#L500-L535
[multi]: https://github.com/982945902/billion-context/blob/d0757270d4f0fbf3ef12f902d3a74023480dd516/README.md#running-multiple-instances
