# aihelpmed 日志系统设计

> daemon 的全部运行时行为走结构化日志（stdlib `log/slog`），输出 JSON 到 stderr，
> systemd 部署下自动落入 journald。cli 侧不产生日志——用户面对的错误走 stderr + 退出码。

## 日志约定：直达 slog

**日志直接写 slog 调用，不做事件目录封装**。理由：事件函数无复用（每个只调用一次），
封装换不来维护收益，反而把 `source` 从业务现场替换成封装函数——读者必须回代码追溯。
直达写法下 `AddSource` 天然指向业务现场（如 `application.(*JobService).Put`、
`application.(*ModelService).Execute`），一行日志即可读出"哪个模块发生了什么"。

**输出语言与格式**：msg 与字段值一律英文、纯 ASCII，不带装饰性字符（全角括号、
箭头等）——日志是机器优先的产物，jq/日志平台解析不受干扰。例外只有一类：
`conversation` 的 turns 内容是用户输入数据，原样保留。面向中文用户的文案
（cli stderr 提示、HTTP 错误响应体）不受此约束，也不属于日志。

唯一的辅助设施是 job_id 关联（见下节）与两处值类型辅助
（`rawJSON`：上游 JSON 载荷嵌套输出，避免字符串转义；`truncate`：非 JSON 降级）。

初始化：`setupLogging()`（cmd/aihelpmed/main.go）→ JSONHandler(stderr, `AddSource: true`)，
级别来自 `AIHELPME_LOG_LEVEL`（debug/info/warn/error，默认 info），可加进 `~/.config/aihelpme/env`。

## 事件契约：logging-events.json（唯一权威定义）

**全部事件的目录与 Schema 以 [`docs/logging-events.json`](logging-events.json) 为唯一权威**：
36 个事件，每条含 `name`（事件名）、`plane`（所属平面：lifecycle/job/http/management/freetier）、
`level`、`fact`（表达的事实与触发条件）、`emitter`（发出者：文件+函数，`source` 字段即指向此处）、
`fields`（字段名 → type/required/semantic），以及 job 平面的 `job_id_source`
（implicit=context logger 自动附加 / explicit=显式 attr / none=不关联任务）。

```bash
jq '.events[] | select(.name=="job accepted")' docs/logging-events.json   # 查单个事件契约
jq -r '.events[] | "\(.level)\t\(.name)"' docs/logging-events.json        # 全目录速览
```

**同步规则**：改任何 slog 调用（增删事件、增删字段、改级别）必须同步 JSON，
对照本文件的字段结构（type / required / semantic）与事件清单人工核查。

## 关联契约：job_id 如何贯穿

- **任务平面**：worker 在任务出队时把绑定了 `job_id` 的 logger 写入 context
  （`withJobLogger`）——worker 与模型调用编排内的全部事件自动携带，无需 job_id 形参。
- **HTTP 平面**：中间件在请求 context 放置 jobTrace 收集器；/put、/wait、/stream、/get 的
  handler 把操作的任务 id 记入，出口 `request done` 统一带上（条件字段）。
- **管理平面**（PUT /model、PUT /prompt、freetier hook）：无 job 上下文，以 model 字段关联。

## 一次任务的事实链（五问）

| 问题 | 事件 |
|---|---|
| 1. 请求是否被接受？ | `job accepted`（question_chars、stream；在派发 worker 之前发出，保证 accepted → started 顺序） |
| 2. 任务是否开始执行？ | `job started`（model = **初始首选**模型） |
| 3. 模型调用发生了什么？ | 每次候选尝试一组 `api attempt started`(Debug) / `attempt done`(Info) / `attempt failed`(Error)。切换原因两条专事件：`model unavailable, starting from best candidate`——快照判定当前模型不可用，**此次切换没有失败调用**，原因只能在这里；`quota snapshot unavailable / has no available model, failover degraded`——快照读不到，降级单模型。每次放弃候选另有 `model failed, failover to next candidate`(Warn)。成功后 `model failover`(from/to) 只记录当前模型的状态迁移，成败以 attempt 事件为准 |
| 4. 业务结果是否产生？ | `job result ready`（model = **实际使用**的模型、answer_chars）/ `job failed`（含原因）——语义是"已生成并存入内存队列"，不代表交付 |
| 5. 结果是否完成交付？ | `result sent`（via = wait/get/stream）——**服务端视角**：已写入响应通道。流式观看中途客户端断开不会有 result sent，代之以 `stream aborted by client`(Debug)——"未交付"可观测，而非靠事件缺席推断 |

`job started` 的 model 是初始首选，`result ready` / `attempt done` 的 model 是实际使用——两者不同即发生了切换。

## 生命周期事件

8 个生命周期事件的触发条件与字段见事件契约 JSON（`plane: "lifecycle"`）。
要点：`daemon started` 表示初始化完成但**尚不接受请求**，服务可用以 `service ready` 为准；
`config load failed` / `listen failed` / `serve exited` / `another daemon instance is running`
为启动失败出口（exit 1）；`shutdown requested` → `daemon stopped` 对应干净停机（exit 0）。

## freetier hook：三态而非"已开启"

写入接口是批量异步任务（提交 → taskId → 轮询至终态），日志区分三态：

| 事件 | 含义 |
|---|---|
| `freetier activation submitted` | 任务被接受，但终态载荷未带成员名单——**不宣称生效** |
| `freetier activation confirmed` | successModels 名单明确包含该模型——功能已生效 |
| `freetier activation failed` | 轮询超时、调用出错，或终态名单拒绝该模型 |
| `freetier hook disabled` | 凭证缺失或 CLI token 获取失败，整体禁用（警告一次） |

## 边界：日志不能证明什么

日志是系统自身产生的记录，不是独立的外部证明：

1. **`result sent` ≠ 客户端收到**——只证明服务端写入了响应通道（写错误由 HTTP 层暴露）；
   要证明客户端完整收到需要客户端确认，目前 cli 的退出码是最接近的信号。
2. **`submitted` ≠ 生效**——freetier 的提交与生效是两个状态，仅 confirmed 可信。
3. **`attempt done` ≠ 结果交付**——只是该次模型调用完整返回。
4. **服务可用性的最终裁判是外部探测**（`curl /list`），不是启动日志。

## conversation：调试材料与隐私边界

`conversation` 事件记录每次成功调用的完整对话（system、各轮、回答，附 job_id）。
结果队列只在内存，它是**唯一持久痕迹**，多轮提示词测试的回溯靠它。
它记录"模型交换了什么"，不构成结果经过校验或已交付的证据；且内容**全文入日志**——
用户级 journald 仅本机同用户可读，但真实业务中的敏感输入会随之进入日志，使用时知悉此边界。

## 查询速查

```bash
journalctl --user -u aihelpmed -f                                        # 实时跟随
journalctl --user -u aihelpmed -o cat | grep '"job_id":"<id>"'           # 按任务还原完整事实链
journalctl --user -u aihelpmed -o cat | grep '"msg":"job failed"'        # 失败清单
journalctl --user -u aihelpmed -o cat | grep '"msg":"model unavailable"' # 快照触发的模型切换
AIHELPME_LOG_LEVEL=debug …                                               # 临时开 debug（env 文件可持久化）
```

## 有意不做的事

- **cli 不打日志**：用户面对的输出是回答（stdout）、精简错误（stderr）与 `-v` 的详细原因；
  日志是 daemon 的运维工具，不是交互界面。
- **daemon 不写文件**：stderr 是唯一出口，落盘交给 journald——避免自建日志轮转。
- **不引第三方日志库**：slog + JSONHandler 覆盖全部需求；日志直达 slog，无事件封装层。
  不引入新依赖。
