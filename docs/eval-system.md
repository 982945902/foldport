# Foldport Eval System

Foldport 的体系化评估框架，将**线上持续遥测（L1）**、**离线确定性回放（L2）**与**在线门禁/质量抽检（L3）**统一到同一套指标口径、独立 SQLite 存储（`eval.sqlite`）、CLI（`foldport-eval`）和 Dashboard `Eval` 面板中。

## 1. 三层架构

```
L3  在线门禁与质量抽检 (Live Gate & Quality Eval)
    ├─ 真实上游缓存门禁（收编 experiments/fold_cache.py，结构化入库 eval_runs）
    └─ 历史保真 / 摘要质量抽检（Needle-in-Folded-History & 4 维打分，低频可控成本）

L2  离线确定性回放基准 (Offline Replay Benchmark)
    └─ Golden Traces 双版本对比（零模型成本，逐轮字节级公共前缀比 + 压缩净省 + 硬不变量）

L1  线上持续观测与自动归因 (Online Telemetry & Attribution)   [Phase 1 已落地]
    ├─ 核心数据源（必选）：Foldport state（prompt-metrics.sqlite / groups/*/archive.sqlite / foldport-launch.log）
    └─ 可选适配器（松耦合）：Magpie usage.jsonl（真实上游 cache_read / WS / omp-side）、OMP agent 目录（检索回查与早回查分析）
```

## 2. L1 核心四维指标

| 维度 | 核心指标 | 口径与意义 |
|---|---|---|
| **1. 真实成本与净 ROI** | 主会话 Uncached / Cached Token、估计费用、理论节省 vs 扣除缓存破坏重算与辅助模型开销后的 **Net ROI**、`omp-side` 独立账单 | 避免只看「累计估算节省」的虚高数字，暴露 `omp-side` 与缓存拆弹造成的真实消耗 |
| **2. 缓存稳定性与自动归因** | 主会话缓存命中率、WS 增量率（`up_bytes < plain_bytes * 0.5`）、大额缓存跌穿事件（`cache_read` 相对前值突降或命中率骤降）自动归因 | 将每次跌穿自动归类为：`submitted_fold_apply`、`offer_notice_budget_flush`、`compaction`、`idle_ttl`、`proxy_restart`、`eval_or_trim`、`unknown_prefix_mutation` |
| **3. 信息保真与回查代价** | `foldport_retrieve` / `foldport_search`（含 `ref` 内检索）频次、**早回查率**（归档/折叠后 ≤3 轮内被立刻取回）、`eval` 脚本裁剪率、裁剪 `inline_fallback` 率、`task_checkpoint` 异常循环检测 | 衡量是否「折太狠/折太早」导致模型反复回查返工 |
| **4. 策略健康与长程续航** | 各会话上下文水位、活跃 `history_offer_notices` 字节占比（预警 24 KiB 预算逼近）、`history_summary` 超时/失败率、`kata_todo` 误落 `user` 角色巡检 | 提前发现策略退化（例如 `pressure` 无节流刷爆 24 KiB notice 预算） |

## 3. 存储与接口

- **独立评估库**：`<state>/eval.sqlite`（WAL 模式，不侵入 Foldport 热路径数据库）：
  - `eval_snapshots`：按时间窗口聚合的 L1 评估快照（JSON + 核心标量列，支持趋势对比）
  - `eval_cache_busts`：已归因的缓存跌穿事件明细（时间、会话、前/后 `cache_read`、浪费的 uncached tokens、根因分类、证据摘要）
  - `eval_runs`：L2 离线回放与 L3 门禁/质量评测运行记录（`kind`, `suite`, `commit_sha`, `passed`, `summary_json`，已预留 schema 供 Dashboard 统一展示）
- **CLI（`cmd/foldport-eval`）**：
  - `foldport-eval online`：采集指定时间窗口（如 `24h` / `6h` / `72h`）线上遥测，运行归因与健康评分，写入 `eval.sqlite` 并输出终端/JSON/Markdown 报告
  - `foldport-eval record-run`：将 L2/L3 外部评测（如 `experiments/fold_cache.py`）结果标准化写入 `eval_runs`
  - `foldport-eval history`：查看历史快照与 `eval_runs` 趋势
- **Dashboard 集成（`cmd/foldport-dashboard`）**：
  - `GET /api/eval?window=24h`：读取/按需计算（带内存短缓存）当前窗口 L1 评估总览、分会话指标、趋势分桶、Cache Bust 归因列表、策略告警与最近 `eval_runs`
  - `POST /api/eval/refresh`：同源手动触发即时重算并落盘快照
  - 新增 `Eval 评估` 标签页，与现有 `会话与上下文` 标签页平滑切换，复用同一套 CSS token 与明暗主题。

## 4. 演进与交付状态

- **L1（已落地）**：`internal/eval`（采集器、7 类缓存跌穿自动归因引擎、100 分健康评分器、`eval.sqlite` 存储）+ `foldport-eval online` + Dashboard `Eval 评估` 标签页。
- **L2（已落地）**：`internal/eval/replay.go` 内置 5 套零成本确定性黄金回放套件（`prefix_stability_across_offers`、`pressure_offer_notice_budget`、`eval_script_trim_and_restart`、`submitted_summary_batch_and_deferral`、`branch_compaction_and_ref_search`）+ `foldport-eval replay [--baseline]` 双版本回归 Diff + Dashboard 一键运行。
- **L3（已落地）**：
  - `internal/eval/l3_gate.go` + `foldport-eval gate`：收编 `experiments/fold_cache.py` 真实缓存门禁，支持实时执行或离线导入 JSONL，结果结构化入库 `eval_runs`。
  - `internal/eval/l3_quality.go` + `foldport-eval quality`：零成本 4 维摘要质量与源锚点召回审计（Topic/结构 25 + 证据与源锚点召回 30 + 无泄漏/无死循环卫生 25 + 决策/状态信号 20），支持 Dashboard 一键抽检与下钻最差样本。
