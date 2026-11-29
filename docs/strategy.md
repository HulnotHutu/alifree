# aihelpmed 模型自动切换策略

> 解决的痛点：`insufficient_quota` 报错后，需要手动「打开 quota 看板 → 查哪个模型还有额度 →
> 复制模型名 → 改 config.yaml → 重启 aihelpmed」五步人工操作才能恢复。
> 本文记录自动切换（模型 failover）的思路、实现与实测效果。

## 问题与目标

免费额度天然会耗尽与到期，而 `model` 配置是静态的——静态配置遇动态额度，失败是必然事件。
目标不是预测哪天耗尽，而是让失败本身变得无害：**请求自动落到下一个可用模型上，用户无感**。

## 决策维度映射

| 维度 | 含义 | 本策略的实现 |
|---|---|---|
| 目标 | 希望达到什么效果 | `insufficient_quota` 不再是终点，请求自动落到可用模型 |
| 策略 | 依据什么原则分配 | 资源感知 + 失败转移，优先剩余额度多的模型 |
| 算法 | 如何实现这个原则 | quota 库快照排序（剩余降序、过滤过期）+ 错误码触发的候选链重试 |
| 选择 | 选中哪个对象 | 可用列表里第一个调用成功的模型 |
| 调度 | 如何安排任务 | 请求内切换重试；成功后 daemon 当前模型切到实际使用者，后续任务延续 |

未使用的维度及原因：顺序/时间（模型切换无队列语义）、公平性（额度是消耗性资源，均衡反而加速全面耗尽）、时限（单请求内 failover 本身就是最急迫的事）、位置（单机单 daemon，无亲和性问题）。

## 算法

### 候选生成（资源感知）

可用候选来自 quota 工具的 SQLite 最新快照（`AvailableTextModels`）：

1. 类型 = Text（快照的类型归一口径）；
2. 剩余额度 > 0；
3. **过期过滤**：`expires` 能解析为日期且早于今天则排除（`-` 等无法解析的值保留，交给调用验证）；
4. 按剩余额度降序——额度最多的排最前。

资源感知规则：**当前生效模型不在候选里（已耗尽 / 已过期 / 已下线）时，候选列表直接从最优模型开始**——跳过一次注定失败的调用，而不是先错再改。

### 触发与终止

| 错误类别 | 处理 |
|---|---|
| 额度耗尽（`insufficient_quota`）、模型不存在（`model_not_found`）、不支持该调用形态（如 `invalid_parameter_error`，快照类型归并不精确，"Text" 里混有非 chat 模型）、用完即停拒绝（`AllocationQuota.FreeTierOnly`） | **切换下一个候选重试** |
| 认证类（`InvalidApiKey` / `InvalidAccessKeyId` / `NoPermission`） | **终止**——换任何候选都会复现 |
| 用户取消（Ctrl-C → context 取消） | **终止**——用户已放弃本次请求 |
| 流式模式下已向终端推送过增量 | **终止**——输出无法回收，返回已收到的部分 + 错误 |
| 全部候选失败 | 返回最后一个错误（原样透出，含服务端 message） |

放宽的依据：快照的类型归并不精确，"Text" 里混着不支持 chat 的模型，它们的报错千奇百怪
（实测 `invalid_parameter_error: url error`）——如果只对配额类错误切换，链会在这些模型上中断。
因此策略是**白名单终止、其余全试**：认证错误是唯一确定换模型必复现的类别。

### 算法说白了

整个流程用大白话讲就是四步：

1. **列名单**。查额度库，把「还有额度、没过期」的模型按剩余额度从多到少排一个名单。
   当前正在用的模型如果在名单里就排第一；如果它已经耗尽/过期/下线（不在名单里），
   就直接从名单第一名开始——省掉一次注定失败的调用。

2. **挨个试**。按名单顺序发起请求：
   - 成功 → 用这个回答，并把当前模型记住切过去（下次还优先用它）；
   - 失败 → 换名单里的下一个。额度用完、模型名字不存在、这个模型压根不能聊天，
     都算失败，都换。

3. **两种情况不换，直接停**：
   - 报的是 Key 无效 / 没权限——换一百个模型也是这个错；
   - 你按了 Ctrl-C——人都不看了，没必要再跑。
   另外流式模式下，只要已经往屏幕上吐过字，也不会再换（换模型等于从头再来一遍，
   屏幕上会出现重复内容），此时把已经收到的部分和错误一起返回。

4. **全失败**。名单上所有人都试挂了，就把最后一次的真实错误原样报出来——
   不吞错，你至少知道到底错在哪。

实测那次跑的就是这个名单：两个假模型（名字是编的）→ 一个不能聊天的模型 →
真的 kimi-k3.1-pro。前三个报错自动跳过，第四个答出 "2"，并且当前模型切到了它。

### 状态迁移

成功后 `setModel(实际使用的候选)`：

- 后续任务延续使用新模型（`GET /info`、`GET /model` 的 `current` 即时反映）；
- daemon 重启后回落 config.yaml 的 `model`（内存语义，与 `PUT /model` 一致）；
- `PUT /model` 的语义变为「设定首选」——首选失败时自动降级兜底，而不是死在首选上。

## 实现

```
work() ──▶ callWithFailover(ctx, streamCh, stream, msgs)
              │
              ├─ AvailableTextModels(quota_db)      # 候选生成 + 过期过滤 + 降序
              ├─ 资源感知：当前模型不在候选中 → 从最优开始
              │
              └─ for cand in cands:
                    ├─ stream ? chatCompletionStream : chatCompletion
                    ├─ err == nil        → setModel(cand)，返回
                    ├─ authErr / ctx.Done → 终止
                    ├─ stream && sent    → 终止（增量已输出）
                    └─ 其余              → 记 warn 日志，下一候选
```

- 候选生成与过期过滤：[internal/infrastructure/persistence/quota_repository.go](../internal/infrastructure/persistence/quota_repository.go) `Available`（实现 domain/model 的 Snapshot 端口）
- 算法主体：[internal/application/model_service.go](../internal/application/model_service.go) `ModelService.Execute`（决策表与候选策略见 [internal/domain/model/selector.go](../internal/domain/model/selector.go)）；
  worker 的单轮/流式两分支统一经它调用，`job.Stream` 决定走 SSE 流式还是阻塞调用
- 开关：config.yaml `auto_model`（默认 `true`；关闭时退回「单模型 + 原样报错」）
- 配置读取：config.yaml 为快照式加载，`auto_model` 改后需重启 daemon
- 日志：每次切换记 `model failed, failover to next candidate`（含原模型与错误）与
  `model failover`（from/to），journald 可回溯
- `/info` 的 `model` 组新增 `auto_model` 字段，可在线查看开关状态

## 效果（实测，2026-11-27）

构造验证环境：quota 库中注入两个假模型（`fake-model-aaa` 9M / `fake-model-bbb` 8M，
按剩余额度排到最前），当前模型设为 `fake-model-aaa`，真实模型垫底。

提问 `1+1=? 只回答数字`，journald 记录的完整切换链：

```text
model failed, failover to next candidate   fake-model-aaa   model_not_found: Model not exist.
model failed, failover to next candidate   fake-model-bbb   model_not_found: Model not exist.
model failed, failover to next candidate   decision-model   invalid_parameter_error: url error
model failover                             from fake-model-bbb → to kimi-k3.1-pro
（回答 "2" 正常返回，daemon 当前模型已切至 kimi-k3.1-pro）
```

三个坏候选（两个假模型 + 一个不支持 chat 的 "Text" 模型 `decision-model`）全部被跳过，
用户拿到正确回答。切换后状态持久于 daemon 生命周期：后续任务直接使用 `kimi-k3.1-pro`。

修复前后的对比：

| | 修复前 | 修复后 |
|---|---|---|
| 额度耗尽时 | 报错 `insufficient_quota`，用户介入 | 自动切换，回答正常返回 |
| 用户操作 | 打开看板查额度 → 复制模型名 → 改配置 → 重启，共 5 步 | 0 步 |
| 恢复耗时 | 分钟级（人工） | 秒级（同请求内重试） |

## 边界与已知限制

1. **快照滞后**：候选列表来自 quota 快照，耗尽可能先于快照刷新发生——策略因此以实际
   调用失败为触发（快照只决定候选顺序，不决定成败）；`quota fetch --save`（cron）刷新即生效。
2. **流式已输出即不可重试**：增量一旦推给终端，换模型会产生重复输出——此时返回部分
   结果 + 错误，由用户决定是否重跑。
3. **候选全失败**：所有候选都不可用时返回最后一次的真实错误，不吞错。
4. **PUT /model 的首选也会被自动降级**：有意设计——首选语义是「优先」而非「锁定」。
5. **非 chat 的 "Text" 模型**：quota 快照无法区分它们，只能靠调用失败发现——每张快照
   第一次轮询到这类模型时会浪费一次请求，之后 `setModel` 会记住可用的那个。
