# DashScope / 百炼工具集

Go 实现的工具集：**终端 AI 异步问答（aihelpme）** 与 **百炼免费额度 CLI 与本地看板（quota）**，以及通过 `curl` 测试 DashScope / Model Studio API 的参考文档。

详细文档：

- [docs/aihelpme.md](docs/aihelpme.md) —— aihelpme 用法、配置、调试接口、流式模式、systemd 部署与生命周期（SIGTERM → exit 0）
- [docs/flow.md](docs/flow.md) —— aihelpmed 任务执行主流程：提交/执行/交付三段式协作、failover 循环、保护探测触发时机
- [docs/strategy.md](docs/strategy.md) —— 模型自动切换（额度耗尽 failover）的算法思路、实现与实测效果
- [docs/logging.md](docs/logging.md) —— 日志系统设计：直达 slog 约定、job_id 关联契约、五问事实链、日志边界
- [docs/logging-events.json](docs/logging-events.json) —— 日志事件契约（机器可读）：36 个事件的字段、类型、必需性与语义
- [docs/dashscope-api.md](docs/dashscope-api.md) —— DashScope / Model Studio API 的 curl 参考（模型列表、可用性检查、原生 Generation API 等）

## 目录

- [目录结构](#目录结构)
- [构建与测试](#构建与测试)
- [终端 AI 异步问答（aihelpme）](#终端-ai-异步问答aihelpme)
- [免费额度 CLI（quota fetch）](#免费额度-cliquota-fetch)
- [额度看板（quota serve）](#额度看板quota-serve)
- [准备凭证](#准备凭证)
- [定时抓取（cron）](#定时抓取cron)
- [License](#license)

## 目录结构

```text
dashscope-call/
├── cmd/quota/            # 入口：quota fetch / serve / history
├── cmd/aihelpme/         # cli：有输入即提问 / 无输入取回答
├── cmd/aihelpmed/        # daemon 入口（组合根：装配控制层/服务层/数据交互层并监听 unix socket）
├── internal/
│   ├── interfaces/http/  # 控制层：aihelpme daemon 的 HTTP 端点（编排 service）
│   ├── application/      # 服务层：JobService（队列/worker）、ModelService（切换/failover + 账户保护规则）、消费方定义的端口（ports.go）
│   ├── domain/           # 领域层：job（实体/存储端口/组装策略）、model（实体/候选与处置策略）
│   ├── infrastructure/   # 数据交互层：persistence（内存任务存储、quota 快照）、ai（推理 HTTP、控制台网关适配）、socketrpc（cli RPC）
│   ├── config/           # aihelpme 配置加载与凭证查找
│   ├── bailian/          # ACS3 签名、CLI token、控制台网关、额度快照
│   ├── dashscope/        # 模型推理客户端（OpenAI 兼容 + DashScope 原生）
│   ├── store/            # SQLite 存储（snapshots + model_quotas 两表；schema 迁移见 store/migrations/*.sql）
│   ├── format/           # K/M 数字与到期日格式化
│   └── app/              # cobra 命令、Gin 服务、推理代理、SSE 任务进度、内嵌看板/测试台页面（static/*.html）
├── docs/                 # 详细文档（aihelpme、flow 主流程、logging 事件契约、DashScope API curl 参考、ROUTE/status 调研记录）
├── data/                 # SQLite 库（运行时生成，已 gitignore）
└── Makefile
```

## 构建与测试

需要 Go 1.24+（模块代理不通时可设 `HTTPS_PROXY` 指向本地代理）：

```bash
make build     # 构建 bin/quota、bin/aihelpme 与 bin/aihelpmed
make test      # 单元测试
make vet fmt   # 静态检查与格式化
```

看板与测试台是内嵌单页（`internal/app/static/*.html`，ECharts vendor 进二进制、离线可用）：改完页面重新 `make build` 即可。

## 终端 AI 异步问答（aihelpme）

docker 式的 cli/daemon 结构：`aihelpme` 是薄客户端，`aihelpmed` 是常驻 daemon，队列和结果全部保存在 daemon 内存里，不落盘。daemon 内部按四层组织——控制层（HTTP 端点：解码校验 → 编排 service）→ 服务层（JobService 队列与 worker、ModelService 切换/failover/账户保护）→ 领域层（job 状态机实体由 Job 自己管理生命周期、模型调用的候选与处置策略）→ 数据交互层（推理 HTTP、quota 快照、控制台网关、cli RPC）；详见下方目录结构与 [docs/aihelpme.md](docs/aihelpme.md)。

```bash
aihelpme "Go 里怎么原子地交换两个 int？"   # 提问：config.yaml stream:true 时逐字输出，否则阻塞至多 5s
cat big_doc.txt | aihelpme "总结这份文档"  # 管道内容拼在问题后
aihelpme                                   # get：无输入即取最新回答，未就绪提示稍等
aihelpme -v                                # 详细模式：错误时附带底层原因（可与任一用法组合）
aihelpme --help                            # 用法说明
```

**详细文档见 [docs/aihelpme.md](docs/aihelpme.md)**：config.yaml 配置（支持 `AIHELPME_*` 环境变量覆盖）、调试接口（`/list`、`/model`、`/prompt`）、流式模式、slog 日志（事件契约见 [docs/logging-events.json](docs/logging-events.json)）、systemd 部署与生命周期（SIGTERM → exit 0）。

## 免费额度 CLI（quota fetch）

查询当前账号有哪些模型有免费额度、还剩多少、何时到期：

```bash
./bin/quota fetch            # 文本表格，按剩余比例升序（最紧张在前）
./bin/quota fetch --json     # JSON 输出
./bin/quota fetch --save     # 保存到 SQLite 库（cron / 看板刷新用）
./bin/quota fetch --ak <ID> --sk <Secret>   # 也可直接传参（不推荐，会进 shell 历史）
./bin/quota history          # 查看最近的抓取记录
```

### 用完即停（freetier）

控制模型的「用完即停」开关：开启后该模型免费额度用尽时推理网关直接返回 403（`AllocationQuota.FreeTierOnly.`），**不会转按量计费**——防止超额调用的第一道闸门。写入为批量异步任务（提交 models → taskId → 自动轮询确认）：

```bash
./bin/quota freetier                       # 查询账户级拦截标志
./bin/quota freetier qwen3.8-flash         # 查询指定模型状态
./bin/quota freetier --enable qwen3.8-max  # 开启（防超额，推荐）
./bin/quota freetier --disable kimi-k3     # 关闭（额度用尽后转按量计费）
```

注意：`--disable` 后免费额度用尽即产生真实费用；开关状态也可在官方控制台「费用用量 → 免费额度」页核对。

文本输出示例：

```text
免费额度：82 个模型有额度（共 365 个模型）
model                               type      remaining  total    %  expires
qwen3.7-flash-2026-07-15            Text          677.2K  1M   67.7  2026-10-23
qwen3.8-max                         Text          999.7K  1M  100.0  2026-11-01
qwen3.8-flash                       Text               1M  1M  100.0  2026-11-25
```

JSON 输出结构（`--json`，与旧版 Python 工具的归档格式完全一致）：

```json
{
  "fetched_at": "2026-10-17T00:29:30+08:00",
  "source": "https://bailian-cs.console.aliyun.com/cli/api.json?action=...",
  "summary": { "totalModels": 365, "withQuota": 82 },
  "models": [
    {
      "model": "qwen3.7-flash-2026-07-15",
      "type": "Text",
      "remaining": 677194.0,
      "total": 1000000.0,
      "remainingPercent": 67.7,
      "expires": "2026-10-23"
    }
  ]
}
```

退出码：`0` 成功；`1` 服务/网络错误或缺少凭证（服务端错误码原样透出）。

### 原理

`internal/bailian` 组合三条接口（对齐官方 [modelstudioai/cli](https://github.com/modelstudioai/cli) 的实现）：

1. 用 AK/SK 做 ACS3-HMAC-SHA256 签名，调用 OpenAPI `GenerateCLIAccessToken` 换取 CLI access token；
2. 匿名调用控制台网关的 `listFoundationModels` 获取模型清单；
3. 带 `Authorization: Bearer <token>` 调用 `queryFreeTierQuota` 获取额度，过滤出 `quotaStatus=VALID` 且额度大于 0 的模型。

更完整的接口调研记录（含网页版 cookie 接口、官方 CLI 源码结论、凭证合规路径）见 `docs/status.md`。

## 额度看板（quota serve）

本地起一个小服务，把 SQLite 里的最新额度快照渲染成可搜索、筛选、排序的网页表格：

```bash
./bin/quota serve            # 默认 http://127.0.0.1:8377
./bin/quota serve --port 9000 --open
```

- 数据源是项目内的 SQLite 库 `data/quota.db`（`--db` / `BAILIAN_DB` 可改，WAL 模式）；
- 首次打开库时，会把旧版 JSON 归档（`~/.local/share/bailian-quota/free-quota-*.json`）一次性迁入，旧文件保留不动；
- 页面右上角的「刷新」按钮抓取一次并写入库，需要凭证（见下节）；
- **可视化面板**（ECharts vendor 进二进制）：各类型剩余额度、到期时间分布、剩余比例分布、快照历史趋势（随 cron 每日抓取自然生长）；前三张图跟随当前筛选视图；
- **模型测试台**（`/playground`）：七大模型类型各自的输入/输出形态与官方参数——文本对话、文生图/视频生成（提交立即返回，进度经 SSE 实时推送）、图+文理解、语音识别、语音合成、向量相似度、排序；走服务端代理 `/api/infer/*`，`DASHSCOPE_API_KEY`（sk-）只在服务端使用，凭证文件加一行即用；
- 列表支持搜索、类型筛选、点表头排序与分页（每页 20/50/100 可选），筛选或排序变化自动回到第一页；
- 服务只绑定 `127.0.0.1`，凭证只在服务端进程内使用，不会发送到浏览器；
- HTTP API：`GET /api/quota`（最新快照 JSON）、`GET /api/history`（抓取历史）、`POST /api/refresh`（抓取并入库）；
- 页面顶部显示快照时间并提示是否过期；「即将到期 / 已过期」按本机日期实时计算，统计条可直接点击筛选。

## 准备凭证

需要一对阿里云 AK/SK（AccessKey ID / Secret），建议在 [RAM 控制台](https://ram.console.aliyun.com) 创建**专用 RAM 用户**并挂 `AliyunBailianReadOnlyAccess`，不要使用主账号 AK（官方强烈不建议）。API Key（`sk-`）**不能**用于查询免费额度——控制台网关会拒绝（返回 `BailianGateway.Login.NotLogined`）。

> **RAM 用户两条额外配置**（缺一不可，2026-10-27 实测）：
> 1. `AliyunBailianReadOnlyAccess` **不含**换 CLI token 的内部动作 `GenerateCLIAccessToken`，需另建自定义策略允许 `modelstudio:GenerateCLIAccessToken` 与 `sfm:GenerateCLIAccessToken`（本账号已建 `quota-cli-token`）；
> 2. 在百炼控制台「右上角 管理 → 账号管理 → 添加用户」把该 RAM 用户加入业务空间，并勾选页面权限（至少含「模型用量&免费额度-操作」），否则网关返回 `BailianGateway.Team.NotAuthorised`。

凭证读取顺序：`--ak/--sk` 参数 > 环境变量 `ALIBABA_CLOUD_ACCESS_KEY_ID/SECRET`（及可选 `ALIBABA_CLOUD_SECURITY_TOKEN`）> 凭证文件中的同名键。凭证文件默认 `~/.config/bailian-quota.env`（可用 `--env-file` 或 `BAILIAN_ENV_FILE` 覆盖）：

```bash
mkdir -p ~/.config
cat > ~/.config/bailian-quota.env <<'EOF'
ALIBABA_CLOUD_ACCESS_KEY_ID=LTAI...
ALIBABA_CLOUD_ACCESS_KEY_SECRET=...
EOF
chmod 600 ~/.config/bailian-quota.env
```

## 定时抓取（cron）

```bash
( crontab -l; echo "15 9 * * * cd /path/to/dashscope-call && ./bin/quota fetch --save" ) | crontab -
```

数据落在 `data/quota.db`（含 `-wal` / `-shm` 两个 WAL 伴生文件），每次抓取新增一份快照，历史可用 `quota history` 或直接 SQL 查询：

```sql
sqlite3 data/quota.db 'SELECT id, fetched_at, with_quota FROM snapshots ORDER BY id DESC LIMIT 5;'
```

旧版 JSON 归档目录 `~/.local/share/bailian-quota/` 仅作为迁移来源，迁移完成后可自行处理。

### 注意事项

- AK/SK 是唯一能无人值守查询免费额度的凭证；浏览器授权（官方 `bl auth login --console` 流程）也可查询，但 token 会过期、需人工重新授权；
- 不要把真实 AK/SK 提交到 Git 仓库（`.gitignore` 已排除 `*.env`）；
- `GenerateCLIAccessToken` 是控制台内部接口（未收录在公开 API 目录），本工具复刻的是官方 CLI 的实现；如需完全文档化的路径，可安装官方 CLI 使用 `bl usage free`（详见 `docs/status.md`）。

## License

本项目遵循 Apache License 2.0。
