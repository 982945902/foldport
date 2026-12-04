# Bili 与 Headroom 跟踪 TODO

## 本轮基线

本轮对照 Foldport `85c5c94747`。Headroom 最新正式版为 `v0.45.0`，检查的 `main` 提交为 `fd5e1f5c`，比现有能力目录基线多 33 个提交。[Foldport 基线](https://github.com/982945902/foldport/commit/85c5c947471810337817220a43a391a989c14e6c) · [Headroom 变更范围](https://github.com/headroomlabs-ai/headroom/compare/6a50f22cb38df8a57ff628db6540a54932bb786e...fd5e1f5c83481216073d89bcfcda3e2d152fa6dc) · [Headroom v0.45.0](https://github.com/headroomlabs-ai/headroom/releases/tag/v0.45.0)

Bili 原仓 `master` 为 `202f50e34`，fork 的 `master` 为 `ac40a1280`，OMP 专用分支 `2026-11-24_omp-fork-session-owner` 为 `1690e94b4`。现有能力目录固定的 `d0757270` 比 fork `master` 多 12 个提交。原仓与 OMP 分支分别跟踪。[Bili 原仓快照](https://github.com/ranxianglei/billion-context/commit/202f50e341cd07bac32715b55d9a930543dbb14a) · [Bili fork 快照](https://github.com/982945902/billion-context/commit/ac40a128009a160a1dfccd29842a5cd2994a2308) · [OMP 分支快照](https://github.com/982945902/billion-context/commit/1690e94b4695ae9bdd35cefe9c0bdb4ca7d777ac) · [Bili 能力目录](bili-context.md) · [Headroom 能力目录](headroom.md)

| 优先级 | TODO | 在 Foldport 的落点与验收 |
|---|---|---|
| P0 | [x] 保护 Git 指定版本的文件读取 | Headroom 将 `git show REV:PATH` 归为源码读取。Foldport 对能明确识别的新 Git 文件读取跳过 Jev 裁剪，已有会话继续按已记录的视图回放。网关回归覆盖源码字节完整、源码未发给裁剪模型、同批构建日志仍可裁剪、提交级 `git show` 仍进入裁剪候选，以及重启回放一致。[Headroom #5004](https://github.com/headroomlabs-ai/headroom/pull/5004) · [保护规则](../internal/jev/git_read.go) · [网关回归](../internal/gateway/tool_output_trim_test.go) |
| P1 | [x] 验证折叠后出站 `input` 前缀稳定 | 网关回归逐项、逐字节比较三轮工具续跑与中途重启后的稳定前缀。隔离升级探针用前一签名版持久化折叠，候选版读同一数据库时，重放请求逐字节一致，新增工具调用顺序保留。新 offer 只追加在输入末尾，其工具声明随 offer 显隐。[Bili #8195](https://github.com/ranxianglei/billion-context/pull/8195) · [Bili #8067](https://github.com/ranxianglei/billion-context/pull/8067) · [网关回归](../internal/gateway/fold_cache_prefix_test.go) |
| P1 | [x] 修复 OMP 重发已提交摘要时的重复正文 | 已复现同一摘要出现在折叠消息和工具调用参数中。只有调用与回执唯一配对，且整批摘要均与当前实际投影的折叠匹配时，才将参数内的重复正文替换为归档引用。保留调用、原始回执及失败、混合和无法验证的内容。[Bili 调用 ID 修复](https://github.com/982945902/billion-context/commit/0dd9a5cdde09a659d97b8843061053e80dd4c161) · [Bili 回执匹配](https://github.com/982945902/billion-context/commit/e076893bf1d38f322f16ecda012b4f5823d04747) · [网关回归](../internal/gateway/summary_replay_test.go) |
| P1 | [x] 采集上游 Responses 输入与缓存用量 | 已完成的请求将 provider 报告的输入和缓存命中 token 存入现有 SQLite 快照，随会话详情 API 返回。缺省和负数不写入，显式 0 保留。JSON、分片 SSE、收到完成事件后提前关流和旧 SQLite 行均有回归。现有每请求估算口径继续适用。[Headroom #5093](https://github.com/headroomlabs-ai/headroom/pull/5093) · [完成事件观察器](../internal/promptstats/completion.go) · [网关回归](../internal/gateway/prompt_metrics_test.go) |
| P1 | [x] 用真实 provider 对照确定缓存命中门槛 | 固定 Codex 和 ChatGPT API 的 `gpt-6.2-sol` 路由，各跑三组折叠与未折叠对照。门禁和实测见下文。[Bili #8195](https://github.com/ranxianglei/billion-context/pull/8195) · [实测脚本](../experiments/fold_cache.py) |
| P1 | [x] 区分本轮首次发送与历史回放的节省 | 对最终出站、随请求成功发送的折叠与工具视图，以存储组、会话、OMP 分支和替换指纹做持久归因。`savingsAttribution` 给出本次估算，`savingsAttributionTotals` 累计已归因的请求。新分支独立归因，旧客户端保留原有总估算。备份保存归因记录及累计值。[Headroom #5093](https://github.com/headroomlabs-ai/headroom/pull/5093) · [网关回归](../internal/gateway/prompt_savings_test.go) · [备份回归](../internal/gateway/session_backup_test.go) |
| P2 | [ ] 为本机候选版本提供独立状态目录的验证入口 | Bili 给非发布构建分离数据根。Foldport 已支持 `-state` 和 `-listen`，单会话 SQLite 可以导入临时网关。把这组已有入口串成可重复的本机验收流程。验收是候选版与正式版并行运行、候选版只打开临时状态目录、导入后能调用会话工具、退出只清理自己创建的目录。[Bili #8198](https://github.com/ranxianglei/billion-context/pull/8198) · [单会话备份](../README.md#single-session-sqlite-backup--restore) |
| P2 | [x] 覆盖 Jev 原文到期后的回放 | 网关回归只让归档原文到期，保留视图记录。连续两次回放均恢复工具全文，其余引用照常回放，裁剪模型没有再次调用。[Headroom #4798](https://github.com/headroomlabs-ai/headroom/pull/4798) · [网关回归](../internal/gateway/tool_output_trim_test.go) |

每次跟踪先对照上表基线追改动，记录原仓与 fork 的分支、提交和实际运行入口。优先记录可在现有 Responses 路径独立验证的行为。

## Responses 缓存实测门禁

每条路由用三组新会话，每组固定模型和工具声明，对照未折叠输入与经 MCP 提交、网关重启后回放的真实折叠。每组分别采集折叠后首轮及三个工具续跑轮次。两条路由共 66 个成功响应，返回的路由身份和用量都与实验配置和 SQLite 快照相符。

每组通过须同时满足三个条件。稳定轮次的输入 token 中位降幅至少 20%，折叠和未折叠两边的稳定轮次未缓存 token 中位数各自最多 512，折叠一侧的稳定中位数比首轮至少少 1,024 个未缓存 token。默认三组至少通过两组。未缓存 token 按上游返回的 `input_tokens - cached_tokens` 计算。

| Magpie 固定路由 | 通过组数 | 稳定轮次输入降幅 | 折叠后首轮未缓存 token | 折叠组稳定未缓存 token 中位数（逐组） |
|---|---:|---:|---:|---|
| `codex/gpt-6.2-sol` | 3/3 | 28.1%–28.5% | 3,971–4,012 | 252、242、211 |
| `chatgpt-api/gpt-6.2-sol` | 2/3 | 47.38%–47.54% | 4,082–4,112 | 337、392、4,122 |

ChatGPT API 第三组的三个续跑轮次均返回 `cached_tokens=0`，该组判失败。门槛适用于这套合成负载、固定路由及采样配置。探针无法观测上游账号亲和性或缓存键的内部映射。

```sh
go build -o /tmp/foldport-cache-gate ./cmd/foldport
python3 experiments/fold_cache.py --gateway /tmp/foldport-cache-gate \
  --proxy "$MAGPIE_BASE_URL" --provider codex --model codex/gpt-6.2-sol --run-live
```

`--run-live` 会发出真实模型请求。退出码 `1` 表示实测未达标，`2` 表示缺少有效用量或路由身份，`3` 表示实验无效。
