# 百炼免费额度抓取 — 调研记录

> 项目已重写为 Go（`quota fetch` / `quota serve`，见 README），早期 Python 脚本与
> `run_free_quota.sh` 已删除；本文只保留仍然有效的调研结论、协议事实与踩坑记录。

## 核心链路（Go 实现，对齐官方 bailian-cli v2.3.1）

1. AK/SK → ACS3-HMAC-SHA256 签名 → OpenAPI `GenerateCLIAccessToken`
   （`modelstudio.cn-beijing.aliyuncs.com/modelstudio/cli/generateAccessToken`，version `2026-02-10`）→ CLI access token
2. 匿名调 `listFoundationModels` 拿全部模型清单（实测无需登录）
3. `Authorization: Bearer <token>` 调 `/cli/api.json` 的**同步** `queryFreeTierQuota`（传模型名列表，一次调用无轮询）
4. 过滤 `quotaStatus == "VALID"` 且 `quotaInitTotal > 0`，输出 model/type/剩余/总额/百分比/到期

已验证接口细节：

```
POST https://bailian-cs.console.aliyun.com/cli/api.json
  ?action=BroadScopeAspnGateway&product=sfm_bailian&api=<URL编码的api名>
  Authorization: Bearer <cli_access_token>
  body: params=<URL编码JSON> + region=cn-beijing
  api=zeldaEasy.bailian-commerce.freeTrial.queryFreeTierQuota
  Data.queryFreeTierQuotaRequest = { models: ["<模型名>", ...] }
模型列表: zeldaHttp.dashscopeModel./zelda/api/v1/modelCenter/listFoundationModels（分页，匿名可用）
响应条目: model / quotaTotal(剩余) / quotaInitTotal(总额) / quotaTotalPercentage /
          quotaValidityPeriod(毫秒时间戳) / freeTierOnly / quotaStatus(VALID=有额度, UNKNOWN=无)
```

- 同步接口字段为 `{model, quotaTotal, quotaInitTotal, quotaValidityPeriod, quotaStatus}`，
  **没有** `quotaTotalPercentage`/`freeTierOnly`（前者自行计算；后者需另调
  `queryFreeTierOnlyStatus` 或带 `needFreeTierOnlyStatus` 的查询）；整数浮点（999668.0）已兼容
- 网页版参考（cookie 认证）：`/data/api.json` + `queryFreeTierQuotaAsyn`（modelType → taskId → 轮询）

## 备选与兜底

- **官方 bl CLI**（`npm install -g bailian-cli`）：token 过期自动用 AK/SK 续期（`refresh-token.ts`），
  命令覆盖 usage stats 等；查额度应使用 `bl auth login --open-api`（AK/SK，免浏览器）
- **Playwright 兜底**（脚本已删）：持久化 Profile 人工登录一次后 headless 抓取——不需要 AK/SK 的路线
- 用完即停状态：`...freeTrial.queryFreeTierInterceptStatus` / CLI `bl usage freetier`
- 余额/优惠券：`https://bailian.console.aliyun.com/data/v2/multiApi.json?_fetcher_=BssOpenAPI-V3__...QueryFreetierInstanceInfo`
- 官方文档：`help.aliyun.com/zh/model-studio/cli/installation`；裁减依据为官方
  modelstudioai/cli v2.3.1 源码（本地副本已删除）

## 凭证

**官方途径**（`bailian.console.aliyun.com/cli`）：`bl auth login --console`（快捷登录）、
`bl auth login --open-api --access-key-id <AK> --access-key-secret <SK>`（非交互）、
`bl auth generate-access-token ... [--security-token <STS>]`（支持 STS）、`bl auth status` 验证。

⚠️ **API Key 边界**（源码核实 + 实测）：usage 命令族（free/freetier/stats/summary/token-plan/
coding-plan）声明 `auth: "console"`，只认配置文件里的 `access_token`，无 API Key 回退；
`--api-key` 登录解锁的是模型调用类命令。实测真实 sk- Key 在模型域 HTTP 200 有效，但作为 Bearer
调控制台网关返回 `BailianGateway.Login.NotLogined`——网关层拒绝 API Key，与源码一致。
API Key 创建后不可再查看明文。

**RAM 合规**：程序化访问用 RAM 用户（官方强烈不建议主账号 AK）；Secret 仅创建时显示一次；
每账号最多 2 个 AK 轮转；官方建议优先 STS（lite 脚本已支持 `ALIBABA_CLOUD_SECURITY_TOKEN`）。
百炼侧授权：`AliyunBailianReadOnlyAccess` 或自定义策略；RamCode = `modelstudio`，自定义 Action 前缀 `sfm:`。

⚠️ `GenerateCLIAccessToken` **未收录在公开 API 目录**（api.aliyun.com 元数据 `ModelStudio/2026-02-10`
38 个 API 中无此动作）——属内部接口，官方仅通过 CLI 命令暴露。Go 工具对它的调用 = 复刻官方 CLI
实现、不绕过任何鉴权。

**RAM 用户路径实测（缺一不可）**：

1. 系统策略 `AliyunBailianReadOnlyAccess` —— 覆盖业务读，**不含** `GenerateCLIAccessToken`；
2. 自定义策略（本账号 `quota-cli-token`）—— `modelstudio:GenerateCLIAccessToken` +
   `sfm:GenerateCLIAccessToken`；缺它时 OpenAPI 返回 `NoPermission`；
3. 百炼控制台把 RAM 用户加入业务空间，页面权限勾「模型用量&免费额度-操作」；
   缺它时网关返回 `BailianGateway.Team.NotAuthorised`（token 能换到但网关拒绝）。

## 交叉验证结论（2026-11-14）

官方页面显示有额度 72 个，工具同期抓到 74 个。全量翻页比对证实多出的 2 个是
`qwen-audio-3.1-realtime-flash/plus`（quotaStatus=VALID、额度真实存在，但官方页面搜不到）——
网页版按 modelType 五类遍历，realtime 模型的能力标签无法归入任何类型而被漏掉。
**按模型名逐个查额度的工具链路比官方页面更全**；官方数字可作下界交叉验证。

## 「用完即停」机制（页面现场捕获）

开启后免费额度用尽即停止服务（403 `AllocationQuota.FreeTierOnly.`），不转计费；
免费额度为中国内地所有业务空间共享。

- **查询**：网页版 `queryFreeTierQuotaAsyn` 按 modelType 五类各发一次
  （`{modelType, needOverviewInfo, needFreeTierOnlyStatus, returnUnissuedModels}`）→ taskId 轮询，
  开关状态随额度条目内联返回；CLI 侧另有同步 `queryFreeTierInterceptStatus`
- **写入**（fetch 钩子捕获）：`batchActivateFreeTierOnly` / `batchDeactivateFreeTierOnly`，
  body `{"Batch...FreeTierOnlyRequest":{"models":[...]}}` → taskId 轮询；批量异步任务模式，
  关闭方向强制弹确认框
- **生效层**：开关存 commerce 侧，推理网关计量时检查——开启且 `quotaTotal=0` 直接拒绝，
  不透传计费，客户端仅靠错误码区分
- **对照**：我们的同步查询响应不含 freeTierOnly 字段；看板如需展示可调
  `queryFreeTierInterceptStatus`

## 测试台：7 类模型调用形状（对齐官方 SDK 文档）

- **文本**：`/compatible-mode/v1/chat/completions`，temperature/top_p/max_tokens/enable_thinking 顶层
- **图像**：qwen-image 同步 `/api/v1/services/aigc/multimodal-generation/generation`，
  图片在 `output.choices[0].message.content[].image`；size/negative_prompt/watermark/prompt_extend/seed
- **视频**：wan3.0 异步 `/api/v1/services/aigc/video-generation/video-synthesis`（X-DashScope-Async）
  + 轮询 `/api/v1/tasks/{id}`；resolution/ratio/duration/audio/prompt_extend/watermark/seed
- **语音识别**：qwen3-asr 走 chat/completions，`input_audio.data` 必须是**完整 Data URI**（无 format）；
  `asr_options: {language, enable_itn}` 顶层，context 需 System Message
- **向量**：`/compatible-mode/v1/embeddings`，`dimensions` 顶层（flash 系列 1024/768/512/256）；
  text_type/instruct 仅 DashScope 原生接口支持
- **语音合成**：CosyVoice 官方走 WebSocket（`wss://…/api-ws/v1/inference`），但有 HTTP 非流式接口
  `POST /api/v1/services/audio/tts/SpeechSynthesizer`（`{model, input:{text, voice, format,
  sample_rate, instruction?}}` → `output.audio.url`），支持 qwen-audio-3.x-tts / cosyvoice-v2/v3(.5)；
  音色与模型必须匹配。**例外**：qwen3-tts-flash 不走该端点（InvalidParameter），走
  multimodal-generation（input 仅 text/voice/language_type，固定 24kHz wav，URL 24h 有效）
- **排序**：DashScope 原生 `POST /api/v1/services/rerank/text-rerank/text-rerank`
  （`{model, input:{query, documents}, parameters:{top_n, return_documents, instruct}}` →
  `output.results[]` 按 relevance_score 降序）；另有 OpenAI 兼容扁平版 `/compatible-api/v1/reranks`；
  gte-rerank-v2 将于 2026-05-30 弃用

**Base URL**：经典域名 `dashscope.aliyuncs.com` 仍是文档主推；`{WorkspaceId}.{region}.maas.aliyuncs.com`
为可选的业务空间级域名，仅限对应空间的 API Key。

**测试台可选模型**（最终口径）：严格按快照类型过滤——text 7 / vision 4 / multimodal 3 / asr 4 /
tts 3 / embedding 1 / rerank 1 = 23 个，保留按名搜索；其余 50 个不可测的原因：realtime WebSocket
族（约 45 个）与 paraformer 录音文件识别 REST 的调用协议不属于这 7 个 REST 形态。
曾试过「本类优先 + 全量可选」分组，已回退——排序页能选 TTS 模型是错误设计。

## 工程演进记录（2026-11-17）

- **quota serve HTTP 层迁 Gin**：server.router()（ReleaseMode + slog 请求日志中间件 + gin.Recovery）；
  handler 全迁 `*gin.Context`；JSON 线格式刻意不变（缩进 + SetEscapeHTML(false)），前端零改动
- **框架化四件套**：TanStack Query 替手写 loading 状态；air 热重载（`.air.toml`，touch 只改 mtime
  不触发 fsnotify）；gin binding tag 替 5 处手写空值检查；openai-go/v3（ChatCompletion 走 SDK
  低层 Post 透传，Embeddings 用类型化参数；图像/视频/TTS/rerank 为 DashScope 原生接口保持手写）
- **视频生成 SSE 进度**：提交立即返回 `{taskId}`，`GET /api/infer/tasks/{id}/events` SSE 推送
  轮询状态（间隔 2s 起指数退避至 15s，终态结束，断开即停）；前端 Steps + 进度条。
  **epoll vs 轮询结论**：epoll 只解决本地 fd 就绪，远端业务事件必须有对端推送通道；百炼视频任务
  对本机工具唯一可行通道是轮询，EventBridge 回调需公网 URL，规模化可升级集中轮询器 + SSE
- **React SPA 单二进制托管**：旧版手写 dashboard/playground/echarts（~1000 行）删除；
  webui.go `//go:embed all:web-ui/dist`（embed 不能跨目录上溯故放模块根，dist 不入库）；
  serve.go NoRoute 分流——/api 或非 GET 保持 JSON 404，其余 SPA 回退 index.html；
  改 React 后入库需 `make web && make build`
- **快照环形保留**：库内恒定 ≤30 份快照。讨论过「slot = id % 30 字面环形」——SQLite 可做但代价高
  （id 回绕破坏时间序、INSERT OR REPLACE 触发 FK CASCADE 删明细、查询端全要适配），最终等价实现：
  Save 事务末尾 `DELETE FROM snapshots WHERE id NOT IN (SELECT id ... ORDER BY id DESC LIMIT 30)`，
  查询端零改动。SQLite 删行不缩文件（页复用）；需真缩手动 VACUUM
- **坑**：pkill 与启动命令合并在一条 shell 里时，启动命令文本会被 pkill 的 `-f` 模式命中，
  把自己整条命令杀掉——kill 与 start 必须分两次调用
