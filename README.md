# RCAgent-Python

RCAgent 用只读 MCP 工具调查运维问题。主控可以直接查指标，也可以把彼此独立的取数任务并发交给 Worker。程序从原始回执提取可核对的事实并检查必答项，最终保存正文和来源。后续问题使用同一调查编号，按访问范围和证据覆盖情况复用历史原文。

## 配置和运行

使用 Python 3.13。在仓库根目录可执行 `poetry install` 安装依赖。当前 Windows 工作区也可直接使用 `var/prd53-tools/python313/python.exe`。首次配置时，从 `.env.example` 创建 `.env`，填入支持流式工具调用的 OpenAI 兼容模型和可用的 Streamable HTTP MCP 地址。联合查询使用 `integrated`，分别配置 Native 和 Business 地址。需鉴权的服务使用对应的 `_TOKEN` 变量。

准备一个 `task.json`，填写调查问题和实际时间窗口。

```json
{
  "incident_text": "请查看 client-a 访问 service-a 时的普通响应时延。",
  "query_window": {"start_time": 1767225600, "end_time": 1767229200},
  "review_mode": "program"
}
```

```powershell
poetry run python -m local_testing.run_investigation var/runs/example task.json
poetry run python -m local_testing.run_investigation --chat
poetry run python -m local_testing.run_investigation --chat --incident-id <调查编号>
```

JSON 入口要求使用新输出目录。也可以在后续输入里传入首轮实际返回的 `incident_id`，用 `message_id` 幂等重试同一条消息。CLI 先打印进度 JSONL，随后打印最终摘要 JSON 和正文。运行目录保存 `report.md`、`result.json`、`events.jsonl`、`sources.json` 和原始工具回执，CLI 最后写入 `return-receipt.json` 与 `response-completed.json`。单轮默认预算为 300 秒。

Windows 上双击 [启动RCAgent.cmd](启动RCAgent.cmd) 或执行 `cmd /c 启动RCAgent.cmd`。Node.js 负责编译页面，启动器通过现有 KylinUbuntu WSL 环境运行同一仓库的 Web 后端。运行记录存于 `var/web/`。传入 `--build-only` 只编译页面，传入 `--check` 检查已配置的 HTTP MCP。WSL 的 Python、Node 和本机联调路径见 [联调清单](local_testing/intranet_acceptance/manifest.json)。

LangGraph 入口是 `graph.py:parent_graph`。使用 Studio 时可执行 `poetry install -E studio` 和 `poetry run langgraph dev`。

## 代码结构

| 位置 | 职责 |
| --- | --- |
| `graph.py`、`config/` | 图入口、模型客户端与运行配置 |
| `workflow/`、`models/` | 主控调度、直查、批量审单、工具批次与成稿 |
| `agents/` | 角色执行、流式模型传输、并发限制与单轮预算 |
| `platforms/` | Native 与 Business MCP 会话、只读工具范围与资源身份校验 |
| `workspace/`、`context/`、`skills/` | 原始证据、事实摘抄、跨轮会话和按需读取的本地指引 |
| `frontend/` | 浏览器界面、本地 HTTP 接口和本地历史 |
| `local_testing/` | CLI、内网预检、回放和回归 |

## 离线验收

从仓库根目录运行。以下命令使用已有回执和脚本模型。

```powershell
$rcaPython = './var/prd53-tools/python313/python.exe'
& $rcaPython -X utf8 -B -m local_testing.check_core_imports
& $rcaPython -X utf8 -B -m unittest discover -s local_testing/tests -v
& $rcaPython -X utf8 -B -m local_testing.replay_prd56
& $rcaPython -X utf8 -B -m local_testing.replay_multiturn
& $rcaPython -X utf8 -B -m local_testing.replay_multiturn_edges
cmd /c 启动RCAgent.cmd --build-only
```

五组标准回放案例与本机 HTTP MCP 回放入口见 [离线数据索引](var/offline-data/README.md)。内网预检和正式联调参数见 [联调说明](local_testing/intranet_acceptance/README.md)。

代码来源见 [NOTICE.md](NOTICE.md)。
