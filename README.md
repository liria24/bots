# liria24/bots

`liria`・`vrc-items` の 2 つの Discord Bot と共有 HTTP サーバーを、単一の Pure Go バイナリ（＋SQLite）で稼働させるモノレポです。

※ VC 読み上げ Bot は独立リポジトリ [voicett](https://github.com/liria24/voicett) へ分離されました。

## 含まれる Bot

| Bot | 用途 | 主なコマンド |
| --- | --- | --- |
| **liria** | 外部サービスからの通知配信・権限同期（非公開） | `/route`, `/status`, `/test`, `/whoami`, `/profile`, `/help` |
| **vrc-items** | VRChat 新着アイテム（BOOTH）のリアルタイム監視・通知（公開） | `/setup`, `/status`, `/mode`, `/check`, `/unregister`, `/blocklist`, `/profile`, `/help` |

※ すべてのスラッシュコマンドはサーバー専用です。設計規約は [AGENTS.md](./AGENTS.md) を参照してください。

## 共有 HTTP エンドポイント

| メソッド / パス | 用途 |
| --- | --- |
| `GET /health` | 死活監視・各モジュールの稼働状態確認 |
| `GET /install/vrc-items` | `vrc-items` の Discord 招待（OAuth2）開始 |
| `GET /oauth/vrc-items/callback` | `vrc-items` の OAuth2 コールバック |
| `POST /v1/notify` | 外部サービスからの通知登録（OIDC 認証・`202 Accepted`） |
| `PUT /v1/service/admins` | サービス管理者スナップショット同期（OIDC 認証） |

## ローカル開発・テスト

- Go 1.27.5 以上（完全 Pure Go / `CGO_ENABLED=0`）

```bash
# フォーマット確認
gofmt -l .

# 静的解析・テスト
go vet ./...
go test ./...

# ビルド
go build ./cmd/bots
```

## 主な環境変数

- 共通: `PORT`（既定 `8080`）, `DATA_DIR`（既定 `./data`）, `PUBLIC_BASE_URL`, `LOG_LEVEL`
- 認証・外部連携: `OIDC_AUDIENCE`, `OIDC_SERVICES_JSON` / `OIDC_SERVICES_FILE`, `OAUTH_STATE_SECRET`
- Discord Bot: `LIRIA_DISCORD_TOKEN`, `LIRIA_OWNER_USER_IDS`, `VRCITEMS_DISCORD_TOKEN`, `VRCITEMS_CLIENT_ID`, `VRCITEMS_CLIENT_SECRET`
- 運用設定: `VRCITEMS_MODE`（`active` / `dry-run` / `disabled`）, `VRCITEMS_USE_SHARD_MANAGER`, `VRCITEMS_SHARDS`, `VRCITEMS_BLOCKED_SHOPS`, `VRCITEMS_BLOCKED_ITEMS`

## デプロイ構成

- コンテナビルド: [Dockerfile](./Dockerfile)（Pure Go マルチステージ・Alpine ベース）
- Railway IaC: [.railway/railway.ts](./.railway/railway.ts)（単一サービス `bots` + 永続ボリューム `/data`）
- CI: [.github/workflows/ci.yml](./.github/workflows/ci.yml)（`go-test` / `docker-build` / `railway-iac`）
