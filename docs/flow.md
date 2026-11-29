# aihelpmed 任务执行主流程

godoc 回答"组件是什么、负责什么"（各包的 Package/Type 注释）；本文回答"组件如何协作完成一次提问"——以主用例为线索的端到端流程。以下全部按当前代码核实（`internal/` 各文件），事件名与 [logging-events.json](logging-events.json) 一致。

## 总览：异步三段式

任务提交、后台执行、结果交付是三个分离的阶段，通过 `job_id` 关联——它们不是一条同步调用链，而是一个异步业务过程：

```text
提交  aihelpme cli ──▶ socketrpc ──▶ POST /put ──▶ JobHandler.Submit ──▶ JobService.Submit
                                                     入队 + 注册等待者 ──▶ 返回 job_id
执行  worker（Work 串行出队）──▶ JobService.Execute 五步 ──▶ ModelService.Execute 候选循环
            ──▶ domain/model 决策策略 + infrastructure/ai 推理
交付  GET /wait（阻塞）│ GET /stream（SSE）│ GET /get（一次性取走）──▶ result sent
```

队列与结果全部保存在 daemon 内存，不落盘——状态随 daemon 进程消亡（与容器状态随 dockerd 消亡同理）。

## 提交段：问题进入队列

1. `aihelpme "问题"` 调 `internal/infrastructure/socketrpc` 的 `Client.Put`，经 unix socket 向 daemon 发 `POST /put`。daemon 未运行时返回简洁错误并附启动提示——**cli 不自行拉起 daemon**（脱离 systemd 管理的进程不可控，见 [aihelpme.md](aihelpme.md) 的部署章节）。
2. `JobHandler.Submit`（interfaces/http/job_handler.go）解码请求、校验问题非空，调用 `JobService.Submit`。控制器只做接入与转换，业务规则在服务层。
3. `JobService.Submit`（application/job_service.go）：
   - `job.New` 构造排队任务——job_id 由领域层生成（时间戳前缀 + 随机后缀）；
   - 任务入队（`job.Repository.Enqueue`），同时注册两条交付通道：Wait 等待者 channel 与流式增量管道（所有任务都注册，完成时关闭以触发 done）；
   - 记录 `job accepted`（先于 worker 启动，保证 accepted → started 顺序）；
   - daemon 空闲时 `go Work()` 拉起 worker——任意时刻至多一个 worker，队列取空即退出。
4. 端点返回 `{id, stream}`。**HTTP 200 只表示"请求被接受"**，任务进展由任务自己的事件链表达。

## 执行段：worker 驱动五步流程

`JobService.Work` 串行出队，每个任务进入 `Execute` 的五步：

```text
Execute(j)
 ├─ 1. StartJob       Job 状态机 queued → running（转换规则在实体上，非法转换返回错误）；
 │                    记 job started（携带当前模型、prompt/question 字符数）
 ├─ 2. model.Execute  ModelService.Execute 候选循环（见下）
 ├─ 3. 失败收尾        result.Err != nil → FailJob：running → failed、job failed、保存、发布，返回
 ├─ 4. SaveResult     保存终态任务 + job result ready（语义锚点：答案已生成并入库，≠ 已交付）
 └─ 5. PublishResult  唤醒 Wait 等待者、关闭流式增量管道（交付确认由 HTTP 控制层记录 result sent）
```

### ModelService.Execute 的候选循环

每次模型调用（application/model_service.go + domain/model/policy.go）：

1. **选候选**：`selector.Select` 经 `QuotaSnapshot` 端口读 quota 工具 SQLite 的最新快照，`model.Candidates` 排序——当前模型在前，其余按剩余额度降序。快照缺失/不可读/为空时降级为仅当前模型（记 warn 事件，降级不阻塞调用）。
2. **资格判断**：逐候选过 `policy.Eligible`——候选必须出现在本次快照名单里。当前模型不在名单时记 "model unavailable, starting from best candidate" 后跳过（这次切换没有失败调用，原因只在这里可表达）。
3. **执行**：通过资格检查的候选交给 `ModelExecutor.Execute`（infrastructure/ai，DashScope compatible-mode HTTP）。stream=true 时每个增量经 `PushDelta` 推进流式管道；管道满（无人观看）时丢弃，worker 不被阻塞。
4. **失败处置**：每次失败过 `failoverPolicy.ShouldFailover` → `model.DispositionOf` 决策表：
   - **TryNext**——额度耗尽、模型不存在等模型级错误：记 warn，换下一候选（lastErr 保留）；
   - **StopFailover**——认证类错误（换任何候选必复现）或用户取消（ctx 已取消）：终止链；
   - **StopDelivered**——流式增量已推送（终端输出无法回收）：终止链，返回部分答案 + 错误。
5. **成功**：经失败切换上来的模型迁移 current（`SetCurrent`）并记 `model failover`；记 `conversation`——完整对话（system、各轮、回答）的唯一持久痕迹。

全部候选失败时返回最后一条上游错误（原样透传，不吞错），进入五步的第 3 步失败收尾。

### 用完即停保护探测（ProtectionProbe）何时执行

**不是定时任务，也没有失败后补偿重试——模型成为 current 的时刻触发**，共三个入口：

- daemon 启动：组合根对配置模型触发一次（cmd/aihelpmed/main.go）；
- `PUT /model` 切换成功后（`Switch` → `SetCurrent`）；
- failover 迁移 current 时（候选循环内的 `SetCurrent`）。

每模型进程内至多探测一次（probeDone 表）；系统性失效（凭证缺失、token 无效）粘滞禁用探针。结论三态：**confirmed**（上游终态名单明确包含）/ **failed**（名单拒绝或激活调用失败）/ **submitted**（名单缺席——只如实记录"任务被接受"，不宣称生效）。判定规则在领域层 `model.InterpretProtectionOutcome`；上游 JSON 线格式由适配器 infrastructure/ai 解析为中性结构 `ProtectionTerminal`，域逻辑不接触线格式。

## 交付段：结果离开 daemon

| 路径 | 行为 | 交付语义 |
|---|---|---|
| `GET /wait?id=` | 阻塞至终态（上限 waitMax=1m；cli 侧 `Ask` 只等 5s，超时后稍后用裸 `aihelpme` 取） | 交付后从 finished 移除（RemoveFinished），只此一次 |
| `GET /stream?id=` | SSE 逐 delta 推送，done 事件收尾 | 客户端断开只停止观看（stream aborted by client），worker 继续，答案落入 finished 仍可取 |
| `GET /get` | 取走最新一份终态任务 | TakeFinished 移除，只消费一次 |

`result sent` 事件由 HTTP 控制层在写响应通道时记录——service 层的 `job result ready` 只代表"答案已生成并入库"，两者之间的边界是刻意的（见 [logging.md](logging.md)）。

## 组件分工速查

| 组件 | 位置 | 职责一句话 |
|---|---|---|
| `Client`（Put/Wait/Stream/Get） | infrastructure/socketrpc | cli 侧 RPC 传输；daemon 未运行时给启动提示 |
| `JobHandler` / `ModelHandler` | interfaces/http（包名 httphandler） | 解码、校验、响应编码、状态码映射；不持有业务流程 |
| `JobService` | application | 接受提交、worker 驱动五步、交付协调、优雅停机取消 |
| `ModelService` | application | 候选循环、failover、current/prompt 状态、保护探测 |
| `Job` 实体 | domain/job | 任务实体 + queued→running→done/failed 状态机（转换规则在实体上） |
| `Candidates` / `Eligible` / `DispositionOf` / `InterpretProtectionOutcome` | domain/model | 一次模型调用的决策策略（排序、资格、失败处置、保护判定） |
| `ModelExecutor` / `ProtectionProbe` / `QuotaSnapshot` | application/ports.go | 消费方定义的端口（Go 惯例：接口属于消费方） |
| `AIClient` / `ConsoleProtectionProbe` | infrastructure/ai | 推理 HTTP、控制台网关适配器（含线格式解析） |
| `MemoryJobRepository` / `QuotaSnapshotRepo` | infrastructure/persistence | 内存任务存储 / SQLite 快照读取 |
