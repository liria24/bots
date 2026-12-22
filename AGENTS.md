# AGENTS.md

このリポジトリ（`github.com/liria24/bots`）で開発・修正を行う全エージェント・開発者向けの規約です。

## スラッシュコマンド設計規約（全 Bot 共通・厳守）

- **Bot 名プレフィックスのトップレベルコマンド禁止**
  - `/tts <cmd>`・`/liria <cmd>`・`/vrc-items <cmd>` のように、Bot 名をトップレベルコマンドにして機能をぶら下げる形式を禁止します。
  - 各機能は必ずトップレベル `/<command>` として定義してください（例: `/join`, `/voice`, `/dict`, `/settings`, `/route`, `/blocklist`）。
  - サブコマンドは機能内の CRUD・操作グループ（例: `/voice set|reset|show`, `/dict add|remove|list`, `/route add|remove|list`, `/blocklist add|remove|list`）に限定します。
- **`/help` の単一化**
  - `/help` は常にトップレベルの単一コマンドとして提供し、サブコマンド等に重複配置しません。
- **変更時の同期更新**
  - コマンド名・階層・オプション名を変更した場合は、必ず以下を同時に更新してください。
    1. `onAutocomplete` のコマンド名判定・プロバイダ解決
    2. `/help` 表示テキスト・コマンド説明文・応答メッセージ内のコマンド参照（例: `/dict list`）
    3. 各 Bot のユニットテスト（Bot 名トップレベルコマンドが存在しないことの検証を含む）

## サーバー専用コマンド規約

- 全 Bot（`tts` / `liria` / `vrc-items`）のスラッシュコマンド定義は必ず `guildguard.EnforceGuildOnlyCommands(cmds)` でラップしてください。
- 全 Bot の全インタラクションハンドラ（Slash Command / Autocomplete / Component / Modal Submit）の先頭で必ず `guildguard.RequireGuild(e.GuildID())` を検証してください（DM / グループ DM での実行拒否のみを行い、サーバー ID の許可リストや自動退出ガードは設けません）。
  - **限定例外**: `vrc-items` のコンポーネントハンドラに限り、Bot 導入直後の DM 初期設定カード（`vrcitems:dm_*` かつ 1対1 DM `ChannelTypeDM`）のみ許可します。対象サーバーに対する「サーバー管理」／「管理者」権限またはオーナーであることを毎回 Discord REST API で検証してください。

## UX・文言・Components V2 規約

- **ユーザー向け文言**
  - エンドユーザー視点の自然な日本語で記述してください。
  - 内部実装名・運用コスト・権限識別子・生のエラー文字列をそのまま露出させないでください（例: `$0`, `voicevox-go`, `RE2`, `ManageGuild`, `dict: ...`, Go の `error` の `%v`, `true`/`false` など）。
  - 内部エラーの詳細は `slog` へ出力し、ユーザーへは落ち着いた案内（再試行等）を返してください。
- **Components V2（`IS_COMPONENTS_V2`）の制約**
  - `MessageFlagIsComponentsV2` を設定したメッセージでは `Content` および `Embeds` を併用できません（テキストは必ず `TextDisplayComponent` に入れてください）。
  - 1 メッセージあたりのコンポーネント総数は **最大 40** です（`CollapsibleItem` 自体はカウントされませんが、その子コンポーネントと `OverflowMenu` 配下の `MenuActionItem` はカウントされます）。
  - `CollapsibleItem` の `label` および `description` はプレーンテキスト（Markdown 非対応、各最大 100 文字）です。
  - `OverflowMenu` は全グループ合計で **最大 8 個** の `MenuActionItem` に収めてください。
  - `Section` は必ず `Accessory` を持つ必要があります。アバター URL が空の場合は `Section` ではなく `TextDisplay` を直接配置してください。
- **Modal（V2）の制約**
  - 1 モーダルあたりのトップレベル `Label` は **最大 5 個** です。
  - `ModalCreate.Title` および `LabelComponent.Label` は **最大 45 文字**（補足や範囲説明は `LabelComponent.WithDescription(...)` 最大 100 文字へ配置）です。
  - ボタンや `OverflowMenu` から `e.Modal(...)` を開くハンドラでは、`DeferUpdateMessage` / `DeferCreateMessage` を先に呼ばないでください（モーダルが開かなくなります）。

## 言語規約

- TypeScript（`.railway/railway.ts` 等）では `any` を絶対に使用しないでください。
