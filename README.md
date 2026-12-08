# RCAgent

![Go Version](https://img.shields.io/badge/Go-1.23%2B-00ADD8?logo=go&logoColor=white)
![Zero CGO](https://img.shields.io/badge/Build-CGO__ENABLED%3D0%20Single%20Binary-2ea44f)
![Protocol](https://img.shields.io/badge/Protocol-MCP%20Streamable%20HTTP-6f42c1)
![Concurrency](https://img.shields.io/badge/Tests-go%20test%20--race%20PASS-success)

**面向 Kubernetes 与微服务可观测性场景的生产级只读故障排查 Agent 引擎。**

RCAgent 采用原生 Go 编写，舍弃重型图编排框架，以确定性状态机驾驭大模型推理：内置 CLI、交互式多轮终端与嵌入式本地 Web 服务，将领域词典、技能手册与前端页面全部打包为单一零外部依赖可执行文件，兼顾排障准确性、推理成本控制与分布式调用韧性。

| 核心指标 | 表现 |
| --- | --- |
| **工程体量与交付** | ~8,500 行生产 Go 代码 · 仅 2 个直接第三方依赖 · 单文件 **16~18 MB**（零 Python / Node / CGO） |
| **排障准确性** | 5 组基准场景 **28 / 28（100%）** 事实核对全通过，关键数值附 JSON Pointer 原文溯源 |
| **速度与成本优化** | 同条件实测总耗时 **-54.3%（提速 2.19x）** · 总输入 Token **-57.2%** · 开放排障轮次 **减半** |
| **多轮追问复用** | 事务型 SQLite 记忆支持 **0 次远端查询**回读历史原值，本地追问 **2.2~3.5s** 响应 |
| **全链路取消止损** | Agent → HTTP MCP 网关 → 后端三跳联动，预算到期 **毫秒级** 停火清零，排队撤单 **0** 下游执行 |

---

## 系统架构

```mermaid
flowchart TD
    U["用户入口 (CLI / 交互终端 / 内嵌 Web UI)"] --> MEM["SQLite 事务型多轮记忆层<br/>(幂等准入 · 30s 租约续约 · 跨轮原文验真)"]
    MEM --> INTENT["轻量意图解析 (Fast 通道)<br/>(自然语言 → 标准任务卡 + 实体白名单防编造)"]
    INTENT -->|缺时间窗或对象歧义| CLARIFY["礼貌反问澄清，拒绝盲查"]
    INTENT -->|命中已核验历史档案| LOCAL["本地直答 (0 次 MCP 出站)"]
    INTENT -->|单点明确查询| DIRECT["直查快车道 (0 Worker)"]
    INTENT -->|复杂对比 / 开放摸排| BRAIN["原生 Go 调度大脑 (Strong 通道)<br/>(三阶段预算树 · 三层前缀排版护缓存)"]
    BRAIN --> GATE["整批联合审单中心<br/>(首轮 Seed 门控 · Schema 与跨源身份校验)"]
    GATE -->|不合规本地驳回| BRAIN
    GATE -->|放行 · 最多 5 路并发| WORKER["并发取数 Worker (Fast 通道)<br/>(拿表即走短路 · 连错 2 次自动升级 Strong)"]
    DIRECT --> MCP["MCP Streamable HTTP 客户端<br/>(双标签透传 · 双通道撤单 · 独立并发信号灯)"]
    WORKER --> MCP
    MCP --> ARCHIVE["本地证据档案室<br/>(原件原子落盘 → 写锁挂牌 RWMutex 直读 · JSON Pointer 翻页)"]
    ARCHIVE --> VERIFY["程序事实摘抄 & 按卡铁面验货"]
    VERIFY -->|缺必答项且预算充足| BRAIN
    VERIFY -->|证据齐备 / 到达取证红线| CLOSE["结构化成稿 (优先 tool_choice=none 护缓存)<br/>(流畅自然语言结论 + 独立可溯源数据卡片)"]
    CLOSE --> FLUSH["收工刷盘大闸 & SQLite 短事务提交"]
    FLUSH --> U
```

---

## 核心技术亮点

### 1. 去重型框架的原生 Go 调度状态机与确定性核验
- **三阶段单调时钟预算树**：基于 `context` 从同一单调时钟派生 **300s 总交付 / 200s 取证红线 / 270s 成稿红线**（支持用户指定更早截止时间按比例收敛），流式残稿实时暂存，超时或中断时自动拼装已核实数据卡片兜底交付。
- **理解与验真彻底解耦**：入口由 Fast 通道将口语或追问解析为“标准任务卡”，程序对实体名称执行严格白名单校验防编造；调度中段实施首轮 Seed 门控、整批联合审单、跨数据源（Business / Native）身份隔离与纯取数 Worker 短路交接；出口交付“自然语言结论 + 独立核实数据卡片（附 `source_id` 与 JSON Pointer）”，绝不编造未查证根因。

### 2. 上下文工程与同模型思考深度分层
- **三层前缀排版护缓存**：系统总则合并置顶且工具清单排序锁死（检索工具全程保留），留底历史仅存配对精简回执，动态证据进展每次临时挂载末尾、发完即撕；成稿阶段优先使用 `tool_choice=none` 保留前缀（不支持端点自动降级）。
- **大回执外部化与安全压缩**：万行级监控回执直接落盘归档，模型按 `source_id + JSON Pointer + offset` 带字符配额按需翻页；逼近容量上限时在完整 `assistant/tool` 配对边界安全压缩，失败时自动降级为卡片占位。
- **思考深度分层与限流让座**：支持为 Fast / Strong 通道独立配置模型或同一底座模型的不同思考深度（如 Fast `off` + JSON 约束负责意图解析与填参，Strong `medium` 负责主控规划与连错升级）；双通道独立信号灯控制，触发 429 限流退避前**先归还并发槽位再等待**。

### 3. 事务型多轮记忆与分级落盘一致性
- **SQLite 强一致会话状态机**：基于纯 Go `modernc.org/sqlite` 实现短写事务准入、`message_id + request_hash` 幂等防重与 **30s 租约 / 8s 续约**排他机制；跨轮挂载历史原文前强制校验访问范围、监控路由与原文 **SHA-256** 完整性。
- **按“读时机”分级落盘**：事后查看的审计流水（`events.jsonl`）走带缓冲 Channel 异步写盘并在返回前触发刷盘大闸；中途即读的监控回执（`sources/*.json`）走临时文件原子写盘改名后再加写锁挂牌至内存 `RWMutex` 目录，兼顾高并发与零脏读。

### 4. 全链路双通道取消透传（Agent ↔ HTTP MCP 网关）
- **下单即带预算与标识**：每次 `tools/call` 自动计算 `min(单次上限, 取证剩余时间)`，通过 `X-Query-Id` 与 `X-Request-Timeout-Ms` 透传给下游。
- **双通道撤单止损**：到达取证红线或用户主动取消时，并发执行 **200ms 短超时 MCP 协议撤单通知（`notifications/cancelled`）+ 传输层连接掐断 / 流重置**，并在归档中准确记录 `cancelled_by_budget` / `cancelled_by_user`。

### 5. 零外部依赖单二进制交付
- 仅依赖 `github.com/santhosh-tekuri/jsonschema/v5` 与 `modernc.org/sqlite` 两个直接库；使用 `go:embed` 将领域概念词典、技能手册和完整 Web 前端编译进单一可执行文件，跨平台零环境配置直接运行。

---

## 基准评测与联调验证

### 1. 同条件性能对照（Go 引擎 vs Python 原型）
在相同主机、相同本机 HTTP MCP 回放服务与相同模型端点（`deepseek-v4.1-flash-1017`，Go 启用 `Fast=off / Strong=medium` 思考分层）下，针对 5 组典型排障场景（共 9 轮对话、28 项事实核对）的同条件对比：

| 对比维度 | RCAgent (Go) | Python 原型 | 变化 / 提升 |
| --- | ---: | ---: | --- |
| 事实核对通过率 | **28 / 28 (100%)** | 23 / 28 (82.1%) | **+17.9 个百分点** |
| 9 轮本地配对总耗时 | **164.3 s** | 359.7 s | **-54.3%（提速 2.19x）** |
| 9 轮总输入 Token | **369,991** | 863,769 | **-57.2%** |
| 9 轮总输出 Token | **27,208** | 46,346 | **-41.3%** |
| 9 轮加权整体缓存命中率 | **42.3%** | 30.1% | **+12.2 个百分点** |

代表性场景实测明细：

| 排障场景 | 耗时 (Go / Python) | 模型轮次 | 输入 Token | 关键表现 |
| --- | :---: | :---: | :---: | --- |
| 双路径分钟级精细对比 | **10.2s** / 22.1s | 4 / 3 | 10.9K / 9.6K | 11 项峰值/相邻点/形态/同刻方向全对 |
| 四轮连续多轮追问（纯本地轮） | **2.2s ~ 3.5s** / 8.3s ~ 11.7s | 2 / 1 | 2.6K ~ 6.4K | 四轮业务出站精确 `1 → 0 → 1 → 0` |
| 峰前追问（历史原文回读） | **2.3s** / 10.3s | 2 / 1 | 2.5K / 0.9K | **0 次 MCP 出站**精准回读历史分钟原值 |
| 开放式异常摸排 A | **35.5s** / 80.8s | **11** / 14 | **90.4K** / 166.1K | 6/6 全过，成稿缓存命中 **50.8%**（原型 9.8%） |
| 开放式异常摸排 B | **86.5s** / 177.0s | **15** / 34 | **221.9K** / 656.3K | 轮次减半，输入 Token **直降 66.2%** |

### 2. 三跳真实取消透传联调（Linux `netpoll`）
在真实 `RCAgent → HTTP MCP 网关 → 受控慢后端` 三跳集成测试中：
- **协议与工具互通**：14 / 14 个 Native 只读工具全部通过鉴权、JSON Schema 编译、结构化调用与双标签递减透传。
- **预算到期停火**（2s 取证预算、后端阻塞 30s）：后端 **2.001s** 收到取消停手 → 网关 **2.004s** 清零活跃槽位与在途登记簿 → Agent **2.008s** 切入成稿并归档 `cancelled_by_budget`。
- **双通道与排队止损**：仅发撤单通知 **< 1ms** 生效且不干扰并发请求；排队中请求断连撤出队列，下游执行次数为 **0**；全仓 `go test -race ./...` 全通过。

---

## 目录结构

```text
.
├── cmd/
│   ├── rcagent/              # 唯一主程序入口（单次 CLI / 多轮交互 / 本地 Web / 离线回放）
│   └── rcagent-benchmark/    # 同条件性能对账运行器
├── assets/                   # go:embed 内嵌资源（领域概念词典、技能手册、Web 前端页面）
├── internal/
│   ├── archive/              # 证据档案室（原子落盘、RWMutex 内存目录、异步日志、脱敏、分页）
│   ├── config/               # 环境变量解析、快/强模型与思考深度配置、并发与超时约束
│   ├── contract/             # 输入输出契约与确定性 JSON 序列化
│   ├── engine/               # 核心调度状态机（三阶段预算、直查、审单、并发 Worker、按卡验货）
│   ├── intent/               # 轻量意图任务卡解析、实体白名单防编造、原生正则词典
│   ├── llm/                  # OpenAI-Compatible SSE 流式客户端、快/强路由、思考分层、让座重试
│   ├── mcp/                  # Streamable HTTP MCP 客户端、双源白名单、双标签与双通道撤单
│   ├── memory/               # 纯 Go SQLite 会话准入、30s 租约、幂等、跨轮原文 SHA-256 复用
│   ├── replay/               # 本机 HTTP MCP 录制回放引擎与自动事实评分器
│   ├── sse/                  # 轻量流式 SSE 解析器
│   └── web/                  # 本地回环 HTTP 服务（8 项 REST 接口、轮询进度、取消与曲线预览）
└── scripts/                  # 跑分汇总与 WSL 联调脚本
```

---

## 快速开始

### 1. 编译单二进制文件（Go 1.23+）

```sh
# Linux / macOS
CGO_ENABLED=0 go build -trimpath -o rcagent ./cmd/rcagent
```

```powershell
# Windows PowerShell
$env:CGO_ENABLED = '0'
go build -trimpath -o rcagent.exe ./cmd/rcagent
```

### 2. 配置环境变量

```sh
# 基础模型配置（任意 OpenAI-Compatible Chat Completions 端点）
export RCAGENT_LLM_BASE_URL="https://your-llm-endpoint/v1"
export RCAGENT_LLM_API_KEY="your-api-key"
export RCAGENT_LLM_MODEL="deepseek-v4.1-flash-1017"

# 可选：快 / 强模型独立覆盖与思考深度分层（off / low / medium / high / on）
export RCAGENT_LLM_FAST_THINKING="off"
export RCAGENT_LLM_STRONG_THINKING="medium"

# MCP 监控数据源（native / business / integrated）
export RCAGENT_MCP_PROFILE="integrated"
export RCAGENT_BUSINESS_MCP_URL="http://127.0.0.1:18888/mcp"
export RCAGENT_NATIVE_MCP_URL="http://127.0.0.1:18890/mcp"
```

<details>
<summary>查看完整环境变量说明</summary>

| 类别 | 环境变量 | 说明 / 默认值 |
| --- | --- | --- |
| 模型基础 | `RCAGENT_LLM_MODEL`、`RCAGENT_LLM_BASE_URL`、`RCAGENT_LLM_API_KEY` | 基础 OpenAI 兼容端点 |
| 快/强覆盖 | `RCAGENT_LLM_FAST_*`、`RCAGENT_LLM_STRONG_*` | 支持独立覆盖 `_MODEL`、`_BASE_URL`、`_API_KEY`、`_THINKING` |
| 思考深度 | `RCAGENT_LLM_THINKING`、`RCAGENT_LLM_FAST_THINKING`、`RCAGENT_LLM_STRONG_THINKING` | 可选 `off` / `low` / `medium` / `high` / `on` |
| MCP 接入 | `RCAGENT_MCP_PROFILE`、`RCAGENT_BUSINESS_MCP_URL` / `_TOKEN`、`RCAGENT_NATIVE_MCP_URL` / `_TOKEN` | `native` / `business` / `integrated` |
| 权限与存储 | `RCAGENT_ALLOWED_NAMESPACES`、`RCAGENT_WORKSPACE_PRINCIPAL`、`RCAGENT_WORKSPACE_ROOT` | 默认存储于 `./var/incident-workspaces` |
| 并发配额 | `RCAGENT_FAST_MODEL_CONCURRENCY` (4)、`RCAGENT_STRONG_MODEL_CONCURRENCY` (1)、`RCAGENT_NATIVE_WORKER_CONCURRENCY` (5)、`RCAGENT_NATIVE_CONCURRENCY` (8) | 快/强模型与工具并发信号灯 |
| 上下文预算 | `RCAGENT_MODEL_CONTEXT_TOKENS`、`RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS`、`RCAGENT_PLANNER_READ_BUDGET_CHARS` (8000) | 压缩触发阈值与原文回读字符配额 |

</details>

### 3. 运行方式

```sh
# 1. 启动本地 Web 排障界面（默认监听 127.0.0.1:8765，支持多轮追问、进度轮询、取消与曲线预览）
./rcagent --web --port 8765

# 2. 启动终端多轮交互模式（输入 /exit 退出，可传 --incident-id 续查）
./rcagent --chat
./rcagent --chat --incident-id incident_0123456789abcdef0123456789abcdef

# 3. 执行单次 JSON 任务（依次输出进度 JSONL、摘要 JSON 与 Markdown 报告）
./rcagent ./runs/demo-01 ./task.json
```

<details>
<summary>示例输入格式（自然语言 / 结构化直查）</summary>

自然语言输入：
```json
{
  "incident_text": "分析 2026-11-24 08:16 到 09:16 (Asia/Shanghai) 客户端 k8s-node-01 访问 frontend 的响应时延峰值与异常形态",
  "target_namespace": "prod"
}
```

结构化单点直查输入：
```json
{
  "query_window": {"start": 1795479360, "end": 1795482960},
  "metric_query": {
    "dataset": "app-path",
    "client": "client-a",
    "servers": ["frontend"],
    "metrics": ["server_response_time"],
    "statistic": "last"
  }
}
```

</details>

### 4. 测试与离线回放

```sh
# 运行全量单元测试与并发竞态检查
go test -race ./...

# 使用离线录制案例运行本地回归（加 --replay-live-model 切换为已配置的真实模型采集 Token 与缓存指标）
./rcagent --replay ./path/to/offline-cases ./var/replay-out
./rcagent --replay ./path/to/offline-cases --replay-live-model ./var/replay-live
```
