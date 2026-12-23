# docs/13 — MCP の Streamable HTTP 提供（他 AI からの利用）

- 状態: 設計（2026-11-25 メンテナ承認、後者案＝HTTP 提供で進める）
- 前提: docs/07 §2（MCP、stdio 版は Phase UI-2 で実装・通し確認済み）、docs/12（API トークン権限分離）

## 1. 目的

現行の MCP は `quota-fleet mcp` サブコマンド（stdio）として手元で起動する形のため、利用できるのはバイナリとトークンを配布した環境に限られる。他の AI（各ホストの agy／Claude Code／Codex）が、バイナリ配布なしに quota-fleet を操作できるよう、fleet サーバー自身が Streamable HTTP の MCP エンドポイントを提供する。

非目的: インターネットへの公開（tailnet 内利用に限る）、実行系ツール（claim／complete／fail 等）の公開、stdio 版の廃止。

## 2. 方式

- エンドポイント: 既存 serve と同一ポートに `POST /mcp`（および同ハンドラが要求する GET／DELETE）を追加する。トランスポートは MCP Streamable HTTP（公式 Go SDK `github.com/modelcontextprotocol/go-sdk` の `NewStreamableHTTPHandler` を使う。stdio 版と SDK・ツール実装を共有する）。
- ハンドラはリクエストごとにサーバーを構築する形（SDK の getServer 関数形式）とし、**リクエストの Bearer トークンで API クライアントを束ねる**。ツール実行は従来どおり HTTP API 経由とし、スコープ強制（docs/12）と `created_by` の記録は API 側の既存経路をそのまま通す。トークンを束ね損ねて全員が同一 identity になる構成（単一トークンの固定束ね）は禁止する。
- 認証なしリクエストは 401。スコープ不足は従来の API の 403 をツールエラーとして返す（stdio 版と同じ見え方）。
- セッションはステートレスを基本とする（SDK がステートレスを許す範囲）。セッションを使う場合も、トークンの束ねはリクエスト単位で検証し直すこと。

## 3. セキュリティ

- 公開範囲は serve の待ち受け範囲そのまま（本番は tailnet IP）。funnel 等での外部公開はしない。
- MCP 仕様の DNS リバインディング対策として、Origin ヘッダの検証を SDK の既定／推奨設定で行う（localhost と tailnet ホスト名を許可する範囲に留める）。SDK v1.8.0 の既定はループバック着信時の Host 検査のみのため、`/mcp` 側で Origin を検査する。Origin なしは通し、Origin 付きはホストがループバックか `api.mcp_allowed_origin_hosts` にある場合だけ通す（それ以外は 403）。
- `/mcp` は常に Bearer トークン必須。トークン未設定の場合は `require_auth: false` でも 401（JSON API の従来動作は変えない）。
- ログにトークン値を出さない。呼び出し元 identity はトークンの `name` を監査に残す（API 側の既存記録で足りる場合は追加実装しない）。

## 4. 設定

- `fleet.yaml` に `api.mcp_http`（bool、既定 false）を追加し、有効化は明示設定のみ。無効時は `/mcp` を登録しない（404）。
- `api.mcp_allowed_origin_hosts`（文字列の配列、既定は空）に、Origin を許可する tailnet ホスト名を書く（スキーム・ポート・ワイルドカードは不可）。
- `quota-fleet mcp config` に HTTP 形式の接続スニペット出力を追加する（URL と `Authorization: Bearer ${QUOTA_FLEET_TOKEN}`）。通常のジョブ登録には `mcp-register`、v2 チェーン登録には [docs/22 §13](22-chain-runs.md#13-v2-の-publish) の専用トークンを使う。read を付けた接続でチェーンを参照できる。登録が 403 の場合はトークン名、register・publish、`chains.publish.enabled`、対象 repo への publish App の導入を確認する。503 は GitHub 側を確認できない状態なので、時間をおいて再試行する。stdio の接続では同じ資格情報を `QUOTA_FLEET_TOKEN` に設定する。

## 5. ツール面

- stdio 版と同じ 19 ツールを使える。読み取り専用のメタデータ取得 `get_meta`（`GET /meta/readonly`、`read` スコープのみ、`readOnlyHint: true`）およびチェーン用の `create_chain`、`get_chain`、`list_chains`、`cancel_chain`、`decide_chain_approval` を含む。ツール一覧は [docs/07 §2-2](07-ui-and-mcp.md#2-2-ツール) を参照。
- **ChatGPT 側のツール定義再同期（更新）手順**: サーバー側でツールを追加・更新した後は、既存の ChatGPT MCP コネクタ／アプリにキャッシュされたツール一覧が古いままになる場合がある。ChatGPT の設定（アプリ／コネクタ管理画面）から対象の quota-fleet コネクタを開き、ツール一覧の「更新 / Refresh（再同期）」を実行（または一度接続を再読み込み）して `explain_job` を含む 19 ツールが認識されることを確認する。
- **`get_meta` / `GET /meta/readonly` の仕様上の注意**:
  - 現行の `/meta`・`/meta/readonly` には各プールの `reserve` / `floor` しきい値は未収録であり、将来の別件で扱う。
  - `GET /meta/readonly` は `GET /meta` と同一のメタデータ生成処理を共有するが、DB へのクールダウン回復永続化を行わない。そのため、回復を観測した後に別経路（既存 `GET /meta`・`GET /status`・ワーカー等）で回復が永続化される前にスナップショットが stale または欠損へ変化した場合、期限内のクールダウンが再表示され得る。また `GET /meta/readonly` 自身の取得失敗時は内部エラー詳細を含めない固定文言の HTTP 500 を返す。
  - stdio 経由の `QUOTA_FLEET_API_URL` について、起動時に拒否される不正 URL（パース不能・`http`/`https` 以外のスキーム・空ホスト）は URL や生の解析エラーを含まない固定起動エラーを `stderr` へ出力して終了する。起動を通過するクエリ・フラグメント付きの曖昧な URL は `get_meta` が送信前に固定文言ツールエラーで拒否する（リバースプロキシ等のパス接頭辞は `<prefix>/meta/readonly` として維持する）。
  - `/meta/readonly` 未対応の旧 API サーバーからの 404 や 3xx リダイレクト応答を受けた場合、`get_meta` は `GET /meta` へのフォールバックやリダイレクト追従を一切行わず固定文言エラーを返し、DB 書き込みを発生させない。

## 6. テストと受け入れ

- ハンドラのテスト: initialize／tools/list が通ること、無認証が 401、read 専用トークン（watch 相当）で create_job がスコープ不足として失敗すること、register 可能なトークンでは作成したジョブの `created_by` がそのトークンの name になること。
- 既存テスト（stdio 版・API）がすべて従来どおり通ること。
- 実地確認（マージ後のデプロイ時にコーディネーターが行う）: 本番で `api.mcp_http: true` を有効化し、別ホストのクライアントから initialize と list_jobs が通ること。

## 7. 段階

1. 本設計の実装（エンドポイント、設定、config スニペット、テスト）。
2. マージ後にデプロイし、本番で有効化して実地確認する（デプロイは従来の deploy-local ジョブ）。
3. 各ホストのエージェントへの接続設定は、有効化の確認後にホストごとに進める（本設計の範囲外）。
