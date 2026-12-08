# XHX-Proxy-Center

[Sub2API](https://github.com/Wei-Shaw/sub2api) を基にした、独立管理の AI API ゲートウェイです。

[リポジトリ](https://github.com/mizaawa/XHX-Proxy-Center) · [リリース](https://github.com/mizaawa/XHX-Proxy-Center/releases) · [Issues](https://github.com/mizaawa/XHX-Proxy-Center/issues)

[English](README.md) | [中文](README_CN.md) | 日本語

## このリポジトリについて

2026-12-08 に、上流 v0.2.28 のコミット `aa5d53fe81509314f371d53e3b3aa6495ac88b00` を取り込みました。Sub2API の公式配布先ではありません。API キー、アカウント、クォータ、利用統計、リクエスト転送などの機能を継承しています。

互換性のため Go module、実行ファイル名、Compose サービス名は `sub2api` のままです。

## サイト内更新

更新確認・過去バージョン・ロールバックは `mizaawa/XHX-Proxy-Center` の GitHub Releases を参照します。更新ファイルと `checksums.txt` は同じリポジトリから取得し、以前の上流キャッシュは再利用しません。

コンテナイメージは `ghcr.io/mizaawa/xhx-proxy-center:<version>` です。Git push だけではリリースやイメージは公開されません。未公開またはアクセスできない場合は更新警告となり、上流へ自動的に切り替わりません。公開手順は [release.yml](.github/workflows/release.yml) を確認してください。

## 開発とデプロイ

Google OAuth の認証情報は同梱しません。Gemini CLI・Antigravity を利用する場合だけ、対応するクライアント ID とシークレットを実行環境で設定してください。Gemini CLI のコールバックは登録済みの URI と一致させます。詳細は [デプロイ説明](deploy/README.md) を参照してください。

```bash
git clone https://github.com/mizaawa/XHX-Proxy-Center.git
cd XHX-Proxy-Center
corepack enable
corepack prepare pnpm@9 --activate
pnpm --dir frontend install --frozen-lockfile
```

現在の構成は Go 1.27.4、Node.js 24、pnpm 9、PostgreSQL 18、Redis 8 です。バックエンドは `backend/` で `go run ./cmd/server`、フロントエンドはルートで `pnpm --dir frontend dev` を実行します。既定ポートは 8080 と 3000 です。初回セットアップでデータベース・Redis・管理者を設定してください。

独自イメージを公開前に試す場合：

```bash
docker build -t ghcr.io/mizaawa/xhx-proxy-center:latest .
```

`deploy/.env.example` を `deploy/.env` にコピーし、強いパスワードと固定の `JWT_SECRET` を設定してから、`deploy/` で `docker compose -f docker-compose.local.yml up -d` を実行します。公開運用には HTTPS、バックアップ、バージョン固定を推奨します。

詳細な構築・テスト手順は [English](README.md) または [中文](README_CN.md)、[デプロイ説明](deploy/README.md)、[設定例](deploy/config.example.yaml) を参照してください。コンテナ更新ではイメージを取得して再作成します。アプリのロールバックはデータベース移行を元に戻す操作ではありません。

## 出典とライセンス

上流：[Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api)。著作者・貢献者に感謝します。元の著作権表示：Copyright (c) 2026 Wesley Liddick。

[GNU LGPL v3.0 以降](LICENSE) に従い、ライセンスと出典を保持してください。上流スポンサーとの関係や公式承認を主張するものではありません。アクセス権のあるアカウントのみ利用し、利用規約と法令を遵守してください。秘密情報をコミットせず、運用前にテストとバックアップを行ってください。
