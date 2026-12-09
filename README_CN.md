# XHX-Proxy-Center

**基于 [Sub2API](https://github.com/Wei-Shaw/sub2api) 的 AI API 网关与配额管理项目。**

[项目仓库](https://github.com/mizaawa/XHX-Proxy-Center) · [版本发布](https://github.com/mizaawa/XHX-Proxy-Center/releases) · [问题反馈](https://github.com/mizaawa/XHX-Proxy-Center/issues)

[English](README.md) | 中文 | [日本語](README_JA.md)

## 项目说明

本仓库用于 XHX-Proxy-Center 的独立维护和开发，不是 Sub2API 官方发布渠道。代码基线来自上游 main 的 v0.2.28，提交为 `aa5d53fe81509314f371d53e3b3aa6495ac88b00`（2026-12-08 导入）。上游代码和许可证予以保留，后续改动单独提交。

主要能力沿用上游实现：

- 多上游账号及 API Key 管理、请求转发与负载调度。
- 用户配额、限流、并发控制、用量记录与计费统计。
- Vue 管理后台、Go 后端、PostgreSQL 数据持久化和 Redis 缓存。
- Docker 部署，以及二进制安装、更新和回滚。

为保持兼容，Go module、二进制名、容器内路径和 Compose 服务名仍使用 `sub2api`，这不代表更新仍来自上游。

## 商汤小浣熊原生 OAuth（待发布）

账号管理新增 **商汤小浣熊** 平台，导入客户端 `auth.json` 或显式提交官方登录回调/授权码，不把原生凭证作为 API Key。

- 复用账号分组、代理、并发限制、模型映射和 Sub2API 调度链路。
- 对外提供 `/v1/chat/completions`、`/v1/responses`、`/v1/messages`，内部统一使用原生 Chat 接口；适配流式/非流式、工具调用和支持的内联附件。
- legacy 提前 300 秒刷新，使用现有刷新锁和条件更新；IAM access-only 凭证过期需重新登录。
- 不抢占客户端回调、不下载任意文件 URL、不轮换身份规避限流。

使用范围、验证命令和发布条件见 [小浣熊接入说明](docs/raccoon-integration.md)。代码能力不代表已发布或真实上游全部验收通过。

## 站内更新与发布来源

| 入口 | 本仓库配置 |
| --- | --- |
| 更新检查、历史版本及回滚 | `mizaawa/XHX-Proxy-Center` 的 GitHub Releases |
| 更新包与 checksums.txt | 同一仓库的 Release 附件 |
| 安装/回滚脚本 | 本仓库分支或版本标签下的 `deploy/install.sh` |
| Docker 镜像 | `ghcr.io/mizaawa/xhx-proxy-center:<版本>` |

更新缓存包含仓库标识，并使用独立 Redis key，不复用上游版本缓存。初始更新包和校验文件 URL 必须属于本仓库的 GitHub Release，不会在本仓库未发布时自动切回上游。

**Git 提交不等于可安装版本。** 站内更新生效前，需要在本仓库成功发布 Release、匹配平台的压缩包和 `checksums.txt`；容器更新还需要成功发布 GHCR 镜像。首次尚无 Release 或没有访问权限时，更新检查会返回警告，不能视为升级成功。

发布工作流见 [.github/workflows/release.yml](.github/workflows/release.yml)：保持 `backend/cmd/server/VERSION` 与 `v<版本>` 标签一致，再触发发布；正式发布前可使用手动 dry run。源码部署需要拉取并重建，Docker 部署需要拉取镜像并重建容器，不应依赖容器内二进制替换持久化升级。

## 获取代码

```bash
git clone https://github.com/mizaawa/XHX-Proxy-Center.git
cd XHX-Proxy-Center
```

## 本地开发

Gemini Code Assist / Google One 与 Antigravity 不再附带 Google OAuth 客户端凭据。使用哪个登录方式，就在部署环境配置对应的 `GEMINI_CLI_OAUTH_CLIENT_ID` / `GEMINI_CLI_OAUTH_CLIENT_SECRET` 或 `ANTIGRAVITY_OAUTH_CLIENT_ID` / `ANTIGRAVITY_OAUTH_CLIENT_SECRET`。自有 Gemini CLI 客户端还应设置已注册的 `GEMINI_CLI_OAUTH_REDIRECT_URI`。不使用这些登录方式可留空，API Key 接入不受影响。真实值不要提交到 Git。

版本以仓库配置为准：当前 `backend/go.mod` 要求 Go 1.27.4，Docker/CI 使用 Node.js 24、pnpm 9，部署模板使用 PostgreSQL 18 和 Redis 8。先准备可访问的数据库和 Redis。

```bash
corepack enable
corepack prepare pnpm@9 --activate
pnpm --dir frontend install --frozen-lockfile
```

在两个终端分别启动：

```bash
# 终端一：后端
cd backend
go run ./cmd/server
```

```bash
# 终端二：从仓库根目录启动前端
pnpm --dir frontend dev
```

后端默认端口为 8080，前端开发端口为 3000，代理目标可用 `VITE_DEV_PROXY_TARGET` 调整。首次启动不要预先复制 `config.yaml` 跳过初始化；在后端安装向导中配置数据库、Redis 和管理员账户。完整配置参考 [deploy/config.example.yaml](deploy/config.example.yaml)。

## 从本仓库源码构建 Docker 镜像

该方式不要求本仓库已发布镜像。在仓库根目录执行：

```bash
docker build -t ghcr.io/mizaawa/xhx-proxy-center:latest .
```

将 `deploy/.env.example` 复制为 `deploy/.env`，设置强密码、固定 `JWT_SECRET`、管理员信息，以及需要的 `TOTP_ENCRYPTION_KEY`。不要使用示例密码。生产环境配置 HTTPS，并按机器资源调整连接池和数据库参数。

```bash
cd deploy
docker compose -f docker-compose.local.yml up -d
docker compose -f docker-compose.local.yml ps
```

服务默认通过 [http://localhost:8080](http://localhost:8080) 访问。上线前确认数据库、Redis、初始化和健康检查正常。详细文档见 [deploy/README.md](deploy/README.md)。

发布镜像已存在后，容器更新可执行：

```bash
cd deploy
docker compose -f docker-compose.local.yml pull sub2api
docker compose -f docker-compose.local.yml up -d sub2api
```

升级前备份数据库、环境配置和持久化目录，生产环境优先固定版本标签。应用回滚不等于数据库迁移回滚。

## 校验与构建

```bash
pnpm --dir frontend lint:check
pnpm --dir frontend typecheck
pnpm --dir frontend test:run
pnpm --dir frontend build
cd backend
go test -tags=unit ./internal/service -run 'TestForkUpdate'
go test ./...
go build -tags=embed -o bin/sub2api ./cmd/server
```

前端构建产物写入 `backend/internal/web/dist`，嵌入式后端构建前先构建前端。部分完整测试需要数据库、Redis 或其他测试环境；以上是运行指令，不代表每次导入代码均已通过全量构建。

## 目录

| 路径 | 用途 |
| --- | --- |
| [backend/](backend/) | Go 后端、模型、迁移、更新服务 |
| [frontend/](frontend/) | Vue/TypeScript 管理界面 |
| [deploy/](deploy/) | 部署模板、安装和回滚脚本 |
| [docs/](docs/) | 功能与集成文档 |
| [.github/workflows/](.github/workflows/) | CI 与版本发布 |
| [DEV_GUIDE.md](DEV_GUIDE.md) | 继承的开发说明 |

## 来源、许可与使用边界

上游：[Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api)。感谢原项目及其贡献者。上游版权声明：Copyright (c) 2026 Wesley Liddick。

遵循 [GNU LGPL v3.0 或更高版本](LICENSE)，保留原许可证和来源声明；修改或再分发时请履行许可证义务。本仓库不声称与上游赞助商或服务商存在合作、背书或商业授权关系。

仅接入你有权使用的账户与服务，遵守服务条款及适用法律。不要提交 API Key、Token、数据库密码或真实用户数据。软件按许可证原样提供，无担保；部署和升级前请独立测试与备份。
