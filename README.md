# liria24/bots

`liria`・`vrc-items`・`tts` の 3 つの Discord Bot と共有 HTTP サーバーを、単一の Go バイナリ（＋SQLite）で稼働させるモノレポです。

## 含まれる Bot

| Bot | 用途 | 主なコマンド |
| --- | --- | --- |
| **liria** | 外部サービスからの通知配信・権限同期（非公開） | `/route`, `/status`, `/test`, `/whoami`, `/profile`, `/help` |
| **vrc-items** | VRChat 新着アイテム（BOOTH）のリアルタイム監視・通知（公開） | `/setup`, `/status`, `/mode`, `/check`, `/unregister`, `/blocklist`, `/profile`, `/help` |
| **tts** | Open JTalk・Chibi-TTS・VOICEVOX 対応 VC 読み上げ（非公開） | `/join`, `/leave`, `/skip`, `/voice`, `/dict`, `/settings`, `/telemetry`, `/profile`, `/help` |

※ すべてのスラッシュコマンドはサーバー専用です。設計規約は [AGENTS.md](./AGENTS.md) を参照してください。

## 共有 HTTP エンドポイント

| メソッド / パス | 用途 |
| --- | --- |
| `GET /health` | 死活監視・各モジュールの稼働状態確認 |
| `GET /install/vrc-items` | `vrc-items` の Discord 招待（OAuth2）開始 |
| `GET /oauth/vrc-items/callback` | `vrc-items` の OAuth2 コールバック |
| `POST /v1/notify` | 外部サービスからの通知登録（OIDC 認証・`202 Accepted`） |
| `PUT /v1/service/admins` | サービス管理者スナップショット同期（OIDC 認証） |
| `GET /v1/telemetry` | TTS テレメトリ取得（Bearer / OIDC 認証） |

## ローカル開発・テスト

- Go 1.27.5 以上（CGO 無効環境でも単体テスト・ビルドが可能。`libdave` / `libopus` / `ojt-worker` / `voicevox-go` を含む CGO ビルドは `Dockerfile` および CI で検証します）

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

- 共通: `PORT`（既定 `:8080`）, `DATA_DIR`（既定 `./data`）, `PUBLIC_BASE_URL`, `LOG_LEVEL`, `OWNER_GUILD_ID`
- 認証・外部連携: `OIDC_AUDIENCE`, `OIDC_SERVICES_JSON` / `OIDC_SERVICES_FILE`, `TELEMETRY_BEARER_TOKEN`, `OAUTH_STATE_SECRET`
- Discord Bot: `LIRIA_DISCORD_TOKEN`, `LIRIA_OWNER_USER_IDS`, `VRCITEMS_DISCORD_TOKEN`, `VRCITEMS_CLIENT_ID`, `VRCITEMS_CLIENT_SECRET`, `TTS_DISCORD_TOKEN`
- 運用設定: `VRCITEMS_MODE`（`active` / `dry-run` / `disabled`）, `VRCITEMS_USE_SHARD_MANAGER`, `VRCITEMS_SHARDS`, `VRCITEMS_BLOCKED_SHOPS`, `VRCITEMS_BLOCKED_ITEMS`
- TTS: `VOICEVOX_VVM_TIER`（`commercial` / `full`）, `VOICEVOX_MAX_RSS_MB`, `VOICEVOX_THREADS`（既定 `1`）, `VOICEVOX_MAX_CONCURRENCY`（既定 `2`）, `TTS_SINGLE_ENGINE_MODE`

## デプロイ構成

- コンテナビルド: [Dockerfile](./Dockerfile)
- Railway IaC: [.railway/railway.ts](./.railway/railway.ts)（単一サービス `bots` + 永続ボリューム `/data`）
- CI: [.github/workflows/ci.yml](./.github/workflows/ci.yml)（`go-test` / `docker-cgo` / `railway-iac`）

## ライセンス・クレジット

サードパーティ製ライブラリ・音声モデル・辞書のライセンス表記は [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md) を参照してください。
