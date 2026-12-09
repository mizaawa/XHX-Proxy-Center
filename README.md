# XHX-Proxy-Center

An independently maintained AI API gateway based on [Sub2API](https://github.com/Wei-Shaw/sub2api).

[Repository](https://github.com/mizaawa/XHX-Proxy-Center) · [Releases](https://github.com/mizaawa/XHX-Proxy-Center/releases) · [Issues](https://github.com/mizaawa/XHX-Proxy-Center/issues)

English | [中文](README_CN.md) | [日本語](README_JA.md)

## About

The initial import is upstream v0.2.28 at commit `aa5d53fe81509314f371d53e3b3aa6495ac88b00`, imported on 2026-12-08. This is the XHX-Proxy-Center development repository, not an official Sub2API distribution channel.

Inherited features include upstream account management, API keys, request routing, quota and concurrency controls, usage accounting, a Vue administration interface, and a Go backend with PostgreSQL and Redis.

The Go module, executable, internal paths, and Compose service retain the `sub2api` name for compatibility. Update sources are independent of those identifiers.

## Native Raccoon OAuth (unreleased)

The account manager includes **Raccoon / 商汤小浣熊**. Import the desktop `auth.json` or explicitly submit a first-party callback/code, not an API key. The adapter reuses account groups, proxies, concurrency controls, model mapping and scheduling.

Chat Completions, Responses and Anthropic Messages bridge to the native Chat endpoint, including supported inline attachments and tools. Legacy refresh uses the existing locks and compare-and-swap persistence. IAM access-only sessions require sign-in after expiry. Rate limits are not bypassed.

See [integration and validation notes](docs/raccoon-integration.md). This describes source capabilities, not a published release or a claim that all live tests passed.

## In-app updates

- Latest-version checks and rollback history use GitHub Releases from `mizaawa/XHX-Proxy-Center`.
- Initial update archive and `checksums.txt` URLs must belong to this repository's Release assets.
- Install and rollback commands use this repository's `deploy/install.sh`.
- Container images use `ghcr.io/mizaawa/xhx-proxy-center:<version>`.
- Update cache entries are repository-scoped. Legacy upstream cache is rejected; there is no automatic upstream fallback.

**A Git push does not publish an installable update.** Publish a Release with platform archives and a checksum file first. Container upgrades require a published GHCR image. If no accessible Release exists, the updater reports a warning, not a successful upgrade.

See [.github/workflows/release.yml](.github/workflows/release.yml). Keep `backend/cmd/server/VERSION` consistent with the `v<version>` tag and use the manual dry run before releasing. Rebuild source deployments; pull and recreate container deployments. Application rollback does not reverse database migrations.

## Get the code

```bash
git clone https://github.com/mizaawa/XHX-Proxy-Center.git
cd XHX-Proxy-Center
```

## Local development

No Google OAuth credentials are bundled. To enable Gemini Code Assist / Google One, set `GEMINI_CLI_OAUTH_CLIENT_ID` and `GEMINI_CLI_OAUTH_CLIENT_SECRET` with the registered `GEMINI_CLI_OAUTH_REDIRECT_URI`. Antigravity uses `ANTIGRAVITY_OAUTH_CLIENT_ID` and `ANTIGRAVITY_OAUTH_CLIENT_SECRET`. These are optional for API-key deployments; keep real values outside Git.

Use the versions in the repository: currently Go 1.27.4 in `backend/go.mod`, Node.js 24 and pnpm 9 in Docker/CI, PostgreSQL 18 and Redis 8 in the deployment template.

```bash
corepack enable
corepack prepare pnpm@9 --activate
pnpm --dir frontend install --frozen-lockfile
```

Start the backend with `go run ./cmd/server` from `backend/`. In another terminal, run `pnpm --dir frontend dev` from the repository root. Default ports are 8080 for the backend and 3000 for Vite; `VITE_DEV_PROXY_TARGET` changes the development proxy target.

Prepare PostgreSQL and Redis first. Use the first-run backend wizard to configure them and create an administrator. Do not pre-create `config.yaml` and inadvertently skip initialization. See [the configuration template](deploy/config.example.yaml).

## Build and deploy your own image

This does not require a published fork image:

```bash
docker build -t ghcr.io/mizaawa/xhx-proxy-center:latest .
```

Copy `deploy/.env.example` to `deploy/.env`. Set strong database/admin passwords, a fixed `JWT_SECRET`, and `TOTP_ENCRYPTION_KEY` when needed. Never use example credentials in production. Configure HTTPS and size the database/cache pools for your host.

```bash
cd deploy
docker compose -f docker-compose.local.yml up -d
docker compose -f docker-compose.local.yml ps
```

Open [http://localhost:8080](http://localhost:8080) and verify initialization and health. Once an image is published, run `docker compose -f docker-compose.local.yml pull sub2api`, then `docker compose -f docker-compose.local.yml up -d sub2api`. Back up data and configuration first, and pin an explicit image version in production.

## Checks and source build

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

Build the frontend before the embedded backend: Vite writes to `backend/internal/web/dist`. Some full tests require database/cache fixtures. These are running instructions, not a claim that a full build has already passed.

## Documentation

- [Chinese project guide](README_CN.md)
- [Deployment](deploy/README.md) and [configuration](deploy/config.example.yaml)
- [Development guide](DEV_GUIDE.md)
- [Backend](backend/), [frontend](frontend/), and [integration documentation](docs/)

## Attribution and license

Upstream: [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api). Thanks to its authors and contributors. Original notice: Copyright (c) 2026 Wesley Liddick.

Licensed under [GNU LGPL v3.0 or later](LICENSE). Preserve the license and attribution and meet its obligations when modifying or redistributing. This repository does not claim upstream sponsor relationships, endorsement, or commercial authorization.

Use only accounts and services you are authorized to access and follow applicable terms and laws. Never commit API keys, tokens, passwords, or real user data. The software is provided without warranty; test and back up deployments independently.
