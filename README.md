# RCAgent-Go

RCAgent-Go 是 RCAgent 的独立 Go 实现。CLI 和回环网页共用同一套调查引擎、证据档案与 SQLite 多轮记忆。概念词典、技能手册和既有网页都内嵌在可执行文件里。

## 编译和运行

使用 Go 1.23 或更新版本。

```powershell
$env:CGO_ENABLED = '0'
go build -trimpath -o rcagent.exe ./cmd/rcagent

.\rcagent.exe OUTPUT_DIR task.json
.\rcagent.exe --chat
.\rcagent.exe --chat --incident-id incident_0123456789abcdef0123456789abcdef
.\rcagent.exe --web --port 8765
```

```sh
CGO_ENABLED=0 go build -trimpath -o rcagent ./cmd/rcagent
./rcagent --web --port 8765
```

单次 CLI 调查使用新的输出目录，依次向标准输出写入进度 JSONL、摘要 JSON 和正文。网页默认监听 `127.0.0.1:8765`，使用启动时打印的地址。交互模式用 `/exit` 结束。命令行任务也可以用 `--incident-id` 或输入文件的 `incident_id` 续查。

## 环境变量

| 用途 | 变量 |
| --- | --- |
| 基础模型 | `RCAGENT_LLM_MODEL`、`RCAGENT_LLM_BASE_URL`、`RCAGENT_LLM_API_KEY` |
| 快、强模型覆盖 | `RCAGENT_LLM_FAST_MODEL`、`RCAGENT_LLM_STRONG_MODEL`，以及同前缀的 `_BASE_URL`、`_API_KEY` |
| MCP 来源 | `RCAGENT_MCP_PROFILE` 取 `native`、`business` 或 `integrated` |
| Business | `RCAGENT_BUSINESS_MCP_URL`、`RCAGENT_BUSINESS_MCP_TOKEN`、`RCAGENT_BUSINESS_BACKEND_URL` |
| Native | `RCAGENT_NATIVE_MCP_URL`、`RCAGENT_NATIVE_MCP_TOKEN`、`RCAGENT_V5_QUERIES_HTTP_URL` |
| 访问范围 | `RCAGENT_ALLOWED_NAMESPACES`、`RCAGENT_WORKSPACE_PRINCIPAL` |
| 会话存储 | `RCAGENT_WORKSPACE_ROOT` 默认是当前目录下的 `var/incident-workspaces`。迁移旧归档时可用 `RCAGENT_PYTHON_REFERENCE` 指向重命名后的 Python 仓库 |
| 并发额度 | `RCAGENT_FAST_MODEL_CONCURRENCY` 为 4，`RCAGENT_STRONG_MODEL_CONCURRENCY` 为 1，`RCAGENT_NATIVE_WORKER_CONCURRENCY` 为 5，`RCAGENT_NATIVE_CONCURRENCY` 为 8 |
| 模型上下文 | `RCAGENT_MODEL_CONTEXT_TOKENS`、`RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS`、`RCAGENT_PLANNER_READ_BUDGET_CHARS` |

使用你信任的 OpenAI-compatible Chat Completions 地址。调查用同一个单调计时起点计算 300 秒交付、200 秒取证、270 秒成稿。更早的任务截止时间会同步缩短三个阶段。

## 输入和归档

自然语言任务接受 `incident_text`、`task` 或 `app_summary`。可以同时传入 `target_cluster`、`target_namespace`、`target_resource`、`query_window`、`review_mode`、`deadline`、`incident_id` 和 `message_id`。时间窗用 Unix 秒或带时区的 RFC3339 时间，键名支持 `start/end` 和 `start_time/end_time`。截止时间是 Unix 秒。

完全明确的单次路径窗口查询可以直接使用结构化输入。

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

运行目录包含 `input.json`、`runtime.json`、`events.jsonl`、`sources.json`、`sources/`、`tasks/`、`checks.json`、`result.json`、`report.md`、`return-receipt.json` 和 `response-completed.json`。报告保留正文、程序核实的数据卡片和待核验范围。数值卡片的 `source_id` 与 JSON Pointer 可定位到原始回执。历史复用还会核对会话访问范围、监控路由和原文 SHA-256。

## 测试与离线回放

```powershell
$env:RCAGENT_PYTHON_REFERENCE = 'D:/Business/Agents/RCAgent-Python'
$env:TMP = (New-Item -ItemType Directory -Force 'var/test-tmp').FullName
go test ./...
.\rcagent.exe --replay 'D:/Business/Agents/RCAgent-Python/var/offline-data/cases' 'var/replay-acceptance'
```

```sh
RCAGENT_PYTHON_REFERENCE=/mnt/d/Business/Agents/RCAgent-Python go test -race ./...
```

回放使用本机 HTTP MCP 服务重放五组固定样本，在新的输出目录生成 `comparison.md`、`comparison.json` 和各轮归档。脚本模型用于验证行为、问答精度、跨轮取证与调用次数。Python 的性能基线使用离线包里保存的验收数据。要采集当前真实模型的 Token 和缓存统计，可用 `--replay-live-model` 让 Go 使用已配置的模型，监控工具仍使用本机录制回执。

### 思考深度与同条件跑分

`RCAGENT_LLM_THINKING` 设置通用思考深度，`RCAGENT_LLM_FAST_THINKING` 和 `RCAGENT_LLM_STRONG_THINKING` 分别覆盖通用值。可用 `off`、`low`、`medium`、`high`、`on`，留空时沿用服务端默认协议字段。阿里云 `deepseek-v4.1-flash-1017` 可用同一模型配置 Fast 为 `off`、Strong 为 `medium`。归档的 `runtime.json` 和 `result.json` 记录各轮的通道与有效模式。

在进程环境配置模型端点、模型名、思考深度和 API Key 后，用 `go run ./cmd/rcagent-benchmark` 启动同条件跑分。传入 `-fixtures`、`-python-repo`、`-python` 和一个新的 `-output` 目录。用 `scripts/benchmark_report.py --help` 查看如何从实测归档生成两张对账表。WSL 三跳和两端竞态测试通过 `bash scripts/test-wsl-gateway.sh` 运行，可传入网关仓库的 WSL 路径。

SQLite 兼容测试以只读方式检查 Python 的历史库，在临时副本上验收读写并跨进程回读。Web 冒烟测试用固定回执验证提交、追问、轮询、取消、冲突、来源预览和分钟曲线。
