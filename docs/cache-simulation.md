# 对外缓存用量模拟

管理入口：系统设置 → 缓存模拟（通用设置和登录条款之间）。默认关闭，不需要迁移数据库。配置保存到管理员设置，不向公共设置接口公开。可分别启用缓存模拟、Token 倍率和随机全未命中。需要恢复真实用量时关闭这三个开关。

- 缓存读取比例取自总输入；写入比例取自**扣除读取后的剩余输入**。剩余为未命中。比例和是否全未命中在每个 HTTP 请求或 Responses WebSocket 的每一轮固定。
- “同步请求不返回缓存命中”只影响非流式请求。独立倍率调整输入、输出及已有 Token 明细；随机全未命中只决定读写分配，不更改原有上游请求。
- 本站计费、余额、配额、用量归属和审计仍使用原始值。非默认的模拟输出使用 `X-Sub2API-Usage-Mode: simulated` 标示。模拟的缓存不是上游命中的证明，也不是实际费用减免。

| 客户端协议 | 处理的响应 |
|---|---|
| Chat Completions | JSON、SSE 的 usage chunk，含根路径别名 |
| Responses | JSON、SSE 和 Responses WebSocket；含根路径、Codex 别名及 compact。input_tokens 计数接口除外 |
| Anthropic Messages | JSON 和 message_start/message_delta，含 Antigravity 别名。输入、读取、写入为互斥计数 |
| Gemini 内容生成 | generateContent、streamGenerateContent 的 JSON、数组和 SSE；含 Antigravity 与模型动作的两种路径形式。原生 Gemini 没有缓存写入字段，不发明该字段 |

只处理已有的协议级 usage 或 usageMetadata，不新增缺失的用量对象，不遍历工具参数或模型正文。独立图片、音视频、Embeddings、Realtime、模型目录、缓存资源管理、计数和本站统计 API 不参与。四种协议中的图片输入和工具调用继续按所在协议处理。

示例：真实输入 10,000、输出 1,000；读 90%，剩余的 90% 写入，倍率 123%。客户端收到读 11,070、写 1,107、未命中 123，总输入 12,300、输出 1,230。请向客户端说明模拟值不能用于核对真实账单。

管理员通过 `GET` / `PUT /api/v1/admin/settings/cache-simulation` 读取或整体保存。跨域客户端可读取模拟响应头；在未启用策略时建立的 Responses WebSocket 需要重连才会开始模拟。网关先解压已支持的上游压缩格式；仍为未知编码的数据不当作明文修改。无法在网关配置的缓冲上限内重组的残帧返回写入错误，而不会混入未经投影的用量。
