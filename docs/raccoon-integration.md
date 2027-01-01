# 商汤小浣熊原生 OAuth 接入

协议依据：桌面客户端 1.3.9（`@raccoon/office-desktop` 1.3.9、box-agent 1.0.10、openai-python 2.8.0、CPython 3.12.16）。文末记录了实际验证的账号范围、模型和能力。

## 账号管理

1. 在官方桌面客户端正常登录，取得本人当前有效的 `auth.json`。
2. Sub2API → 账号管理 → 添加账号 → 商汤小浣熊。
3. 选择凭证 JSON（支持文件选择），或显式粘贴 `office-raccoon://auth/callback?code=…` / 新授权码。
4. 选择账号代理、分组、并发及模型映射后保存。服务端用所选代理调用官方 `user_info` 校验；浏览器不持久保存小浣熊凭证。
5. API Key 绑定该分组，验证三个入口。默认模型 `sn-deepseek-v4-1-flash-1017` 是否可用仍取决于账号权限及上游状态。

标准计费模式继续使用 Sub2API 的分组/渠道定价配置；原生模型 ID 没有内置官方按量价格时，应由部署者配置价格，不把其他供应商的价格自动冒充为本平台价格。

原生小浣熊分组的 `/v1/messages` 与其他非 OpenAI 供应商一致，不依赖会被清空的 OpenAI 专用 `allow_messages_dispatch` 开关。Composite 的单目标或全部原生供应商候选同样放行；只要候选混有 OpenAI，仍保留分组显式授权，不降低已有权限约束。

小浣熊使用独立的原生模型目录，不继承 Anthropic 或直连 DeepSeek 的默认白名单。创建和编辑页复用现有模型白名单/映射控件；可为已授权的原生模型配置调用别名。模型名称配置正确不代表账号拥有该模型权限，仍须真实请求验证。

管理端点：`POST /api/v1/admin/accounts/raccoon/prepare`（管理员会话、no-store、1 MiB 请求上限）。`credentials` 和 `callback` 二选一，`proxy_id` 可选。

回调归安装客户端所有，本项目不改操作系统协议注册。若授权码已被客户端兑换，请导入新的客户端凭证，不反复使用旧码。

## 原生接口与生命周期

- 登录：`https://xiaohuanxiong.com/authorize`，原生 `login_source=desktop` 和 `appname=商汤小浣熊客户端`。
- 兑换：`POST /api/web/auth/v1/login_with_authorization_code`，字段 `authorization_code`。
- 校验：`GET /api/web/auth/v1/user_info`；IAM 业务码 `200901` 触发一次 `/api/web/auth/v1/iam/confirm` 后重试校验。
- legacy：`POST /api/web/auth/v1/refresh`，Bearer 原 access token，JSON 原 refresh token，提前 300 秒。
- IAM：解析 issuer/sub/exp 只用于格式和过期判断，不代表已验证签名；实际会话由官方服务校验。没有 refresh token 不能调用 legacy 刷新。
- 轮换结果比较原凭证和代理后条件更新，并写 scheduler outbox。若 legacy 已迁移 IAM 而后续校验失败，保留新凭证为待校验，不能再使用已消费的旧 grant。
- 请求内、后台和管理员刷新复用 OAuthRefreshAPI；429 尊重 Retry-After，并按凭证版本冷却。账号、组织或代理改变时防止旧请求使用新的身份。
- HTTP 403 或 429 且结构化业务码 `200109` 表示上游对异常/非官方客户端的账号限制，不是普通瞬时限流。请求停止同账号重试和换账号重试；按实际发送的凭证和代理进入 429 冷却并通知调度器，验证恢复后才重新调度。
- 原客户端文件只读，不写入仓库、构建产物或公开日志。不制造验证码、服务端 token、设备证明，也不换指纹规避额度。

## 协议和附件边界

| 输入 | 行为 |
|---|---|
| Chat Completions | 保留未知请求字段、明确的 0/false、大整数；支持工具调用和结果续写；1.3.9 主对话不发送 `X-RACCOON-Call-Kind`，发送 `X-RACCOON-Title`（默认 `Box-Agent`） |
| Responses | 复用原有桥；input_image 保留 detail，input_file 保留附件；conversation 状态引用显式拒绝 |
| Anthropic Messages | 复用原有桥；保留 stop_sequences；转换 image/document、tool_use/tool_result |
| 图片生成/编辑 | 原生 `/api/web/llm/v2/images/gen`（JSON）与 `/api/web/llm/v2/images/edits`（multipart，无 model 字段）；尺寸归一化与 OpenAI Images 响应规范化 |
| 文档附件 | 文本文件直接转文本；PDF/DOCX/XLSX/PPTX 在网关内提取正文后转为文本再发给上游；不解析任意本机路径，不下载 URL，不猜测未解析 file_id |
| SSE | 严格检查结束与工具参数，不用伪造成功事件掩盖截断或坏 JSON |

工具参数累计上限 4 MiB、128 个调用，超出显式失败。Responses 持久化/previous_response_id/conversation、原生文件托管、图片生成、独立搜索、实时音视频不等价于 Chat。Stateless fallback 不能宣传成上述功能全部实现。

## 验证

```sh
cd backend
go test -count=1 ./internal/pkg/apicompat ./internal/pkg/raccoonoauth
go test -tags unit -count=1 ./internal/service -run 'TestRaccoon|TestFrontendBuiltinPlatformCatalogInSync'
```

前端运行 vue-tsc、账号组件 Vitest、Vite production build。真实验收还需 PostgreSQL、Redis、本次后端构建，以及浏览器导入、分组/API Key 绑定、真实调度转发；mock 不能代替。

## 发布

完整真实链路未通过前不打发布标签。保存每次请求、退出码、代码哈希和回滚证据。429/过期是未通过或受阻，不是成功。全部通过后更新 VERSION，推送同版本标签，再核对 Release、二进制和 GHCR 镜像；站内更新源始终为本仓库。


## CSV 交付文件与单账号验证

账号创建和编辑页面支持客户端 JSON 以及 `.csv` / `.csv.bak` 交付文件。CSV 使用标准引号转义，凭证列名为 `登录态JSON`、`credentials` 或 `credential_json`。文件上限为 1 MiB、1000 条记录。

多行文件只在浏览器内存中解析，必须明确选中一条后才能保存；不会自动轮询、批量创建或上传整份文件。导入只保留原生认证字段，不把密码和交付元数据发送给服务端。关闭表单、切换导入方式或读取新文件时清除旧输入，文件读取失败不会继续使用旧凭证。

小浣熊返回 HTTP 403 或 429 且错误码为 `200109` 时，结束本次请求，不重试或切换账号。调度暂停但不写永久错误；优先遵守 `Retry-After`，缺失时使用后台「429 默认回避」设置。冷却到期只允许验证同一凭证，验证通过才重新调度；验证再次被限流则重新冷却。后台凭证刷新或到期后的管理员刷新都可完成验证，无需发送合成聊天请求。关闭默认回避仅取消本地兜底延迟，不会跳过上游等待时间或验证。升级会将带有旧版完整自动隔离原因的账号转为待验证，不会批量恢复其他错误账号。

真实验收必须分别记录 Chat Completions、Responses、Anthropic Messages 的流式与非流式结果，以及工具调用和附件能力。一个模型或账号通过不代表所有模型都有图片、PDF 或工具权限；服务器返回 200 也不能代替内容和终止事件校验。

### 历史 PDF 能力边界与 v0.2.56 起的变化

2026-12-09 验收时，同一个有效账号、同一个模型的 inline PDF 请求出现过成功响应，也出现过上游 `400 invalid_request_error` / `The current model does not support PDF file input.`。因此当时代理层保留 PDF 原始附件字段并原样传递能力错误，不能声明该模型的 PDF 路径稳定可用。

自 v0.2.56 起，小浣熊原生 Chat 边界在调用上游前把内联 PDF、DOCX、XLSX、PPTX 提取为文本（单文件上限 32 MiB、提取文本总上限 4 MiB；仅 user 消息；无法解析或超限时返回明确的附件错误），不再把二进制文档块直接发给不支持它的模型。图片输入、工具调用与提取后的文档已分别在 Chat Completions、Responses、Anthropic Messages 三个入口真实请求验证；扫描版或无法提取文本的 PDF 会显式失败，不会静默丢弃。

## 编辑账号拉取模型

“同步最新支持模型”只填充本地目录；旁边的“拉取模型”使用当前已保存账号和代理，通过现有 `POST /api/v1/admin/accounts/:id/models/sync-upstream` 读取原生 `GET /api/web/llm/v2/model_catalog?include_upgrade_model_previews=true`（10 秒超时）。
解析 `data.categories[].models[]`（也支持根级 categories），按 name / model_name 取原生 ID，过滤空 ID 和 visible=false，去重合并到当前白名单，不清空已有选择。点击“更新”后才保存白名单。
目录失败、账号过期、限流或限制时不返回默认模型冒充成功，不换号、不试探聊天、不向公共注册表补造小浣熊权限。限制沿用现有暂停调度处理。未保存账号需先完成凭证校验和保存；模型目录可见不等于已确认该账号对每个模型的推理权限。


在**账号管理 → 勾选多个小浣熊账号 → 批量编辑账号 → 模型限制 → 模型白名单**中，点击**批量拉取模型**会通过同一接口分别读取每个所选账号的目录（最多 3 个并发），将去重后的并集加入当前草稿，保留手动填写的模型。部分账号失败会显示失败数量；全部失败不会更改草稿。点击批量更新后，同一份白名单才会应用到所有所选账号。混合平台或仅按筛选条件编辑时不提供此按钮；需要跨页操作时可先点击“全选所有结果”。

## 2026-12-09 真实链路验收范围

使用同一份用户提供的真实凭证、固定模型 `sn-deepseek-v4-1-flash-1017`，通过运行中的完整后端、PostgreSQL/Redis 调度及标准代理管理进行验证。测试代理只转发 TLS CONNECT，不拦截或模拟上游响应；专用分组只有一个账号，测试后删除临时对象，不覆盖既有账号配置或并发管理操作；凭证文件保持不变。

| 能力 | Chat Completions | Responses | Anthropic Messages |
|---|---|---|---|
| 文本，非流式 / 流式 | 通过 / 通过 | 通过 / 通过 | 通过 / 通过 |
| 图片输入识别，非流式 / 流式 | 通过 / 通过 | 通过 / 通过 | 通过 / 通过 |
| 工具调用及 JSON 参数，非流式 / 流式 | 通过 / 通过 | 通过 / 通过 | 通过 / 通过 |
| 工具结果回传后续写，非流式 / 流式 | 通过 / 通过 | 通过 / 通过 | 通过 / 通过 |

合计 24 个真实推理请求全部通过内容与终止事件断言，用量记录全部归属同一账号；凭证准备校验及账号创建返回成功。本轮没有出现 403/429，不能据此保证后续不受账号、额度或上游策略限制。

这里的图片能力指消息中的图片输入和识别，不包含图片生成；工具能力指客户端函数工具，不等于服务端执行任意工具。既有的 PDF、Responses 持久状态引用、托管文件等边界仍然适用。单账号单模型验收不能外推为全部模型、所有协议扩展或永久可用性。

## Native points usage (v0.2.33, updated v0.2.58)

The account usage window uses the existing admin `GET /api/v1/admin/accounts/:id/usage`
(and batch usage) endpoint. Raccoon OAuth accounts use two fixed-origin read-only GET endpoints:
`https://xiaohuanxiong.com/api/web/points/v1/balance` and
`https://xiaohuanxiong.com/api/web/points/v2/bills?paging.limit=20&type=all` (with `&cursor=...`
appended for later pages). The selected account's credential lifecycle, organization identity,
proxy and redirect restrictions are reused.

Requests reproduce the desktop 1.3.9 renderer `fetchWithAuth` shape: `Accept: */*`,
`Content-Type: application/json`, `X-Raccoon-Language: zh`, and `X-Client-Name: raccoon-work`,
`X-Client-Platform: desktop-<os>`, `X-Client-Version: 1.3.9`, `X-Client-Page: background`.
The renderer client info has no device id, so no device-id header is sent. Bills use the
desktop limit of 20 (not 100) and append `cursor` after `paging.limit=20&type=all`. The bills
parser follows desktop 1.3.9 fallbacks: cursor from `next_cursor ?? cursor ?? paging.next_cursor ??
paging.cursor`, `has_more` from `has_more ?? paging.has_more ?? !!cursor`, and effective
`has_more && !!cursor`. `has_more:true` without a cursor remains invalid rather than complete.

`raccoon_points` contains native remaining points: available, daily, monthly, reward,
top-up, enterprise top-up and total chargeable points, plus freeze/reservation flags.
Absent buckets are omitted; zero is a genuine zero balance. These are not USD or tokens.
The UI computes used / (used + current available points) * 100. Used points are the sum
of negative bill-group points in the complete upstream bill window (currently the last
three months), not lifetime usage or a fixed subscription quota. Positive grants are
not usage; bill_count is not multiplied; duplicate group IDs are counted once. Returned
cursor start/end timestamps are displayed without exposing owner IDs. Cursor paging is
bounded to 50 pages and 20 seconds; incomplete/error histories keep the valid balance
but do not invent a percentage. Buckets are not summed because chargeability may differ. Owner IDs and raw upstream errors are never forwarded.

**HTTP 403 handling (v0.2.59).** A denial on a single endpoint leaves the account's
manual scheduling setting unchanged. HTTP 403 and 429 can both carry a structured
`200109` restriction. An ordinary throttle expires automatically after `Retry-After`
or the configured 429 fallback. A `200109` restriction also requires a successful
validation of the same login. Points exhaustion on inference uses the points cooldown.
Cloudflare 1010 remains a request failure. Cooldown updates compare the credential
generation and proxy and invalidate the scheduler snapshot.

Successful snapshots are retained in-process and refreshed every five minutes.
Concurrent refreshes are coalesced per account/identity; manual refresh bypasses successful entries. Failures have a one-minute backoff,
including forced refresh. A 200109 restriction uses a credential-scoped, verified 429 cooldown
without retries or alternate accounts. No daily claim, grant, user-info mutation or chat
request is issued by the usage reader.

Optional real-service verification (never enabled by CI): set
`RACCOON_USAGE_CREDENTIAL_FILE` to a local native credential JSON file, optionally set
`RACCOON_USAGE_RESULT_FILE` to an external destination for the sanitized usage response,
and run `go test -tags=unit ./internal/service -run '^TestRaccoonUsageLiveReadOnly$' -count=1 -v`
from `backend`. This fetches that credential’s balance and paginated bills and verifies cache reuse.
Do not commit credential files or HAR/CSV exports.


### 凭证卡片、后台刷新与缓存模拟

凭证卡片只保留一条已用百分比进度条。下方两行分别是已用／剩余积分、累计输出／缓存 Token。已用积分来自完整账单窗口；账单缺失时不把未知用量显示为零，并在进度条位置下方直接列出上游余额构成（每日、月度、奖励、充值、企业充值、可计费），不再只藏在悬停提示里。Token 来自本站该账号 ID 尚保留的调用日志，不是上游跨客户端总量。缓存 Token 为日志记录的读取与写入之和；悬停可看精确值和读写明细。

服务启动后及每五分钟刷新活跃、可调度的小浣熊 OAuth 账号，最多四个并行，上一轮未结束不会重叠。成功快照缓存在服务进程中；重启重新预热。普通查询先读快照，不要求页面保持打开。限流、读账单失败或本地统计失败时保留同一凭证最近可用的数据，未观测到的数值显示为「—」。手工暂停或上游 `200109` 冷却不会抹掉同一凭证的上次积分、积分时间与 Token 快照。暂停或冷却期间不访问上游查积分；手工恢复或冷却到期且验证通过后才重新拉取。凭证或代理变更不复用旧身份的快照。

「系统设置 → 缓存模拟」仅改变符合条件的**对外响应**中的用量，不改变实际计费、上游积分或本站账号 Token 总数。启用且实际应用时响应带有 `X-Sub2API-Usage-Mode: simulated`。

### 首字慢和 0 Token 的排查

连接测试指定一个账号；正式流式 API 使用内置 OpenAI 兼容调度器，在小浣熊候选范围内执行优先级、排队及故障处理。用同一模型、同一代理、相同输入长度及思考参数对比。首 Token 从转发开始计时，**不含选号和等槽时间**。从 v0.2.39 起，Chat、Responses、Messages 的用量表 `first_token_ms` 与调度器使用同一口径：上游首次可观测的思考或其他有效输出（包括工具），不是首段正文刷出的时间。使用本项目 API Key 再转发一跳也不会用正文时间覆盖它。历史记录不回填。

从 v0.2.40 开始，上游首次送来非空推理文本或明确的开始思考信号（`delta.type` 为 `thinking_start` / `reasoning_start`，或 `delta.thinking` 为 `true`），而正文还未到时，网关先向调用方 flush 一个普通文本空格，再透传上游实际提供的推理和回答。三个入口分别使用 `choices[].delta.content`、`response.output_text.delta`、`content_block_delta/text_delta`。客户端拼接正文时会得到这个前导空格。空格不计费、不改工具参数；上游一开始就给正文则直接发送正文。上游没有提供开始信号时，网关无法观测其内部起点，只在首个实际输出到达时计时。响应头、角色、空占位、心跳、usage 和结束帧均不算首字。**v0.2.44 起不再注入这个空格**：网关只发送标准 `role=assistant` 空增量首帧，真实推理和正文原样下发，见文末。

没有输出也没有实际用量的普通空完成作为上游错误，不生成成功的 0/0 记录；已经收到的部分用量仍可入账。转换时保留各客户端协议的失败终态，不把流内错误转成 `response.completed` 或 `message_stop`。长流中传输心跳按现有间隔发出，不计入首字或积分。

查服务日志 `raccoon.stream_timing`（到首段正文 flush 至少 5 秒时也会记录；没有正文观测则用首模型增量或结束时间）。可用 `python tools/raccoon_slow_trace.py --min-ms 25000 --limit 5` 从标准输入筛出慢请求，只输出数值与布尔标记。`selection_ms`、`account_slot_ms` 分别为本次选号与取得账号槽的耗时；`pre_forward_ms` 包括准入、两者及此前尝试。`upstream_headers_ms` 是发起上游请求到收到响应头的时间；`forward_first_token_ms` 是本次转发开始到模型首个有效增量的时间，二者有重叠，不能相加。只有收到有效输出才记录首 Token 值。无 prompt、凭证或响应正文写入此日志。

### 长上下文和外部 Key 渠道的首字验收（v0.2.35）

`/v1/chat/completions` 的小浣熊账号和 OpenAI API Key 账号直转时，在首个有效 SSE 事件的空行分隔符处立即 flush；后续帧仍合并写入。大请求中的非空 `delta.refusal` 是实际输出，不应扣到 usage 或结束帧。有回归覆盖上游送出第一段后暂停，以及多个事件在同一次读取中全部到达；不把心跳、状态通知或连接响应头当作小浣熊的首 Token。

排查单条慢请求时，先确认部署版本，并在 `raccoon.stream_timing` 里对照：

| 字段 | 从哪里开始，到哪里结束 |
| --- | --- |
| `selection_ms` / `account_slot_ms` | 本次选号 / 获取账号槽，各自独立 |
| `upstream_post_upload_headers_ms` | 当前出站请求写完到取得上游响应头；传输不支持测量则省略。包含网络和上游等待，不等于纯模型计算时间 |
| `forward_first_data_ms` | 本次转发开始到读取第一条非空上游 `data:` 行（不含 `[DONE]`）；它可以只是角色声明 |
| `forward_first_token_ms` | 本次转发开始到首个真实文本、思考、工具或拒答增量 |
| `forward_first_output_flush_ms` | 本次转发开始到网关 flush 包含该增量的完整事件；不是客户端收到时间 |

`forward_first_text_flush_ms` 是本次转发开始到首个非空白正文事件完整 flush（直转 Chat 也识别拒答；没有正文则省略）。首 `data:` 和首模型输出 flush 仅用于 Chat 直转；首正文 flush 在三个协议均独立记录，不覆盖首 Token。各时钟有重叠，不相加；`cache_read_tokens` 是网关观察到的上游用量，不是响应模拟的命中值。首 Token 与首 flush 相近但客户端晚很多时，再查下游反向代理和客户端解析。如果主要时间花在请求写完到上游响应头之间，先比较相同输入长度、模型、思考设置、缓存命中和账号代理，不能仅凭耗时修改调度权重。

验证使用临时 PostgreSQL/Redis、同一模型和一份授权凭证。两把新建的分组 Key 分别用于外部客户端及其 API Key 账号的出站；内层分组只有小浣熊账号，外层分组只有 OpenAI API Key 账号，不会递归选号。作为发布前对照，v0.2.34 的 15 Token 短请求经两层转发，客户端 1.37 秒收到正文、2.13 秒结束；140,032 Token 的未命中长请求为 16.37 / 17.34 秒，内层选号 45 毫秒、账号槽 0 毫秒、上游响应头 15.98 秒。这是单次样本，不是延迟保证，也不能由此判断生产截图中每一行的根因。

同样的级联在 v0.2.35 候选构建上的单次观测：短输入 1.47 / 2.77 秒；140,032 Token 的合成长输入 4.59 / 6.32 秒（客户端首正文 / 完成）。不把两轮上游波动当作网关加速倍数。开启固定 90% 缓存读取模拟后，客户端得到 14 个模拟缓存 Token 和 `X-Sub2API-Usage-Mode: simulated`；该次小浣熊原生用量记录为 15 输入、30 输出、0 缓存读取。使用可控的本地上游阻止结束帧发送时，v0.2.34 的 Key 渠道未送达非空拒答，新构建已在结束帧之前送达。


### 普通停止帧和实际计量

普通停止且没有可交付内容、输出 Token 为零或缺失，不是成功，即使上游已报告输入或缓存 Token。流式和非流式请求都交给已有的 Sub2API 调度器按预算重选健康账号。小浣熊分组只发出网关首帧（v0.2.44 起是 `role=assistant`，不含文本空格）时仍能接续同一个客户端响应，不重复发送首帧、开启第二条消息或计入失败尝试的用量。客户端取消、已经发出真实内容（含推理、工具调用）、明确过滤／限长、上游账号限制不会作为空响应重放。混合供应商池在已经打开协议响应后不跨供应商拼流。

上游拆开报告输入、缓存和输出时按累计值合并；`0/0` 尾帧不会清除已知计量，不按字符估算 Token。Chat 保留最后的正文／工具增量，仅推迟未带输出计量的停止信息；只看到 `finish_reason` 就退出的客户端也能拿到已收到的计量。Responses／Messages 的终态和本站记录使用同一计量。

授权长请求检查：`node tools/raccoon_long_stream_probe.mjs gateway 155k`（由本机环境提供 `SUB2API_PROBE_URL` 和 `SUB2API_PROBE_KEY`）。有意付费运行时，探针分别报告长流完整性和首段正文是否在 2 秒内；不输出凭证、提示词或模型正文。已限制的账号不得用于自动重试。

### v0.2.42：小浣熊推理请求和首个客户端事件

对照 [Agent2API 的流式计时器](https://github.com/aimod-cc/Agent2API/blob/3facdfe417cf34159dd7824da669229f02099a60/desktop-tauri/src-tauri/server/src/server/core/upstream/stream_timing.rs) 和实际的 [小浣熊插件](https://github.com/ProvidersPlugin/Agent2Providers/blob/06f39dd8b81ffddc7bb4892c68c6e7eda00cdd4e/wasm/raccoon/src/chat.rs)：插件通过 `/api/web/llm/v2/chat/completions` 请求流式 Chat 和上游用量，[按 SSE 事件拼接多行 data](https://github.com/ProvidersPlugin/Agent2Providers/blob/06f39dd8b81ffddc7bb4892c68c6e7eda00cdd4e/wasm/sdk/src/sse.rs)，随后转发原生增量。它没有另开推理端点，也没有向调用方提前写正文空格。主机把首个推理和首个正文分别计时；这些读数不能替代在客户端读流。

- **出站请求**：对照[已确认的模型规则](https://github.com/ProvidersPlugin/Agent2Providers/blob/06f39dd8b81ffddc7bb4892c68c6e7eda00cdd4e/wasm/raccoon/src/reasoning.rs)，按映射后的原生模型处理。Flash 1017 的 `max` 与 `xhigh` 是不同档位；Chat 的顶层或嵌套档位、Responses 的 `reasoning.effort`、Messages 的 `output_config.effort` 最终使用原生 `reasoning_effort`。Messages 不再无条件注入 `medium`；只在显式启用或自适应思考、又未给档位时按预算映射。对已确认支持开关的 DeepSeek／豆包系列，显式关闭使用 `extra_body.thinking.type=disabled`；不把这些规则套给未知模型。
- **客户端首字**：按完整事件读取 LF、CRLF 或 CR 结尾的上游流，即使一个 JSON 横跨多行 `data:` 也不丢首段推理；如果一行已是完整的推理 JSON，则不等迟到的空行再发首字。保留已有约定：出现真实推理或明确的思考开始信号才发一个普通文本空格；心跳、角色声明不触发（v0.2.44 起改为只发 `role=assistant` 首帧，不再注入空格）。Chat 接收 `delta.reasoning_content`，Responses 接收 `response.reasoning_summary_text.delta`，Messages 接收 `thinking_delta`。空格不生成用量。上游若直到正文才给出可识别信号，网关不能提前知道它在思考。
- **本机验证**：`TestRaccoonNativeReasoningBeforeAnswer` 使用 HTTP 模拟上游、网关和客户端，验证实际出站模型、档位及 `include_usage`；客户端必须先读到推理增量（v0.2.44 起不再要求前导空格），上游才放行正文。三个协议 × 三种换行均通过。`TestRaccoonEmptyRetryScheduleSevenOfTen` 每个协议模拟 10 个请求，其中 7 个首次零输出，检查按现有调度换号后的正文和用量。本次为可复现的本机验证，不是生产账号的延迟测量。

### v0.2.43：下游能在正文前读到完整的推理事件

小浣熊已经给出完整、非空的推理 JSON，但迟发 SSE 分隔空行时，旧版 Chat 可以写出 `data:` 行，按事件读取的客户端却仍在等。现在网关在单行或多行 JSON 完整后立即补齐下游事件边界；上游原分隔符到达时不会重复发送推理。Chat 在兼容空格之后仍会单独 flush 首个真实增量，即使推理和正文已在同一次读取中到达（v0.2.44 起兼容空格已改为 `role=assistant` 首帧）。不完整 JSON 不会被心跳当作完整事件，角色、空占位、用量和停止帧不作为推理输出。

| 调用入口 | 下游据此显示“正在思考” |
| --- | --- |
| Chat Completions | `choices[].delta.reasoning_content` 含有推理文本 |
| Responses | `response.reasoning_summary_text.delta` 的 `delta` 字段 |
| Messages | `content_block_delta` 中的 `delta.type=thinking_delta` 和 `delta.thinking` |

本地 HTTP 回归使用约 83 万字节合成输入：模拟上游在客户端读到第一段推理前不放行原分隔符和正文，还单独覆盖再接一层 Sub2API OpenAI Key 渠道。它验证实时分派，不衡量商汤模型速度。仅监听正文的客户端仍会等到模型给出正文；没有上游推理时不会伪造进度。

部署后可用 `node tools/raccoon_long_stream_probe.mjs gateway 200k` 对照 `first_reason_ms`（首段推理）、`first_text_ms`（首段非空白正文）和 `done_ms`（结束事件）。显示“有响应”可用 `first_reason_or_text_ms`，不包含心跳、开始通知和兼容空格。`200k` 是合成输入档位，不是实测 Token 数；以成功响应的上游 `usage` 为准。

### v0.2.44：原生思考级别、会话亲和与真实推理首帧

长上下文流式出现“首字约等于总耗时”，通常不是单点延迟，而是三件事叠加：上游默认没有开启思考（通用 `reasoning_effort` / `thinking` 被 DeepSeek 忽略，`reasoning_tokens=0`）；请求没有会话和轮次标识，上游前缀缓存在每一轮都不命中，20 万 Token 的历史被重新预填充；网关在首个真实输出前没有可下发的文本。v0.2.44 分别处理这三层。

**1. 思考级别改写为原生字段。** 对已确认的模型家族，Chat 顶层或 `extra_body` 的 `reasoning_effort`、`reasoningEffort`、`thinking`，Responses 的 `reasoning.effort`，Messages 的 `output_config.effort` / `thinking`，统一改写为原生 `raccoon_thinking_level`，并移除上游不采用的通用字段。匹配前缀：`sn-deepseek-` / `deepseek-`、`sn-doubao-` / `doubao-`、`sn-glm-` / `glm-`、`sn-kimi-` / `kimi-`、`sn-minimax-` / `minimax-`、`sn-qwen` / `qwen`、`sn-sensenova-` / `sensenova-`、`raccoon-`。未知模型保持原字节，不加字段也不删字段。

| 客户端档位 | 原生级别 |
| --- | --- |
| `off` / `none` / `disabled` / `level_0` / `0` | `off` |
| `minimal` / `level_1` / `1` | `level_1` |
| `low` / `level_2` / `2` | `level_2` |
| `medium` / `level_3` / `3`，以及只写 `thinking: {type: enabled}` 无预算 | `level_3` |
| `high` / `level_4` / `4` | `level_4` |
| `xhigh` / `max` / `ultra` / `level_5` / `5` | `level_5` |

Chat 的 `thinking.budget_tokens` 直接映射：≤1024 → `level_2`，≤4096 → `level_3`，≤10240 → `level_4`，更大 → `level_5`；Messages 先按既有 Messages 规则换算档位，再落表。显式级别与档位不一致、`enabled` 配 `off`、`disabled` 配非 `off`、两个来源互相冲突时返回 400，不猜一个值继续发。

同一账号的实测（单次样本，不代表稳定额度）：DeepSeek Flash 1017 在 `reasoning_effort=max` 或 `extra_body.thinking.type=enabled` 时 `reasoning_tokens=0`；改为 `raccoon_thinking_level` 后 `off` 为 0，`level_1`…`level_5` 分别约 111 / 96 / 178 / 256 / 298 个推理 Token，首个推理增量约 0.6–3 秒到达。GLM、Kimi、SenseNova、Qwen、MiniMax 同样接受该字段。

**2. 会话和轮次亲和。** 原生请求现在携带 `X-RACCOON-Session-ID` 和 `X-RACCOON-Turn-ID`，值是由派生材料生成的稳定 UUID。显式来源优先：`X-RACCOON-Session-ID`、`X-Conversation-ID`、`Ah-Thread-Id`、`X-OpenCode-Session`、`X-Session-ID`、`X-Session-Affinity`、`Session-ID`、`X-Codex-Turn-Metadata` 中的 `session_id`、body `session_id` / `conversation_id`、`metadata` 中的同名字段、`metadata.user_id`、`prompt_cache_key`；轮次同理读取显式 Turn 头或 Codex `turn_id`。没有显式值时，会话哈希包含供应商、账号、组织身份、入站 API 凭证、body `user`、客户端 UA 和首条 user 消息，因此网关重启后仍命中同一会话；轮次哈希包含到最后一条 user 消息为止的历史，最后一条 user 之后追加的工具结果不会改变轮次。

6061 Token 提示的单账号实测：新会话 `cached_tokens=0`；同会话新轮次 `cached_tokens=6016`；完全不带会话头时上游返回空的 `prompt_tokens_details`。缓存命中只降低重复预填充，会话首个请求仍需完整预填充；命中率和保留时间由上游决定，不是本站保证。上游静默期间仍由既有 SSE keepalive 维持连接，注释心跳不计首字。

**3. 首帧不再注入空格。** `raccoonClientStream` 的首个客户端事件改为标准 `role=assistant`、无内容的 Chat 增量；随后按协议下发上游真实的 `reasoning_content`、`response.reasoning_summary_text.delta` 或 `thinking_delta`，正文严格等于模型输出。只读正文的客户端仍会等正文，网关不伪造思考进度；工具调用、计量和停止帧行为不变。

回归覆盖：`go test ./internal/pkg/raccoonoauth` 校验档位、原生别名、冲突错误和未知模型原样透传；`raccoon_session_test.go` 校验会话稳定、账号/凭证/首条消息隔离、显式头、Codex metadata、工具结果不改变轮次以及 dispatch 实际出站头；`TestRaccoonClientReasoningBeforeAnswer` 和 `TestRaccoonNativeReasoningBeforeAnswer` 校验三个协议都先收到真实推理再放行正文，且正文没有前导空格。以上均为本机 HTTP 模拟，不衡量商汤模型速度。

v0.2.45 只修正 CI 的静态检查（十六进制判断的 De Morgan 写法）和一个仍期待前导空格的旧测试断言；运行行为与 v0.2.44 相同，以 v0.2.45 作为发布版本。

### v0.2.46：首个真实事件与输出 token

小浣熊有时已发出一整行正文、拒答、工具或推理 JSON，却晚些才发 SSE 的空行。三个接口现在都会让客户端立即读到完整的首个输出事件；若正文和 `finish_reason` 在同一帧、用量还没到，先发正文，随后再发停止原因和用量。不提前报告成功，不使用心跳或空格冒充首字。这个改动去掉的是网关等待分隔符的时间，不能缩短模型预填充或改变上游发出第一个增量的时间。

| 上游最终用量 | Chat `completion_tokens` / Responses、Messages `output_tokens` | 本网关输出计费 |
| --- | --- | --- |
| 有正的输出计数，可能分帧或晚到 | 使用累计快照，不叠加，也不被后来的零帧覆盖 | 上游计数 |
| 无正的输出计数，但有真实正输入和更大的总数 | `total_tokens - input_tokens`；例：16 − 12 = 4 | 两个上游计数之差 |
| 成功且确有可计数回复，但缺少上述信息 | 返回带 `usage.x_sub2api_output_tokens_estimated: true` 的估算；本地最多采样 4 KiB 的文本或工具名称、参数 | 不把估算当作上游用量；真实输入、缓存照常记录 |

Chat 的停止帧和 `[DONE]` 前的 `choices: []` 用量帧兼容两种客户端读法。Messages 继续把缓存命中与未缓存输入分开列出。空的普通回复、没有完成标记的流或无效工具参数不会因为估算而成功。只读 `completion_tokens`、忽略标记的第三方计费程序需要自行处理估算值。

复现：在 `backend` 下运行 `go test -tags=unit ./internal/service -run 'TestRaccoon(FirstEventBeforeUpstreamCompletion|ClientAndLedgerOutput|NoEstimatedSuccessOnInvalidReply)'`。这些是本地 HTTP 和协议回归，不是商汤线上延迟基准。事件形态对照 [Coding2API 的小浣熊事件](https://github.com/RobbsLuo/Coding2API/blob/fbbfa4e13aa1952c9ee25006838694054b95776a/src/provider/raccoon/events.py)，用量请求对照 [CLIProxyAPI 的 OpenAI 兼容出站](https://github.com/router-for-me/CLIProxyAPI/blob/60c4f9a7395c20c140d244740a766158137efbae/internal/runtime/executor/openai_compat_executor.go)。本次修改不新增小浣熊原生端点或其他 CLI 供应商的登录方式。

### v0.2.47：短请求调度、压缩流预读与首份用量

本地复现：同组、同模型、没有显式会话的 `hi` 以前可跨 API Key 命中同一个内容绑定。A 满载、B 空闲时，普通调度器和关闭粘性逃逸的高级调度器都能返回 A 的等待计划。现在小浣熊内容回退的主键与兼容键均按 API Key ID 隔离。仅有一条用户消息或字符串 `input`，且没有明确会话或历史的请求，在命中绑定等待时再尝试一次排除 A 的正常选号。只有实际取得备用槽位才使用它；否则保留原等待计划。重试选号不发送推理请求，不改变上游会话头或凭证校验。

本地传输捕获中，后台连接测试和流式 Chat 发送 `hi` 时 JSON 语义相同。API 还会带会话、轮次头，可能带客户端 UA 和语言。Responses 和 Messages 先转换成 Chat，保留各自的输出上限等选项。三种入口的流式和非流式各发一次请求，未指定思考时没有新增思考档位。以上用的是模拟上游，不能据此判定某个头或平台本身造成了线上延迟。

**逐帧验证。** 本机模拟上游通过 HTTP 发送远小于 4 KiB 的首段、中段和带停止原因的末段。每次只有客户端逐行读到完整事件并确认后才允许发送下一段，最后发送用量和 `[DONE]`，保持上游连接打开。生产 HTTP 传输、三个 API handler、ServerTiming、Ops 捕获和两种出站用量开关组合均无需等下一帧或 EOF。此实验不包含部署环境的外层反向代理。只有一帧正文的 `hi` 即使正常流式传输，首字也可能接近结束时间。

**压缩流。** 正常请求指定 `Accept-Encoding: identity`。若仍收到 gzip 或 zstd 的 `text/event-stream`，旧的响应头处理会同步读取 gzip 头，或等待 zstd 的最大头长，导致流读取超时控制尚未启动。现在由流读取器按需解码，不预读固定字节数。未压缩 SSE 没有经过该分支；这不是等待整个响应体的 `ReadAll`。压缩代理本身没有发出的数据不能由网关提前刷出。

**Chat 用量。** 前置统计帧和正文附带的占位用量会保留在合并器内，不把不完整的 `usage` 提前发给只读第一份用量的客户端。正文、推理和工具增量无需等最终统计。测试中先后收到的 `completion_tokens` 从 `[0, 0, 4, 4]` 变为 `[4, 4]`（停止帧、SDK 用量帧），上游真实计数仍只记账 4。缺少真实计数时沿用 v0.2.46 的估算标记和计费规则。

**同账号对照。** 在本机对照同一个账号 ID、模型和代理，分别执行一次后台连接测试和一次 `stream:true` 的 Chat `hi`。已配置上文网关探针环境变量时可运行 `node tools/raccoon_long_stream_probe.mjs gateway hi`（一次可能计费的请求）。它按完整 SSE 事件计时，不等待凑齐 4 KiB；`first_read_ms` 是客户端首次读到字节，`first_event_ms` 是首个数据事件，`first_text_ms` 是首段非空正文，`done_ms` 是结束事件。`first_usage` 和 `usage` 分别是首份和末份统计。短请求不使用长文长度门槛。

后台记录 `raccoon.probe_timing`。API 从请求开始到首段正文刷出达到 5 秒才记录 `raccoon.stream_timing`；没有正文时使用首个模型信号，若也没有则使用结束时间。非流式按总时间判断。先在服务端确认两次所选账号相同，再把结构化 JSON 日志通过标准输入送入 `python tools/raccoon_slow_trace.py --min-ms 0 --limit 10`。只分享工具输出；`account_test:true` 表示后台测试。工具不输出账号 ID、模型名、URL、请求头或正文。

| 字段 | 含义 |
| --- | --- |
| `selection_ms`、`account_slot_ms` | 选号、等槽；包含在 `pre_forward_ms` 中，不在用量表的首字和总耗时内 |
| `credential_ms`、`retry_credential_ms` | 首次凭证复查和 401 后的再次复查，含需要时的刷新或验证 |
| `dispatch_count`、`dispatch_start_ms`、`response_start_ms`、`headers_at_ms` | 本次转发的 Chat 出站次数，最后一次发起、收到 HTTP 响应首字节（可能只是响应头）、传输层返回响应的时间点 |
| `dispatch_to_conn_ms`、`connection_reused` | 发起到拿到连接，含本地传输准备、连接池等待和可能的建连；是否复用 |
| `conn_to_upload_ms`、`upstream_post_upload_headers_ms` | 获得连接到写完请求、写完到收到响应头；后者含网络和上游处理 |
| `upstream_decompressed`、`forward_first_read_ms` | 是否对上游响应解压；服务层首次读到非空响应体的时间点，可能只是注释或半行 |
| `forward_first_data_ms`、`forward_first_token_ms`、`forward_first_text_flush_ms` | 首条 SSE 数据、首个模型信号、正文在本机刷出；均为时间点，不能相加。非流式没有这些首字指标 |

同次尝试的时间点都以转发开始为零点；与客户端作对照时还要计入 `pre_forward_ms` 和网络耗时。若网关早已刷出而客户端收到很晚，分别测网关直连和对外域名。缺失的观测不等于 0。回归：在 `backend` 下运行 `go test -tags=unit ./internal/service ./internal/handler ./internal/repository -run 'TestRaccoon(Dispatch|HTTPEventDelivery|ChatFirstUsage)|TestDecompressResponseBody' -count=1`。

### v0.2.48：小浣熊冷用量策略不再挡住首帧

**根因与修复。** egress 用量策略缓存未命中时，响应写入路径会同步读取设置；小浣熊的流式转发在首个客户端事件处碰到冷缓存，导致首帧额外等待数据库查询。现在只对小浣熊流式上游请求在出站前启动策略预取，让设置读取与模型处理并行；并发刷新合并，预取不等待、不更改请求或响应，取消的请求不会把默认配置写入缓存。Chat Completions、Responses、Messages 三个入口均覆盖。

**回归验证。** 模拟数据库读取延迟 200 ms 的本机 HTTP 测试覆盖三种协议，确认设置在上游产生首帧前已完成预取，并验证客户端逐事件读取、后续帧和用量仍正常。该结果隔离并验证网关冷缓存等待，不代表生产账号的端到端延迟。另有缓存并发合并及请求取消测试；可在 `backend` 下运行 `go test -tags=unit ./internal/service ./internal/handler -run 'TestEgressUsagePrefetch|TestRaccoonHTTPEventDelivery' -count=1`。

### v0.2.49：对齐桌面客户端 1.3.3 的聊天客户端身份头（v0.2.56 已按 1.3.9 调整 Call-Kind/Title 与版本号）

**协议依据。** 解包 `商汤小浣熊-1.3.3-amd64.deb` 后，`resources/app.asar` 内的 `box-agent` 1.0.8（openai-python 2.8.0 / 内置 CPython 3.12.16）在主对话出站请求上除 `Authorization`、`X-RACCOON-Session-ID`、`X-RACCOON-Turn-ID` 外，还固定携带 `X-RACCOON-Call-Kind: main_chat`、Stainless SDK 头（`User-Agent: AsyncOpenAI/Python 2.8.0`、`X-Stainless-*`）和桌面身份头（`X-Client-Name: @raccoon/office-desktop`、`X-Client-Platform: desktop-<os>-<arch>`、`X-Client-Version: v1.3.3`、`X-Client-Channel: official`，有真实值时还有 `X-Client-OS-Version`）。流式调用同样发送 `Accept: application/json`，是否 SSE 由 body 的 `stream: true` 决定。此前网关只补了会话和轮次两个头，其余沿用普通 Go HTTP 客户端的默认值。

**修复（历史，v0.2.56 已调整）。** `sendCCUpstreamRequest` 的小浣熊分支在账号头覆写之后写入上述客户端身份头和 `main_chat` 调用类型，`Accept` 与官方 SDK 一致；`X-Client-OS-Version` 取 Linux `/proc/sys/kernel/osrelease`，取不到则省略该可选头。官方客户端还会发送 `x-client-device-id`，本网关不伪造设备标识，因此不发。后台连接测试的小浣熊聊天请求也补齐会话/轮次/调用类型和客户端身份头，与真实转发保持一致。

**验证。** 单测覆盖头值、不覆盖 `Authorization` / `X-Org-Code`、非小浣熊账号不写 `X-RACCOON-Call-Kind`，以及 dispatch 实际出站头。真实凭证探针（同一账号、合成 14.8 万 Token 文档、DeepSeek Flash 1017、`raccoon_thinking_level=off`）：带会话头的多轮对话第 1 轮 `cached_tokens=0`，第 2、3 轮 `cached_tokens=147968`（首字约 1.9 秒）；不带会话头时第 2 轮 `cached_tokens=0`、第 3 轮无 `prompt_tokens_details`。官方 1.3.3 头、仅会话头和无头三组的冷/热首字处于同一量级，说明前缀缓存命中仍取决于稳定的会话/轮次头，客户端身份头不改变缓存行为。以上是单账号单次观测，不代表生产延迟。回归：在 `backend` 下运行 `go test ./internal/service -run 'TestRaccoonClientHeaders|TestApplyRaccoonConversationHeaders|TestRaccoonChatDispatchCarriesStableSessionHeaders' -count=1`。

### v0.2.50：容器内 BBR 修复长上下文首字（请求体上传瓶颈）

**根因。** 生产 `raccoon.stream_timing` 日志（12-12 → 12-18，带传输计时的记录 3.2 万条）与用量表逐条对齐：首字的绝对大头是 `conn_to_upload_ms`（拿到连接 → 请求体写完），不是 upstream prefill、不是等槽排队，也不是网关内处理。例：12-17 22:40:30 的请求 `request_bytes=658565`，`dispatch_to_conn_ms=496`，`conn_to_upload_ms=46564`，`upstream_post_upload_headers_ms=6453`，`forward_first_token_ms=53659`（用量表首字 53.66 s / 总耗时 55.54 s）；22:42:03 的 661 KB 请求 `conn_to_upload_ms=27674`＋`upstream_post_upload_headers_ms=8575` → `forward_first_token_ms=36774`。带图 2.31 MB 的请求 `conn_to_upload_ms=171657`。同一 VPS 到其他站点上行 4.8 MB/s，到 xiaohuanxiong.com（Volcengine WAF 180.184.181.237，RTT ≈206 ms，路径有丢包）凌晨中位 0.3–1.5 MB/s、白天 12–23 时仅 24–57 KB/s；默认 `cubic` 在这种长肥管道的丢包下拥塞窗口起不来。上游不接受 gzip 请求体（400），连接复用（`connection_reused=true`）对大请求也一样慢。

**修复。** 宿主 `sysctl` 改成 BBR 不会进入已存在 Docker 容器的网络命名空间（容器 netns 自带一份 `net.ipv4.tcp_congestion_control`，仍为 `cubic`）。在所有 `deploy/docker-compose*.yml` 的 `sub2api` 服务加：

```yaml
    sysctls:
      - net.ipv4.tcp_congestion_control=bbr
```

重建容器（`docker compose up -d sub2api`）后容器 netns 默认 `bbr`。宿主可另设 `/etc/sysctl.d/99-bbr.conf`：`net.core.default_qdisc=fq`、`net.ipv4.tcp_congestion_control=bbr`（`net.core.default_qdisc` 不进容器 netns，容器只用 BBR 即可）。

**验证。** 修前容器 netns = cubic：1.07 MB 请求 `conn_to_upload_ms` 42–64 s；改成 bbr 后容器内 Go 探针 1.07 MB 上传 1.1 s。重建容器后生产 `usage_logs`：18:45:32 的 198,144 缓存命中请求 `first_token_ms=1872`（修前同量级 36–54 s），18:46:11 的 19.9 万 Token 冷请求 `first_token_ms=5570`。该结论来自一次单机部署变更，不代表其他网络环境必然有同样收益；若宿主到上游的丢包/拥塞消失，BBR 与 cubic 的差距会收窄。

### v0.2.51：协议终态后后台读空上游响应体，恢复 HTTP/1.1 连接复用

**根因。** v0.2.50 之后的生产 `raccoon.stream_timing` 中位拆分：`dispatch_to_conn_ms` 486 ms（p90 1601）、`conn_to_upload_ms` 1283 ms、`upstream_post_upload_headers_ms` 4676 ms、响应头→首字 60 ms；`connection_reused` 87 条中仅 6 条为 true。流式读循环在 `[DONE]` 处 break 后直接 `resp.Body.Close()`：Go 1.27 的 `http.Transport` 在提前 Close 时只做 50 ms 的自动 drain（`maxPostCloseReadTime`），上游的 chunk 结束符通常赶不上这 50 ms，连接被丢弃，于是每个请求都要重新 TCP+TLS（中位约 0.49 s，p90 1.6 s）。

**修复。** 新增 `raccoonOfferStreamBodyForReuse(resp)`：协议终态后把还没读空的响应体交给有 2 s / 64 KiB 上限的后台 goroutine 读空再 Close；`resp.Body` 立即换成 `http.NoBody`，调用方的 defer Close 变成 no-op，账户槽不因 drain 被占用。接入 raw Chat 直转的 `terminal.sawDone` 路径与 `scanCCStream`（Responses/Messages 转换流）的 `SawDone` 路径。

**验证。** `TestRaccoonOfferStreamBodyForReuseKeepsConnectionAlive`（httptest 服务端用 `ConnState` 数新建连接；响应在 [DONE] 后保持打开 200 ms，超过 Go 的 50 ms 自动 drain）：带助手时两次请求只建 1 条连接，不带时建 2 条。回归：`go test -tags=unit ./internal/service ./internal/handler -run 'TestRaccoon' -count=1`（内存受限的机器加 `-gcflags=all=-l -p 1`）。

### v0.2.52：v0.2.51 测试的 errcheck 修正

`raccoon_stream_reuse_test.go` 的 `http.Flusher` 类型断言改成 comma-ok 形式，满足 golangci-lint `errcheck` 的 `check-type-assertions`。运行行为与 v0.2.51 相同。

### v0.2.53：小浣熊账号每日任务（一键执行与北京时间定时，1.3.9 流程见 v0.2.56）

**协议。** 从 `商汤小浣熊-1.3.3-amd64.deb` 逆向并实测 2026 冬季活动（`activity_code=2026-winter`）每日签到：`GET https://xiaohuanxiong.com/api/web/office/v3/activity_cases?activity_code=2026-winter&date=YYYY-MM-DD` 取当日题目；`GET https://community.xiaohuanxiong.com/api/web/community/v1/activities/2026-winter/checkin/calendar` 判断今日是否已签到；`POST .../winter/consent` 同意活动协议；`POST .../activity_cases/local_turns` 注册轮次（`session_id` 为新 UUIDv4，`turn_id = uuid5(NAMESPACE_URL, ["desktop-activity-first-turn", session_id, "2026-winter"])`）；向 `POST https://xiaohuanxiong.com/api/web/llm/v2/chat/completions`（模型 `raccoon-090dd3`、`stream: true`、`max_tokens: 80000`）以桌面 1.3.3 客户端身份头发送题目并读完 SSE；轮询 `local_turns/status` 得到 `first_success`（带 `receipt_id`）、`already_done` 或 `ineligible`，最后 `local_turns/complete`。签到请求不能带 `X-RACCOON-Call-Kind`，否则上游判定 `ineligible`。只允许直连或走账号代理访问两个官方域名，拒绝重定向。

**存储与接口。** 迁移 `255_raccoon_daily_tasks.sql` 新增 `raccoon_checkin_states`（账号 + 北京日期唯一，状态 `success`/`failed`，不把 `success` 降级）、`raccoon_task_runs`（手动/定时触发、`running`/`completed`/`failed` 与计数，定时任务每北京日唯一）与 `raccoon_task_run_items`。管理端接口在 `/api/v1/admin/raccoon-tasks` 下：`GET /overview`、`POST /run`（202，后台执行）、`GET|PUT /schedule`（设置项 `raccoon_task_schedule`，默认 09:00 关闭）、`GET /runs?status=active|completed|all`。账号列表/详情响应在 `raccoon` 账号上附带 `raccoon_checkin`（`checked_in`、`status`、`receipt_id`、`message`、`checked_at`）。手动一键执行与定时任务互不影响；同进程同一时刻只跑一个批次；每批 `min(8, 账号数)` 个并发 worker，单账号超时 5 分钟；已成功签到或上游日历显示今日已签到的账号自动跳过并标记。定时调度每 30 秒检查北京时间（固定 Asia/Shanghai，不随服务器时区变化），到点且当日尚未触发过则启动一次；服务重启会把中断的 `running` 批次标记为失败。

**前端。** 侧边栏「账号管理」下方新增「小浣熊任务」（`/admin/raccoon-tasks`）：今日汇总、账号状态表、每日定时开关与时间保存、一键执行按钮（后台执行，页面 2 秒轮询到结束自动刷新），任务列表分为「正在完成 / 已完成 / 全部」三个标签，可展开查看每个账号的结果与回执。账号管理页的小浣熊账号平台列显示「已签到 / 未签到 / 签到失败」标签并在提示中给出发放时间与回执。

**验证。** 真实凭证单日实测：首次执行返回 `first_success`（receipt 642981 / 644944），再次执行日历命中 `checked_auto` 返回 `already_done`，任务列表记为跳过。单测覆盖协议顺序与头、UUIDv5 向量、跳过已签到、并发上限 8、并发启动冲突、北京时间定时每日一次、定时关闭、日历失败、代理与域名白名单；仓储测试用 sqlmock 覆盖状态不降级、批次计数与重启中断；管理端与前端单测覆盖接口、标签与页面交互。本机用嵌入式前端 + PostgreSQL + Redis 实际运行并截图确认：空状态按钮禁用、创建账号后一键执行、轮询结束、三个标签、第二次执行自动跳过、定时保存为 07:35、账号管理页显示「已签到 / 签到失败」。

## v0.2.54：积分停调和会话隔离

- 仅小浣熊 OAuth 推理和后台连接测试把 HTTP 400 的 `error.code=1000007` 识别为积分不足。错误码被遮盖或缺失时，必须精确匹配 `invalid_request_error` 和原生的“积分余额不足，请充值后重试”。其他明确错误码、附件不支持、普通参数错误不命中。`429/200109` 仍执行独立的限制处理，不能用这条换号路径重试。
- 上游明确拒绝，或实时接口确认 `available_points` 或已返回的 `total_chargeable_points` 为零时，以账号的临时停调字段记录 30 分钟冷却，保留手动开关。五分钟轮询仍可查询余额；仍为零且剩余冷却不超过十分钟时续期，实时余额恢复则提前解除。读取失败、缓存、旧登录、旧代理、旧冷却的迟到结果和 OAuth 刷新不能提前解除。查询持续不可用时冷却会自然到期，下次明确拒绝会重新停调。新余额优先于旧的完整账单，账单不全不计算使用比例。
- Chat Completions、Responses、Messages 在可重试且未提交有效输出时，沿用原请求的切换上限，排除耗尽账号，不在该账号上重放。后台单账号测试只报告所选账号。管理员可从“积分已用尽”状态查看冷却截止时间。
- 小浣熊分组在协议转换前统一提取会话信号。调度键及兼容键按本站 API Key ID 隔离；原生会话还包含上游账号与组织身份。UA、请求 ID、轮次 ID 不用作会话边界。若多个终端用户共用一个 API Key，应为每段独立对话指定不同的 `X-Session-ID`，后续轮次保持不变，并发送需要的完整历史。避免复用同一 `prompt_cache_key` 代替每个会话的 ID。无显式标识时只能按用户字段、模型、系统/工具前缀和首条用户消息等推断；这些信息相同的对话无法可靠区分，粘性也不等于上游保存了对话历史。
- 会话键使用新命名空间。上线后已有会话可能首次重新选路、缓存重新预热，无需清空 Redis。验证时先确认一个会话在变更或移除 UA 后仍命中同一账号和上游会话，再验证积分不足切换后后续轮次留在新账号。不要把上游真实命中率与模拟用量或单次是否有缓存读取混为一谈。

## v0.2.55：首字计时补齐与 0 Token 泄漏修复

- **非流式改走上游 SSE 并记录首字耗时。** 小浣熊非流式请求（Chat Completions、Responses、Messages 三个入口）出站统一改为 `stream: true` + `stream_options.include_usage: true`，同样启用 `Accept-Encoding: identity` 与 egress 用量策略预取。网关通过 `readRaccoonBufferedChatResponse` 实时消费上游 SSE 并记录首个有效输出的 `first_token_ms`（上游直接返回 JSON 时自动回退原解析路径），聚合还原完整响应并显式返回 `Content-Type: application/json; charset=utf-8`，`[DONE]` 后继续回收连接复用；空完成或截断与流式一致触发故障转移。
- **流式首字、推理字段、前导空白、角色去重与心跳报错修复。** 输出与推理识别扩展支持 `thought`、`thinking_content`、`reasoning_details`（字符串或 `{text, summary}` 数组）及 `content` 数组中的 `output_text`；新增 `sawAnyDelta` 追踪并在成功产出有效输出或增量时按 `firstDeltaMs → firstDataMs` 兜底记录首字耗时。直转 Chat 首帧已写出 `role=assistant` 时自动去重缓冲区内重复的纯角色空帧；转换流保留首个有效输出前最多 16 条非空增量，避免吞掉前导空白。Responses 与 Messages 转换流在发起上游请求前启动 SSE 心跳；若心跳已提交而上游返回错误，原子停止心跳并按协议发送合法的 SSE 错误事件（`response.failed` / `error`）。
- **用量合并与兜底对账修复。** `mergeUsage` 同步更新 `input_tokens_details` 与 `prompt_tokens_details` 的缓存读写和推理计数，防止零值 `input_tokens_details` 覆盖已观测的 `cached_tokens`；`reconcileTotal()` 在 `total_tokens == 0` 时同样从 `completion_tokens_details.reasoning_tokens`、`output_tokens_details.reasoning_tokens` 或顶层 `reasoning_tokens` 恢复输出计数，并在流中断/断开路径同步执行以保留已收到的部分用量；非小浣熊 OpenAI API Key 流采用单调合并，并统一仅用量帧判定（`usage` 为对象且 `choices` 缺失/为空）。
- **直连与混合池统一拦截未计费 0/0 用量日志。** 直连 Chat/Responses/Messages 与混合分组池（Composite Pool）四个入账入口统一接入 `ShouldSkipUnmeteredOpenAIZeroUsage`，同时将 `IsUnmeteredChatReadFailure` 扩展为检查 `FirstTokenMs != nil || RawChatFirstTextFlushMs != nil`，避免仅输出推理或工具调用后读流失败、转发报错或客户端断开时生成 0/0 用量记录，已收到的真实部分用量照常保留。
- **混合分组池故障转移与单账号空输出重试。** 混合分组池接入小浣熊调度计时与 Ops 首字观测，允许在仅写出心跳或非语义 `role=assistant` 首帧后继续换号；候选耗尽时按流状态写出 SSE 错误并记录 Ops 流失败。`/v1/responses` 的 `RaccoonEmptyOutputReason` 解除 1 次切换限制，与其他入口一致按 `maxAccountSwitches` 切换；直连与混合池 6 条转发回路在单账号池因空输出耗尽时允许最多 1 次带可取消 100 ms 间隔的同账号重试，不改变多账号池的换号调度。
- **级联缓冲流式补齐首字耗时。** Responses 承载的 Chat/Messages 缓冲流及 Anthropic 承载的 Chat/Responses 缓冲流统一观测 `first_token_ms`，跳过注释、心跳与空占位并在首个真实模型输出事件处记录首字耗时。


## v0.2.56：对齐桌面客户端 1.3.9 的聊天、图片、文档与签到链路

**协议依据。** 重新解包 `商汤小浣熊-1.3.9-amd64.deb`（`@raccoon/office-desktop` 1.3.9，内置 box-agent 1.0.10 / openai-python 2.8.0 / CPython 3.12.16）并做真实请求验证。六个链路（Chat Completions、Responses、Anthropic Messages、图片生成/编辑、文档/附件、签到/活动）均没有客户端请求签名、HMAC 负载签名或设备证明：请求只依赖 Bearer access token、可选 `X-Org-Code`、会话/轮次/标题头和客户端身份头；云文件上传/下载地址由服务端签发，客户端只校验并转发。唯一发现的 HMAC 派生头是桌面心跳 `GET /api/web/desktop/v1/runtime/hb` 的 `X-Raccoon-Runtime-Id`：`window = floor(nowMs / 300000)`，以账号 `user_info.uuid` 小写值作为 HMAC-SHA256 密钥对 `String(window)` 计算，取前 16 字节并设置 UUID v8/variant 位。该算法已实现为 `raccoonoauth.RuntimeID` 并用桌面测试向量（uuid `123e4567-e89b-12d3-a456-426614174000`、`nowMs=1700000000000` → `d5e8f6e2-5090-8cc5-b388-412cd02e9d95`）锁定；心跳不属于推理反代链路，网关不伪造 `X-Client-Device-Id`。

**聊天协议 1.3.9。**

- 客户端版本升为 `v1.3.9`；主对话不再发送 `X-RACCOON-Call-Kind`（旧版固定 `main_chat`，1.3.9 主对话省略该头；签到带 `main_chat` 会导致 `ineligible`）。仅当调用方显式提供已知内部类型（`title_generate`、`context_summary`、`utility`、`subagent_step`、`memory_extract`、`memory_experience`、`experience_extract`、`experience_consolidate`）时才透传。
- 所有小浣熊聊天轮次发送 `X-RACCOON-Title`：优先使用入站头（去除控制字符、长度受限），否则默认 `Box-Agent`。
- 补齐 OpenAI SDK 2.8.0 出站头：`X-Stainless-Raw-Response: raw`、`X-Stainless-Read-Timeout: 1200.0`，与既有 `User-Agent: AsyncOpenAI/Python 2.8.0`、`X-Stainless-*`、`X-Client-Name: @raccoon/office-desktop`、`X-Client-Platform: desktop-<os>-<arch>`、`X-Client-Version: v1.3.9`、`X-Client-Channel: official` 保持一致。流式请求继续使用 `Accept-Encoding: identity` 以稳定逐帧解析（官方 httpx 默认 `gzip, deflate`，这是网关侧刻意保留的传输差异）。
- 认证刷新对齐 1.3.9：HTTP 401 或 HTTP 200 JSON 业务拒绝（顶层/错误 `code` 为 `200003`/`"200003"`，或错误文本含 `authorization_verify_error`/`200003`，且不是网关限流码 `200109`）时，使用被拒绝的令牌强制刷新一次并重放请求；重试后仍为业务拒绝则按 HTTP 401 路径处理。流式 SSE 与正常成功响应不扫描正文，正常回复内容即使包含数字 `200003` 也不会触发刷新。刷新沿用仓库既有的渲染器 Bearer 旧令牌 `/api/web/auth/v1/refresh` 流程（`lifecycle.go`），未改为 box-agent auth.json 的无 `Authorization` 刷新变体。
- 请求体保持代理语义：客户端显式提供的 `max_tokens`、`reasoning_effort`、`thinking`、未知字段与工具定义原样保留，现有 `raccoonoauth` 归一化逻辑继续生效；不强制套用桌面按 catalog `raccoonThinking`/`maxTokens` 生成的默认值或裁剪，避免覆盖调用方显式参数。桌面 1.3.9 与该行为的差异属于网关有意保留的兼容选择。
- 桌面存在两套身份：box-agent 推理请求用 `@raccoon/office-desktop` / `v1.3.9` / `desktop-<os>-<arch>`；Electron 渲染器请求用 `raccoon-work` / `1.3.9` / `desktop-<os>` / `X-Client-Page`。二者不混用。
- 模型目录请求追加 `?include_upgrade_model_previews=true`，超时改为 10 秒；仍只返回可见模型，不换号或造假默认模型。

**图片生成/编辑链路。**

- 新增 `backend/internal/service/raccoon_images.go`，在网关 `/v1/images/generations`、`/v1/images/edits`（含根路径别名）中支持小浣熊 OAuth 账号：生成走 `POST https://xiaohuanxiong.com/api/web/llm/v2/images/gen`，JSON `{model, prompt, size, ...}`（默认模型 `gpt-image-1`，默认尺寸 `1024x1024`）；编辑走 `POST .../images/edits`，multipart 字段 `prompt`、`size`（及可选质量/背景/格式字段）和重复的 `image` 文件段，**不发送 `model` 字段**。若生成请求带参考图（multipart `image` 或 JSON data URL），自动改走编辑端点。
- 请求头与 box-agent `GenerateImageTool` 一致：`Accept: application/json, image/*`、`Authorization: Bearer`、可选 `X-Org-Code`、`X-RACCOON-Session-ID`、`X-RACCOON-Turn-ID`、`X-RACCOON-Title`；不带 `X-RACCOON-Call-Kind`、不带 box-agent `X-Client-*` 推理身份头。
- 尺寸归一化复刻 box-agent：生成端点按 16 像素网格对齐并保证至少 1024×1024 像素（规范比例 1:1、16:9、9:16、4:3、3:4、3:2、2:3、21:9 按单位网格放大；其他比例按像素预算放大后再向上取 16 的倍数）；编辑端点对已满足 1024×1024 像素的显式尺寸原样保留，否则等比放大。`auto`/空值使用 `1024x1024`。
- 响应既支持原始 `image/*` 字节（网关封装为 `data[].b64_json`），也支持 OpenAI Images JSON 以及 `code==0` 信封中的 `b64_json`/`base64`/`image_base64`/`image`/`url`/`signed_url` 等字段；统一输出 `application/json; charset=utf-8` 的 OpenAI Images 形状并提取用量、图片数与输出尺寸。
- 错误与生命周期：HTTP 401 或业务码 `200003`（数字或字符串）触发一次凭证刷新重试，第二次仍失败返回 401 `token_expired`；`200109` 按账号限制处理并进入冷却；`1000007` 按积分不足切换账号；未知业务码映射 502。`n>1`、`stream`、`response_format!=b64_json`、SVG/partial_images 等不支持选项显式返回 400；`mask` 与参考图支持 multipart 或 base64 data URL，拒绝远程 URL/非图片类型。
- 路由、处理器、能力与调度：`/v1/images/*` 放行 `PlatformRaccoon`，`SupportsOpenAIImageCapability` 允许小浣熊 OAuth，图片调度按解析后的目标平台选择账号（兼容原有 OpenAI 调用），分组仍需开启 `allow_image_generation`。同一分组在开启异步图片任务（对象存储）时也可通过 `/v1/images/*/async` 提交小浣熊任务并轮询 `/v1/images/tasks/:id`。图片请求体在桌面字段之外透传客户端显式提供的质量/背景/格式等 OpenAI Images 可选字段（桌面只发送 `model`/`prompt`/`size`），未提供时请求体与桌面一致。

**文档/附件链路。**

- `raccoonoauth/document_extract.go` 新增纯 Go 文档文本提取：PDF（内容流与 ToUnicode CMap 尽力解析，压缩流上限 32 MiB）、DOCX（WordprocessingML）、XLSX（共享字符串、内联字符串、多工作表行）、PPTX（按页序提取）；文本规范化后作为文本块注入。无法提取（扫描件/损坏/无文本）或超限返回明确附件错误，不静默丢弃。
- `PrepareChatAttachments` 现在覆盖 Chat `file` 内联文本与 PDF/DOCX/XLSX/PPTX data URL；Responses `input_file`、Anthropic `document` 经现有桥转换为 Chat `file` 后走同一路径；`file_id`、`file_url` 或非 user 附件继续显式拒绝。单文件 32 MiB、提取文本总上限 4 MiB；未知二进制类型（如图片文件块）保持原样。
- 桌面本地聊天的文档实际通过 ACP `resource_link` + 本地工具读取，不走 HTTP 上传；网关的文档链路以 OpenAI/Responses/Anthropic 客户端附件为入口。桌面 1.3.9 额外包含的原生 agent 文件上传/绑定（`/api/web/office/v3/agent/files`、`/agent/sessions/{id}/binding`）与 Cloud Files（`/api/web/cloud_agent/v1/files`）协议已逆向记录，但本网关当前离线聊天转发不代理这些管理/云端存储端点。

**自动签到链路 1.3.9。**

- 流程顺序对齐桌面：日历查询 → 当日题目 `activity_cases` → 社区协议 `GET /winter/consent`（`accepted` 必须为布尔值；false 时才 `POST {accepted:true}`）→ 注册 `local_turns` → 聊天完成 → 先调用 `local_turns/complete`，若仍为 `pending` 再按 `[2s, 10s, 20s, 30s, 60s]` 退避轮询 `local_turns/status`，直到 `first_success` / `already_done` / `ineligible`。
- 请求头与超时：社区 calendar/consent 只带 `Authorization`（POST 加 JSON `Content-Type`），不发 `X-Org-Code`；`local_turns` 使用渲染器身份 `X-Client-Name: raccoon-work`、`X-Client-Version: 1.3.9`、`X-Client-Platform: desktop-<os>`、`X-Client-Page: background`，不发 `X-Org-Code`、`X-Client-Channel` 或设备号；所有活动/本地轮次请求 8 秒超时。仅 `local_turns` 创建在 502/503/504 或网络错误时重试一次，`complete`/`status` 不重试。
- 聊天轮模型改为 1.3.9 builtin 自动路由默认 `raccoon-405a1c`、`max_tokens: 100000`，`X-RACCOON-Title` 取题目文本前 15 个 Unicode 码点（空白折叠、控制字符清理，空则回退题目名/`Box-Agent`），仍不发送 `X-RACCOON-Call-Kind`。`first_success` 不再因回执或日期字段缺失误判失败，回执/日期用于结果展示。
- 真实凭证实测（3 个账号）：`POST /api/v1/admin/raccoon-tasks/run` 后三个账号均 `success`，回执 `1198669`、`1198670`、`1198671`；概览显示 3/3 已签到。测试轮刚结束的 `local_turns` 响应与桌面退避一致。

**真实网关验证摘要（本机 PostgreSQL + Redis + 本次构建，独立测试分组/API Key）。**

- Chat Completions / Responses / Anthropic Messages：非流式与流式文本、工具调用（Chat 工具续写、Responses flat tools、Messages tool_use）、图片输入识别、DOCX 附件（非流式三协议 + 流式三协议）全部 200 且内容/终止帧校验通过（矩阵 12/12）。
- 图片：`/v1/images/generations`（512x512 归一化为 1024x1024，gpt-image-1，约 13.6s，返回 1 张 b64_json 与 usage）与 `/v1/images/edits`（multipart PNG，约 14.8s，返回 b64_json 与 image/text token usage）均 200。
- 模型目录：三个账号同步均 200 并返回 10 个可见模型。
- 单测：`./internal/pkg/raccoonoauth`、`./internal/pkg/apicompat`、`./internal/service -run TestRaccoon...`、`./internal/handler -run TestOpenAIImages|TestRaccoon|TestImageTask|TestImages` 通过。

## v0.2.57：Max Tokens/思考、缓存模拟清理、用量窗口、同步首字与调度修复

**桌面 1.3.9 模型能力与参数。** 模型目录同步改为严格解析原生 `categories[].models[]` 信封（要求 `code===0`、存在 `chat` 分类，保留隐藏模型元数据供默认模型选择，可见列表只暴露可见模型），并把 `params.raccoon_thinking`、`max_tokens`、`reasoning_efforts`、`tags`、`ability_level` 写入账号的 upstream metadata 快照；内置 1.3.9 13 个模型能力表用于尚未同步的账号。该实现纠正了 v0.2.56 中“不套用桌面默认 max_tokens/思考能力”的临时选择：**客户端显式参数仍优先**，但缺省 `max_tokens` 会按账号目录 `params.max_tokens` → 80000 兜底补齐；`max_completion_tokens` 别名归一化为 `max_tokens`；`sn-sensenova-6-8-flash-lite` 上限 65536。Chat 与 Responses/Anthropic 桥接后的 Chat 请求统一应用同一契约，支持 `raccoon_thinking_level`、`reasoning_effort`/`reasoningEffort`、`thinking`、`enable_thinking`、`extra_body` 与目录档位映射（`ResolveLevel` 映射到最近可用档位）。上游若返回 `unsupported_parameter` 且要求改用 `max_completion_tokens`，仅重试一次并记住 `(targetURL, model)` 绑定；重试请求会同步更新 `ContentLength` 与 `GetBody`，避免旧长度截断改写后的 JSON，后续请求直接使用 `max_completion_tokens`。

**缓存模拟链路净化。** 级联 Sub2API 时，内层网关注释为展示用途的 `X-Sub2API-Usage-Mode: simulated` 投影（包含把 Anthropic `input_tokens` 改为未缓存残差、其余计数写入缓存读写）此前会被外层当作真实 usage 写入账本。现在所有上游响应传输边界统一接入 `wrapSimulatedUsageResponse`：仅对带 `simulated` 头的响应，在 JSON 与 SSE 行级别还原 Anthropic 包含性 `input_tokens`（加上 cache write/read 及 `cache_creation` 明细）、清零所有模拟缓存字段及其 TTL 明细（保留非缓存 prompt/output 与真实 reasoning 字段），并移除对外误记的缓存写入；无该头的真实响应完全不改。同时修复 egress 模拟投影：缩放百分比下正数小输出/输入不再舍入为 0；Responses/Chat 的 cache write TTL 明细与投影后的写总量按比例重新分配，避免投影明细与总数不一致。真实请求驱动客户端可见模拟值，但账本仍保留真实值。

**0 Token 修复与失败不计费。** 小浣熊上游 usage 缺失或上报 `output=0` 但存在真实回复时，`ensureEstimatedOutput` 使用有界回复样本（最多 4096 字节、本地 tokenizer 或 `size/4` 兜底）生成估算输出并写入 `usage.OutputTokens`，使其成为可计费输出；客户端 JSON/流终止帧保留 `x_sub2api_output_tokens_estimated: true` 标记，下游解析器不再因该标记把输出清零。估算只在成功终止且非客户端断流时触发：失败、截断、上游错误事件与客户端断开仍只保留上游已上报的部分 usage（无上报则 0/0 跳过记账）；`reconcileTotal` 对失败但上游已上报 `total_tokens`/reasoning 计数的部分响应仍照常对账。

**用量窗口显示。** Raccoon 用量服务的失败缓存超过错误退避后，被动读取也会重试而不是一直返回旧失败观察；重试成功可自动恢复完整余额/账单。凭证错误分类不再把所有错误映射为 `unauthenticated`：仅 `ErrLoginRequired` 提示重新登录，刷新超时/并发刷新/校验失败归为 `upstream_error`，暂停账号为 `account_unavailable`，配置缺失为 `configuration_error`。前端 Raccoon 用量面板补齐 `forbidden`、`upstream_error`、`network_error`、`invalid_response`、`configuration_error`、`account_unavailable` 的独立中英文文案，通用兜底去掉误导性的“检查登录状态”；账单失败时仍展示已获取的实时可用积分，不用错误详情覆盖。

**同步请求首字计时。** 补齐非流式请求写入 `first_token_ms`：新增 `firstByteReader` 在首个非空上游响应体读取时计时（不缓存正文），覆盖 Raccoon JSON 回退、共享 Chat Completions JSON reader、非 Raccoon raw Chat JSON、Responses/Grok/Passthrough 非流、OpenAI 原生 Anthropic 缓冲 SSE（Messages/Chat/Responses）、通用 Gateway/Bedrock/Antigravity/Passthrough、Gemini compat 非流；有真实输出的同步请求在结果与用量日志中记录 `FirstTokenMs`，无输出失败请求不记录假首字。Raccoon 缓冲流式与非流式均统一在首个有效模型输出/字节处计时。

**全站账号调度（Legacy load-aware 路径）。** 过去粘性账号满载时调度器会直接返回最长 120 秒的 `StickySessionWaitTimeout` 等待计划，即使池中其他账号空闲；这是转换 API “选号阶段加载半天”的主要根因。现在 legacy `LoadBatchEnabled=true` 路径在粘性账号槽位忙时先尝试其他空闲候选（负载批选 + 实际抢槽），成功则本次临时溢出且**不重写**会话粘性绑定，只有无空闲账号时才回退粘性等待；`LoadBatchEnabled=false` 路径也新增粘性溢出尝试。容量筛选改为按 `CurrentConcurrency >= EffectiveLoadFactor()` 判断实际满载，而不是被等待队列抬高的 `LoadRate>=100` 误判空闲账号不可用。高级调度器（`openai_advanced_scheduler_enabled=true`）保持既定显式/多轮粘性策略不变。

**真实凭证验收摘要（本机 PostgreSQL + Redis + 独立测试分组/API Key，2026-12-31）。** 使用 3 个真实小浣熊 OAuth 账号；31 项检查全部通过：
- 三个账号模型目录同步均 200：10 个可见模型、13 个元数据、默认 `raccoon-090dd3`，`sn-deepseek-v4-1-flash-1017` 的 `raccoon_thinking` 为 managed/supported/can_disable、max_output 100000。
- 三个账号用量窗口（`source=active&force=true`）均 200 且 `usage_complete=true`、无 `error_code`，三个账号均返回完整实时可用积分与已用账单。
- Chat/Responses/Messages 同步请求与 Chat 流式请求均 200；用量日志 output>0、`first_token_ms` 均非空（示例 891 / 1757 / 1045 / 634 ms），缓存计数为真实 0 而非全量模拟写入。
- `max_tokens=8` 与 `max_completion_tokens=8` 两种写法均 200 且 `finish_reason=length`、output=8；`reasoning_effort=high` 流式返回推理内容；Messages `thinking.budget_tokens=4096` 返回 thinking 块。
- 开启缓存模拟后客户端响应头 `X-Sub2API-Usage-Mode: simulated`、客户端投影 `(cached=19, write=2)`，账本仍为真实 `(0, 0)`；关闭后恢复原设置。
- 调度实测：将粘性账号并发压到 1 并占用一个 37 秒慢流时，同一 `Session-ID` 的第二个请求 0.71 秒内溢出到另一空闲账号（未重写绑定）；慢流结束后第三个同会话请求回到原粘性账号。
- 签到任务（2026-12-31）：3 个账号全部 `success`（今日已签到，自动跳过），概览 3/3。前端全量单测 3404 passed / 1 skipped、lint、i18n 检查、类型检查与生产构建通过；后端全量 `go test -tags=unit ./...`、`go vet ./...`、`golangci-lint` 0 issues。

## v0.2.58：积分账单协议对齐与 403 立即停调

**桌面 1.3.9 积分/账单协议（不再猜协议）。** 从已解包的 1.3.9 渲染进程 bundle 核对 `getBills`/`getBalance`/`fetchWithAuth` 后修正：
- 账单请求固定为 `GET /api/web/points/v2/bills?paging.limit=20&type=all`，后续页按 `&cursor=<urlencoded>` 追加（与桌面 `URLSearchParams` 的键顺序一致）；此前使用的 `paging.limit=100` 不是桌面行为。
- 积分与账单请求补齐 `Accept: */*`、`Content-Type: application/json`、`X-Raccoon-Language: zh`，并沿用账号身份与渲染器头 `X-Client-Name: raccoon-work`、`X-Client-Platform: desktop-<os>`、`X-Client-Version: 1.3.9`、`X-Client-Page: background`；不发送桌面渲染进程没有的 `X-Client-Device-ID`。
- `ParsePointsBills` 按桌面回退顺序解析：cursor 依次取 `next_cursor ?? cursor ?? paging.next_cursor ?? paging.cursor`，`has_more` 取 `has_more ?? paging.has_more ?? !!cursor`，返回 `has_more && !!cursor`；缺少 `has_more` 不再直接判无效，仍拒绝 `has_more=true` 却无 cursor、超长 cursor、缺 ID/积分的条目。`NextCursor` 即使 `has_more=false` 也保留最后游标，供用量窗口边界使用。
- 桌面端没有“总已用积分”聚合接口，已用积分只能来自完整账单（同组/同单据去重，负数账单组求和，不乘 `bill_count`）；分页失败时不会伪造已用值或进度条，而是以已获取的实时余额展示诚实信息。

**积分显示条信息补全。** 后端余额与账单仍在同一请求内获取：余额成功、账单失败（如 403）时保留实时余额与 6 个余额分桶（`daily_points`、`monthly_points`、`reward_points`、`topup_points`、`enterprise_topup_points`、`total_chargeable_points`），`usage_complete=false` 且不显示已用/进度；禁用账号仍可从磁盘快照恢复余额。前端 `RaccoonUsagePanel` 在拿不到进度或完整账单但存在余额分桶时，内联展示余额明细（`data-testid="raccoon-balance-breakdown"`，每项 `balance-<key>`），不显示误导的百分比或“已用 —”空条。403 账单失败的错误码为 `forbidden`，中英文文案明确说明上游拒绝积分与账单访问并已自动关闭调度。

**上游明确 403 立即关闭调度。** 新增 `RaccoonForbiddenMessage` 与共享判定：任何已认证的小浣熊上游 403（排除 Cloudflare 1010；200109 仍走 429 分类、1000007 仍走 400 分类）都通过原子 SQL CAS 持久化 `accounts.status='error'`、`schedulable=false`、安全错误文案，并写入 `scheduler_outbox`、同步调度器账号快照；CAS 基于本次尝试的凭证（忽略瞬态 `raccoon_200109_pending`）与代理，避免过期 403 误关刚完成的新登录、轮换凭证或不同代理账号。覆盖入口：
- 积分余额/账单查询（`points`）和用量刷新时凭证刷新 403；
- Chat/Responses/Messages 上游 403（failover 路径与 `RateLimitService.HandleUpstreamError` 路径均立即停调，不再走通用临时停调）；
- 图片生成/编辑业务结果 403（先于业务错误解析处理，并触发 failover 错误）；
- 模型目录同步、后台账号连接测试、签到（日历/同意/提交）403；
- OAuth 刷新/校验 403，包括刷新中凭证已轮换后仍返回 403 的持久化分支；令牌刷新器与任务调度器共用同一 CAS 语义。

**真实凭证与真实数据库验收（2026-12-31，本机 PostgreSQL + Redis，3 个真实小浣熊 OAuth 账号）。**
- 从 1.3.9 bundle 提取的协议直连探针：目标账号余额 7100；`paging.limit=20&type=all` 全部 6 页均 200、去重 113 条、已用 1896；相同请求头下 `paging.limit=100` 为 2 页去重 114 条、已用 1900。两组对照验证了桌面分页与头部行为（真实账号未触发 403，因此未人为诱导 403）。
- 候选二进制 `0.2.58`（嵌入前端构建产物）端到端 30/30 通过：3 个账号模型同步 200（10 可见/13 元数据、默认 `raccoon-090dd3`、thinking managed/max_output 100000）；3 个账号用量窗口 `complete=true`、无错误码、6 个余额分桶齐全，示例可用/已用 5177/3823、1220/7780、5493/3507；Chat/Responses/Messages 同步与 Chat 流式 200，日志 output 2/2/1/2、首字 971/698/812/694 ms，缓存计数为真实 0；签到概览 3/3 已签；全部检查后 3 个账号仍为 active 且可调度。
- 403 停调在真实本地 PostgreSQL 事务中验证了 CAS 原子更新与回滚（临时测试事务回滚，未留数据）；Go 单测覆盖上述全部入口、Cloudflare 1010 排除、凭证/代理代际 CAS、签到 403 与刷新轮换分支；SQL mock 与集成测试文件覆盖 outbox 写入。真实上游账号均返回 200，未在真实账号上人工制造 403。
- 验证命令：后端 `go test -tags=unit ./... -count=1` 全通过、`go vet ./...`、限定包 `golangci-lint` 0 issues；前端 vitest 全量 3404 passed / 1 skipped、`vue-tsc -b`、`vite build`、eslint 与 i18n 检查通过；`gofmt` 与 `git diff --check` 通过。

**回滚。** 本版本无数据库结构迁移，回滚可直接部署 v0.2.57 二进制（提交 `dc26b53`）。回滚后不会自动恢复已被 403 置为 `error` 且 `schedulable=false` 的账号，需在确认上游权限恢复后由管理员重新启用或重新登录；这是有意的安全状态保留。前端旧静态资源随二进制嵌入，回滚二进制即可同时回滚界面。

## v0.2.59 小浣熊限流与账号调度恢复

- HTTP 403 仅说明本次访问被拒绝。积分、账单、目录、签到、连接测试、OAuth 和推理都不再据此关闭账号开关。账单失败仍保留已读到的余额。
- HTTP 403 或 429 返回顶层 `code` 或 `error.code` 为 `200109`（数字或字符串）时，本次请求立即停止。冷却结束后，原凭证验证通过才恢复。推理的 `1000007` 仍走积分不足处理。
- 普通 429、403 携带结构化限流信息或有效 `Retry-After` 时，优先遵守上游等待时间，缺失时使用网关的“429 默认回避”。到期自动恢复。关闭默认回避仍会遵守上游指定的等待时间。
- 升级时迁移 `256` 将匹配 v0.2.58 自动 403 错误全文且关闭调度的小浣熊 OAuth 账号转入待验证状态。旧版未记录拒绝原因，无法逐个还原历史分类。复检前不会分配推理请求。已删除、自动暂停且已到期、其他错误和单独手动停调的账号不处理。请保留后台凭证刷新，或在冷却到期后进行管理员刷新。

## v0.2.60 小浣熊调度与分组导入

- 管理后台导入账号时，选择有效目标分组，或明确选择暂不绑定。系统按平台匹配，所选分组均不兼容的账号单独报错。导入结果分别统计成功创建并绑定、成功创建但未绑定的账号。旧 API 调用方仍可省略 `group_ids`。标准模式下，请核对账号与调用方 API Key 是否属于同一分组。
- 普通 HTTP 403 只表示当前请求被拒绝。签到、余额、账单和模型目录的普通限流按操作、账号、登录凭证、组织和代理在当前进程内分别等待。等待时间优先使用 `Retry-After`，否则使用网关的「429 默认回避」。这些接口的限流不会暂停推理，账单限流仍保留实时余额。进程重启会清空辅助接口的本地等待记录。
- 推理限流仍遵守账号冷却。明确的 `200109` 仍须冷却后复检，复检失败的账号保持待验证，其他账号继续复检。已轮换且待验证的凭证即使没有刷新令牌，也会进入后台复检。手动暂停的账号保持暂停。实时余额明确耗尽时，沿用独立的积分恢复机制。
- 账号列表分别提示未分组、临时冷却、复检中、凭证失效和上游明确报告的模型不匹配。排查空池时先检查分组和手动开关，再检查冷却截止时间、复检状态和请求模型。单次 403 不足以判定需要重新登录。

## v0.2.61 小浣熊选号与换号耗时

- 普通调度先检查会话绑定。需要换号时，同一请求按分组复用候选快照和负载排序数据，跳过已失败、冷却、模型不匹配和满并发账号。保留优先级、会话亲和和成本策略，同等条件下打散候选。高级调度的首选候选都忙时继续检查剩余账号。
- 负载数据用于排序。每次出站仍须实际占用并发槽，按最新账号状态、凭证、代理及分组绑定复检。并发上限变化时释放旧槽并按新上限重新申请。普通调度找不到空闲槽时，先刷新批量负载再按原配置排队。
- 单个请求最多向小浣熊发送 5 次推理请求，包括第一次、参数兼容重发和凭证刷新后的重发。配置更低的换号上限仍生效。只在错误允许重试且可安全重放时换号。仅有一个账号且上游返回空输出时，保留一次同号重试，计入总次数。
- 慢请求日志 `raccoon.stream_timing` 中，`selection_ms` 是本轮选号耗时，`account_slot_ms` 是后续等槽耗时，`pre_forward_ms` 包含此前所有尝试，`inference_attempts` 是截至当前的小浣熊推理发送次数。`upstream_post_upload_headers_ms` 记录上传结束至收到响应头的时间。
- 从 `backend` 目录运行 `RACCOON_SELECTION_BENCH=1 go test -tags=integration -run '^TestRaccoonSelectionPool$' -count=1 -v ./internal/repository`，可用临时 PostgreSQL 和 Redis 容器复测 48 账号池。分位数只计入选择与抢槽，不含模型推理时间。
