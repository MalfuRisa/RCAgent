# PRD50 内网联调

切到内网后，在仓库根目录的 PowerShell 执行。

```powershell
& ./local_testing/run_intranet_acceptance.ps1
```

脚本使用 WSL `KylinUbuntu` 中已备好的 Python 3.13 和 Node。它先校验冻结的 PRD46、输入和 HTTP 产物，并把本次工作树的产品代码冻结到新批次。双路径和开放题各跑 PRD46、PRD50 一次，两版共用模型、时间窗、HTTP MCP 和运行预算。双路径输入沿用 11 月 24 日原题，开放题只给调查目标、客户端和绝对窗。预检先从 rd2 Querier 取独立原值，再验证业务 MCP 的返回，评分依据单独存放。

默认模型是清单所列的本机权重，由 WSL 内仅侦听回环的模型服务加载。运行阶段使用现有本机文件。若已有允许处理本批数据的内网兼容模型，可在 Git 忽略的 `var/prd50-prepared/model.env` 配置它。字段使用现有命名。

PRD50 正式对照运行入口时加 `-AliTokenPlan`。该选项读取现有本地凭据，使用阿里云北京兼容端点与 `deepseek-v4.1-flash`，并记录配置标记 `1017`。

只复测 PRD50 双路径题时，在入口加 `-AliTokenPlan -Run path-prd50`。脚本会为复测建立新归档。

```dotenv
RCAGENT_LLM_BASE_URL=http://<内网或本机地址>/v1
RCAGENT_LLM_MODEL=<已配置的模型名>
RCAGENT_LLM_API_KEY=<现有凭据>
```

同一配置文件可用 `RCAGENT_PRD50_BUSINESS_MCP_URL`、`RCAGENT_PRD50_NATIVE_MCP_URL` 以及各自的 `_TOKEN` 字段指定已部署的同版 HTTP MCP。未配置的服务由脚本在本机启动，端口动态分配。日志与收尾只涉及本批拥有的进程。

Controller 的 NodePort 连接失败时，清单可指定同一 Kubernetes Service 的本机回环转发。脚本验证 Controller 的 HTTP 健康检查并记录实际路由，批次结束后关闭该转发。

终端打印新批次的绝对归档路径。先看 `summary.json` 和 `preflight/stages.json`。每个个案保留原题、`console.log`、`run.json`、实际 `body.md` 和 `graph/` 原始记录。业务验收用 `preflight/independent-truth.json` 逐项核对正文。双路径满分 11 项。开放题分别核对两个关键现象的范围、时点或数值、来源，以及有没有无依据的原因判断。依次记录完整可用答案的 300 秒交付目标和 150 秒观察值。

历史窗口样本不足时，该批会在取数预检留档退出。需要换窗时，在 `cases/` 里同步更新两道题的绝对时间窗和题面时间。预检会重新从 Querier 获取同窗评分依据。

`-CheckLocal` 可单独检查本机文件和两套 HTTP MCP 的启动与发现。`-CheckModel` 只发送一个无业务数据的合成工具调用，用于确认模型兼容性。
