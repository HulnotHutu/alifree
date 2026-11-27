# aihelpmed 日志系统设计

> daemon 的全部运行时行为都走结构化日志（stdlib `log/slog`），输出 JSON 到 stderr，
> systemd 部署下自动落入 journald。cli 侧不产生日志——用户面对的错误走 stderr + 退出码。

## 设计原则

1. **一个全局 logger，不做注入**。`SetupLogging()` 在 daemon 启动时调用一次
   （`internal/aihelpme/log.go`），通过 `slog.SetDefault` 安装；daemon 与 caller
   的所有代码直接用 `slog.Info/Error/Debug`——7 个端点 + failover + freetier hook
   的规模下，层层传递 `*slog.Logger` 是纯仪式。
2. **JSON 而非文本**。每条日志是独立可解析的 JSON 对象，`jq` 可直接抽取字段，
   journald 里一条事件一行。
3. **六要素齐全**：时间（`time`，slog 自带）→ 来源（`source` 文件：行号，
   `AddSource: true`）→ 级别（`level`）→ 事件（`msg`）→ 上下文（结构化字段）→
   结果与异常（`duration_ms` / `err`）。
4. **字段即契约**：`job_id` / `model` / `status` / `duration_ms` / `err` 全项目统一，
   换任何事件含义不变。

## 初始化与级别

```go
// internal/aihelpme/log.go
SetupLogging()   // daemon 启动时调用一次
```

- JSONHandler → stderr，`AddSource: true`
- 级别来自环境变量 `AIHELPME_LOG_LEVEL`（debug/info/warn/error，默认 info）；
  systemd 部署时加进 `~/.config/aihelpme/env` 即可调整
- 服务由 systemd 托管时 stderr 自动进 journald：`journalctl --user -u aihelpmed -f`
- cli 自动拉起的 detached daemon：stdout/stderr 落 `/dev/null`（日志随宿主消失，
  结果在内存队列里，属有意设计）

## 事件清单

### 请求入口/出口（logRequests 中间件，包裹全部端点）

| 事件 | 级别 | 字段 |
|---|---|---|
| `request start` | Debug | method, path |
| `request done` | Info | method, path, status, duration_ms |

`statusRecorder` 记录实际写出的状态码（含 `WriteHeader` 透传修复——曾因漏透传
导致非 200 被隐式 200），未显式写状态码的 handler 计 200。

### 业务节点（worker）

| 事件 | 级别 | 字段 |
|---|---|---|
| `job started` | Info | job_id, model, prompt_chars, question_chars |
| `job finished` | Info | job_id, model, duration_ms, answer_chars |
| `job failed` | Error | job_id, model, duration_ms, err |
| `worker idle, exit` | Debug | — |

`job finished` 的 `model` 是**实际使用**的模型——failover 后可能与首选不同。

### 外部调用（chatCompletion / chatCompletionStream）

| 事件 | 级别 | 字段 |
|---|---|---|
| `api call start` | Debug | model, workspace, stream, turns |
| `api call done` | Info | model, duration_ms, answer_chars |
| `api call failed` | Error | model, duration_ms, err |

两个实现（阻塞/流式）都用 named return + defer 统一收口：无论哪条路径返回
（成功、配额耗尽、模型不存在、参数错），结果与异常都会被记录一次且仅一次。
failover 算法依赖这一点——每次候选失败都有 `api call failed` 可回溯。

### 模型切换与 freetier hook

| 事件 | 级别 | 字段 |
|---|---|---|
| `model failed, failover to next candidate` | Warn | model, err |
| `model failover` | Info | from, to |
| `model switched`（PUT /model） | Info | model |
| `prompt updated`（PUT /prompt） | Info | prompt_chars |
| `freetier hook: 已为模型提交用完即停开启` | Info | model, resp（含 taskId） |
| `freetier hook: 用完即停开启失败` | Warn | model, err |
| `freetier hook disabled` | Warn（一次性） | reason / err |

### 生命周期（main）

| 事件 | 级别 | 字段 |
|---|---|---|
| `daemon started` | Info | socket, pid, workspace, model, quota_db, call_timeout |
| `shutdown requested` | Info | signal |
| `daemon stopped` | Info | — |
| `config load failed` / `listen failed` / `serve exited` | Error | err |
| `another daemon instance is running` | Warn | socket |

## conversation：多轮对话的持久痕迹

结果队列只存在于内存，daemon 重启即清空——`conversation` 日志因此是**唯一的
持久痕迹**：每次 AI 调用成功后追加一条 Info 事件，`turns` 字段是完整结构化数组
（system、每一轮 user/assistant、最终 assistant 回答）：

```json
{"time":"...","level":"INFO","msg":"conversation","model":"deepseek-v4.1-flash-1017",
 "turns":[{"role":"system","content":"..."},{"role":"user","content":"我叫小明。"},
          {"role":"assistant","content":"你好，小明。"},{"role":"user","content":"我叫什么？"},
          {"role":"assistant","content":"你叫小明。"}]}
```

多轮提示词测试的回溯就靠它：`journalctl --user -u aihelpmed -o cat | grep conversation`。
流式模式同样记录（生成结束后一次性写入）。

## 查询速查

```bash
journalctl --user -u aihelpmed -f                                   # 实时跟随
journalctl --user -u aihelpmed -o cat | grep conversation           # 回溯多轮对话
journalctl --user -u aihelpmed -o cat | jq -r 'select(.msg=="job failed") | [.job_id, .model, .err] | @tsv'   # 失败清单
AIHELPME_LOG_LEVEL=debug …                                          # 临时开 debug（env 文件可持久化）
```

## 有意不做的事

- **cli 不打日志**：用户面对的输出就是回答本身（stdout）与错误（stderr + 退出码），
  日志是 daemon 的运维工具，不是交互界面。
- **daemon 不写文件**：stderr 是唯一出口，落盘交给 journald——避免自己的日志轮转逻辑。
- **不引第三方日志库**：slog + JSONHandler 覆盖全部需求。
