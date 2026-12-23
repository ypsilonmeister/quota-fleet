# docs/12 API トークンの権限分離 設計

状態: 設計（2026-11-24、メンテナ承認）。実装は本書を正とする。

## 1. 目的

現行の API 認証は単一の bearer トークン（`api.token`）で、保持者は全操作ができる。MCP 経由で他の AI にも fleet を使わせるにあたり、相手ごとに必要最小限の権限だけを渡せるようにする。skill（使い方の作法）は正しい利用を促す層であり、安全の担保は本書のサーバー側の権限分離が担う。

## 2. 設計

### 2-1. 設定形式

```yaml
api:
  token: "<従来の単一トークン>"   # 後方互換。従来の5スコープを持つ name=legacy として扱う
  tokens:
    - name: coordinator           # 監査用の識別名。ジョブや操作の記録に残る
      token: "<値>"
      scopes: [read, register, operate, worker, agents]
    - name: watch
      token: "<値>"
      scopes: [read]
    - name: mcp-register
      token: "<値>"
      scopes: [read, register]
```

新規の `quota-fleet init` は `coordinator`（従来の5スコープ）と `watch`（read のみ）を生成する。トークン値は設定ファイルにのみ書き込む。

- `api.tokens` が空なら従来どおり `api.token` のみで動く（既存の本番・自動化は無変更で継続）。
- トークン値の比較は従来どおり constant-time で行う。値そのものはログ・応答に出さない。
- 名前の重複、スコープ名の typo は起動時にエラーにする（黙って読み飛ばさない）。

### 2-2. スコープとエンドポイントの対応

| スコープ | 対象 |
|---|---|
| read | すべての GET（/jobs、/jobs/{id}、/jobs/{id}/explain、/gate/held/{held_id}/explain、/status、/meta、/deliveries、/gate/held、/gate/decisions、/agents、/agents/events） |
| register | POST /jobs |
| operate | POST /jobs/{id}/cancel、/requeue、/reset、/deliver、PATCH /jobs/{id}/agent、PATCH /gate/held/{id}/agent、POST /gate/held/{id}/release、DELETE /gate/held/{id}、DELETE /gate/cooldowns/{pool}、POST /agents/check、POST /decision/review-verdict（[docs/18](18-review-gate.md)）、POST・GET /secret-allowances、DELETE /secret-allowances/{fingerprint}（[docs/28](28-secret-scan.md)。このスコープのトークンはエージェントに渡さない） |
| worker | POST /jobs/{id}/claim、/complete、/fail、/cancel-claimed、/reject-invalid（実行系の内部用。MCP には公開しない） |
| register + operate | `priority: urgent` の登録（[docs/29](29-project-scheduling.md)）。判定の記録の参照は read |
| agents | 将来のエージェント管理用に予約（当面は operate に含まれる /agents/check のみ） |
| publish | `POST /chains` の v2 登録・再送。専用の名前付きトークンに明示付与し、`register` と対象リポジトリへの publish App の導入も必要（[docs/22 §13](22-chain-runs.md#13-v2-の-publish)） |
| approve | `POST /chains/{id}/approval`。人が使うトークンにだけ付ける。`operate`・既定スコープに含まれず、エージェントやワーカーに渡さない（[docs/29](29-chain-approval.md)） |

- `supersede_key` 付きの登録（[docs/20](20-held-supersede.md)）は未開始の古い登録を取り消す。`operate` のないトークンが取り消せるのは、同じトークン名で登録したものだけ。
- `POST /decision/review-verdict` は匿名では使えない。トークン未設定の場合は `require_auth: false` でも 401（[docs/18](18-review-gate.md)）。
- 認証なし（トークン不一致・欠落）は従来どおり 401。認証は通ったがスコープ不足は 403 とし、不足したスコープ名だけを返す（トークンの情報は返さない）。
- UI（/ui/*）は従来どおり認証対象外の静的配信とし、UI からの API 呼び出しは利用者が持つトークンで行う。/meta の応答に、そのトークンのスコープ一覧を含め、UI ができない操作を無効化できるようにする。

### 2-3. 監査

- POST /jobs で作成されたジョブに `created_by`（トークンの name）を記録し、GET の応答に含める。既存ジョブは空でよい（移行時の埋め戻しはしない）。
- Gate の解放・キャンセル等、操作の記録に actor 欄がある箇所では同じ name を残す。欄が無い箇所は本対応の範囲外とする。

## 3. 移行手順（本番）

1. 実装とテストをマージし、デプロイする（この時点では `api.tokens` 未設定で従来動作）。
2. 本番 fleet.yaml に名前付きトークンを追加する: coordinator（従来の5スコープ、コーディネーター用）、watch（read、見守り cron 用）、mcp-register（read＋register、MCP の通常ジョブ用）。値はサーバー上で生成し、設定ファイル以外に残さない。
3. v2 チェーンを MCP で登録する接続には、専用の名前付きトークン（例 `chain-publisher`）に register＋publish を付け、[docs/22 §13](22-chain-runs.md#13-v2-の-publish) の設定を配備し、対象リポジトリに publish App を導入する。チェーン参照も行う接続には read を付ける。
4. 見守り cron とコーディネーターの利用を名前付きトークンへ切り替え、動作を確認する。
5. 従来の単一トークン（legacy）は移行完了まで残し、切り替え確認後にメンテナの判断で廃止する。

## 4. テスト要件

- スコープ×エンドポイントの表テスト（許可・403 の両方）。
- `api.tokens` 未設定時に従来の単一トークンで従来の操作ができる後方互換テスト。
- `created_by` がジョブに記録され、GET で返ること。
- 不正なスコープ名・名前重複で起動時エラーになること。
- /meta にスコープ一覧が含まれること。

## 5. MCP との関係

stdio では `QUOTA_FLEET_TOKEN`、Streamable HTTP では `Authorization: Bearer ${QUOTA_FLEET_TOKEN}` に接続ごとの資格情報を渡す。`quota-fleet mcp config` は環境変数を参照するスニペットを出力する。

- 状態の参照は read。
- 通常のジョブ登録は `mcp-register`（read＋register）。
- v2 チェーン登録は専用トークン（register＋publish）とリポジトリ許可を使う。登録が 403 の場合はトークン名、両スコープ、`chains.publish.enabled`、対象 repo への publish App の導入を確認する。503 は GitHub 側を確認できない状態なので、時間をおいて再試行する。
- 運用操作（キャンセル・解放・納品）は operate。チェーンは登録時と同じ名前のトークンでも取り消せる。
- worker スコープは実行系に配備する。
