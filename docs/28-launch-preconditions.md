# 起動直前の前提条件チェック（preconditions、Issue #117）

対象の PR が merge / close された、head が動いた、workdir が別のリポジトリだった、という
状態のままエージェントを起動しないための条件。serve が `BeginLaunch` の直前に評価する。
LLM は使わない。指定がないジョブの動作は変わらない。初期設定は無効。

| 評価結果 | ジョブ | CLI |
|---|---|---|
| 全条件が一致 | そのまま起動 | 起動する |
| 失効を確認 | `cancelled`（`stale_target` / `workdir_repo_mismatch`） | 起動しない |
| 観測できない | 同じ ID の `queued` に戻し、後退して再試行 | 起動しない |

観測できないことは、成功にも失効にも失敗にもしない。`attempts` は消費せず、workspace は解放する。

## 1. 設定と認可

```yaml
state_checks:
  enabled: true
  preconditions_enabled: false   # 既定は無効
```

- App、`repositories`、`register_tokens`、`evidence_tokens` は [state_checks](25-state-checks.md) と同じものを使う。権限は read のまま。
- 有効になるのは `enabled` と `preconditions_enabled` の両方が true のときだけ。`v2_enabled` とは独立。
- 登録は、無効なら 400、名前付きトークンがなければ 401、repo が未許可なら 403。`workdir_repo` だけでも同じ認可が要る。
- 評価のたびに有効化と許可を確認する。無効化や許可の削除後は `grant_revoked` で待機し、起動しない。

## 2. 宣言

`POST /jobs` と、チェーン定義の `steps.<name>.preconditions` に指定する。1〜4件で、すべて AND。
CLI と MCP の単体ジョブ登録にはない。

```yaml
preconditions:
  - kind: github_pr              # repo, pr, state が必須
    repo: owner/repo
    pr: 32
    state: OPEN
    head_branch: fix/issue-90    # 任意: head_branch, head_sha, is_draft
    head_sha: "<40桁の小文字16進>"
    head_sha_scope: every_launch # every_launch（既定）| first_launch
  - kind: github_branch          # repo, branch が必須。head_sha, not_head_sha は任意
    repo: owner/repo
    branch: fix/issue-90
  - kind: workdir_repo           # repo が必須
    repo: owner/repo
```

- `mergeable` は指定できない（GitHub が遅延計算するため）。
- `first_launch` は、CLI が起動した可能性のある attempt がまだない間だけ `head_sha` を照合する。
  自分で push する工程が再キューされても止まらないようにするための指定で、再起動までの外部 push は見逃し得る。

### チェーンの参照

参照は工程を作る時点でリテラルに解決する。

| 工程 | `pr` | `head_sha` |
|---|---|---|
| design 系、implement | リテラルのみ | リテラルのみ |
| review | `{from: implement.pr}` | `{from: head.latest}`（v2 かつ `state_target` あり） |
| fix | `{from: implement.pr}` | `{from: verdict.reviewed_commit}` |
| publish（v1） | `{from: implement.pr}` | `{from: verdict.reviewed_commit}` |
| publish（v2） | 指定不可 | 指定不可 |

v1 の `implement.pr` には `state_target` が必要。v2 の repo は `publish_repo` と一致させる。
解決に必要な値がなければ、run は `internal_inconsistency` で停止する。

## 3. 評価

worktree の準備と開始時の使用量測定の後、起動の直前に評価する。

- `workdir_repo` はワーカーで `git remote get-url origin` を実行する。github.com の https / ssh / scp 形式だけを解釈する。SSH 別名やローカルパスは観測不能。**改名前の URL を origin に残した workdir は不一致になる。** URL は保存もログ出力もしない。設定ミスの検出が目的で、悪意あるワーカーへの防御ではない。
- 不一致が head・branch・ref の欠落だけなら、5秒後に GitHub を読み直してから失効を確定する。
- 全体は30秒で打ち切る。合格の有効期間は60秒で、`BeginLaunch` が確認する。

| 観測不能の分類 | 理由コード | 次回 |
|---|---|---|
| 一時的 | `network_error`、`timeout`、`rate_limited`、`server_error`、`workdir_unreadable`、`pass_expired`、`check_interrupted` | 1、2、4、8、15分 |
| 恒久的 | `auth_failed`、`forbidden`、`repo_unconfirmed`、`repo_id_mismatch`、`response_invalid`、`grant_revoked`、`workdir_repo_unrecognized`、`workdir_repo_unconfirmed` | 15分 |

GitHub が指示した待ち時間が長ければ従う。回数の上限はない。App 全体の失敗（鍵、token 発行の 401、接続、
rate limit、5xx）では、他の GitHub 条件を持つ `queued` ジョブも1分（rate limit は指示時刻）待たせる。

### 外部ワーカー

`preconditions` を持つジョブは launcher だけが起動する。`POST /jobs/{id}/claim` は 200 で
`{"claimed":false,"reason":"precondition_requires_launcher"}` を返し、一括の claim はそのジョブを飛ばす。

## 4. 限界

合格は観測時点で一致していたことだけを示す。観測から CLI 開始までと、実行中の merge / close / push は
検出しない。完了時の `state_checks`、review の verdict の照合、publish の事前・事後照合が残りを扱う。

## 5. 見え方と通知

- `GET /jobs/{id}` とチェーン工程に `precondition`（状態、コード、理由、次回時刻、条件ごとの結果）が出る。期待値と観測値は `evidence_tokens` のトークンだけが `precondition_evidence` で読める。
- `job explain` は待機中を `precondition_waiting` で示す。分類 `github_backoff` は、他のジョブの App 障害で延ばされたもの。
- 通知は `precondition_stale`（チェーン外の失効）と `precondition_blocked`（恒久的な理由は直ちに、一時的な理由は1時間後）。`event_id` で重複を除ける。
- 失効で停止した run の `stop_reason` は `stale_target` / `workdir_repo_mismatch`、`outcome` は `cancelled`。`chain resume` できる。
- 失効した単体ジョブを `requeue` すると再評価する。

## 6. 導入とロールバック

1. 新しい版を `preconditions_enabled: false` で動かし、既存ジョブに変化がないことを見る。
2. 検証用 repo と実際の App で有効にし、merge / close / push 済みの PR、権限の削除と復旧、GitHub への接続遮断、一致する v2 チェーンの完走、Linux と Windows の `workdir_repo` を確認する。
3. 新しいチェーンから `register_chain_v2.py --state-checks --preconditions` を使う。

**古い版は `job_preconditions` を読まず、宣言付きジョブをそのまま起動する。** 版を戻す前に、宣言付きの
`queued` / `claimed` / 保持中のジョブと running の run を完了または取り消す。設定で無効に戻すだけなら、
残ったジョブは `grant_revoked` で待機する。
