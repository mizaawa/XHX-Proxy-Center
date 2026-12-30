# 多模态协议验证与文件转发修复（2026-12-08）

> **2026-12-09 验收更新：** 下文是 12 月 8 日临时验证服务的历史记录，不代表本次完整网关已全量验收。正式网关第 1 条测试账号的普通文本、文本附件、图片与工具往返已记录成功；PDF 同时出现上游明确的模型不支持错误，不能再将历史成功解释为当前稳定支持。
>
> **2026-12-30（v0.2.56）：** `PrepareChatAttachments` 已支持在网关内提取 PDF/DOCX/XLSX/PPTX 文本后注入，不再把二进制文档块直接发给上游；扫描件或无文本 PDF 会显式失败。详细协议与验收见 `docs/raccoon-integration.md` 文末 v0.2.56 章节。

## 已确认的范围

使用本机小浣熊客户端 `auth.json` 的 access_token（只读，不保存值），模型固定
`sn-deepseek-v4-1-flash-1017`，通过临时本地 HTTP 测试服务复用本仓库
`internal/pkg/apicompat`，真实请求小浣熊 `/api/web/llm/v2/chat/completions`。

这不是完整站点验收：账号管理、调度、代理、计费和前端仍没有因这些测试而完成。
`raccoonoauth.PrepareChatAttachments` 是待正式网关接线的提供方辅助函数；目前已在验证服务中调用。

| 能力 | Chat | Responses | Anthropic Messages |
|---|---|---|---|
| 工具调用 + tool result 往返，非流式及流式 | 实测通过 | 实测通过 | 首轮实测通过；第二轮复测遇到 429 |
| 内联 PNG，读取图中随机校验码 | 非流式/流式通过 | 非流式/流式通过 | 非流式/流式通过 |
| 内联 PDF，读取文档内校验码 | 非流式/流式通过 | 修复后非流式/流式通过 | 修复后非流式/流式通过 |
| 内联 UTF-8 文本文件 | 原始附件上游 400；已补转换 | 同左 | 同左 |

工具往返测试：要求调用合成 `fixture_lookup({"key":"probe"})`，验证调用名、参数和 ID，
返回合成 `TOOL_RESULT_92M7` 后再发起第二次真实请求，模型正确输出该值。
PNG 的期望值 `R8K3` 仅在图片像素中；PDF 的 `FILE_TOKEN_7G2M9` 仅在文件内。
这些校验值没有作为答案提供给模型，不以 HTTP 200 作为唯一成功条件。

文本文件转换的单元测试通过，但实时复测第一请求仍为 429。等待 65 秒后降频验证，
遇到 429 即停止，没有更换凭证、指纹、模型或无限重试。文本文件不能标为线上验收通过。

## 本次实际修复

- `responsesContentPartsToChatContent` / `chatContentFromSingleResponsesPart`：
  保留 `input_file` 的 filename、file_data、file_id 为 Chat `file` 内容块；支持消息数组、
  单内容对象和顶层文件输入。文件不能被静默忽略。无法解析的 file_url、空文件和非用户文档报错。
- `anthropicUserToChatMessages`：将 base64 `document` 转为 Chat `file`，保留与文字的顺序；
  也保留 tool_result 内的文档，将其附在相应后续 user 消息。URL 等不支持的来源明确报错。
- `PrepareChatAttachments`：将内联 UTF-8 文本文件解码为用户文字内容，保留文件名/边界。
  只处理列明的文本 MIME，不读取路径、不访问文件 URL、不解析任意主机。
  总解码文本上限 1 MiB；拒绝无效 UTF-8、NUL、无效 base64、非 user 来源及无法解析的 file_id。
  PDF 和其他二进制附件保持原字节供上游判断，不虚构抽取能力。

## 未验收项

- （历史限制）DOCX、XLSX、压缩包等其他二进制格式；v0.2.56 已补 DOCX/XLSX/PPTX/PDF 文本提取，旧格式 .doc/.xls/.ppt 与压缩包不在支持范围。
- 本地 `file://` 资源、桌面附件 ID 与云端文件 ID 不是同一种对象，不能直接互换。
- 文件上传 API、远程文件 URL 抓取和云端 file_id 生命周期未实现。
- 工具返回文件的所有组合（尤其 Responses 的 tool output 文档）未做端到端验收。
- 正式站点接入、跨账户代理调度、浏览器界面不在本轮临时验证服务覆盖内。

## 新 HAR 观测

598275 bytes，127 entries；SHA256
`b40d013dc1f1e162f3c3ec160b397a79788b50683307129f9774f30167f03cde`。
71 条小浣熊主站请求；未观察到主站上传请求、模型推理请求、SSE 或 WebSocket 帧。
这不代表用户未发送附件，只代表 HAR 没录到对应数据。
本机 1.2.9 的 `fileInputs.js` 使用 `resource_link` + `file://` 将本地附件交给 Agent，
而不是必定通过浏览器 HTTP 上传。

## 回归命令

```sh
cd backend
go test -count=10 ./internal/pkg/apicompat ./internal/pkg/raccoonoauth
go vet ./internal/pkg/apicompat ./internal/pkg/raccoonoauth
```

原始 HAR 和真实凭证不进入 Git；私有测试证据和回滚保存在工作区外的既有事务目录。
