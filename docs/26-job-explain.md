# Job Explain

Job Explain は、ジョブや Gate の保留項目について、現在の状態とその段階で適用される判定を返します。API を共通の判定元として、CLI と MCP から同じ診断を取得できます。

| 対象 | HTTP GET | CLI | MCP `explain_job` の引数 |
|---|---|---|---|
| ジョブ | `/jobs/{id}/explain` | `quota-fleet job explain <id>` | `job_id` |
| 保留項目 | `/gate/held/{held_id}/explain` | `quota-fleet job explain --held-id <held_id>` | `held_id` |

ジョブ ID は正の int64、保留 ID は `held-[0-9a-f]{16}` 形式です。MCP はどちらか一方の引数を指定します。API と MCP には `read` スコープを使います。CLI は既存の API 接続設定で接続し、`--json` で API と同じ形式を出力します。テキスト表示でも理由コード、観測時刻、判明している待機期限を確認できます。

## 現在の観測と履歴

- `schema_version` は `1`、`observed_at` は評価に使った UTC 時刻です。DB の読み取りは単一のスナップショットで行います。根拠の `observed_at` は元データの時刻で、記録がなければ `null` です。
- `target` は保存状態と診断段階を返します。親待ち、保留、キュー、claim 済み、終端を区別し、`chain` は対象と現在のステップ、run の状態、結果、判断状況を返します。release 済みの held にリンク先があれば、そのジョブの診断を `released_job` に含めます。
- `blockers` は現在の段階を止める条件です。enforce で判定材料の不足が停止条件になる場合もここに入ります。`unknowns` は判定を止めない欠損や確認不能な状態、`observations` は report-only の判定、後段の条件、開始済みの attempt などの所見です。workspace の競合は serve による起動に適用されます。
- 各理由は `stage`、`code`、`next_action` と型付きの `evidence` を持ちます。`not_before` は保存状態や判明している期限に基づく下限です。空の `blockers` は取得した範囲で停止条件が観測されなかったことを示します。
- `history.gate_decisions` はその対象の過去の判定を行 ID 降順で最大 20 件返し、続きがあれば `truncated` が `true` になります。保留解放エラーの件数と行更新時刻も履歴に属します。

診断は保存済み cooldown と `retry_after` を参照します。測定上の回復は所見に出ることがあり、通常処理が回復を永続化した後は診断結果が変わり得ます。診断自体は DB を更新せず、ホストのライブ probe や外部受入チェックも起動しません。出力には公開可能なラベルと型付きの根拠だけを含めます。

`preconditions` の次回評価を待つジョブは、`claim` 段階の blocker `precondition_waiting`
（`not_before`、回数、理由コード）になります。分類 `github_backoff`（回数 0）は、他のジョブの App 全体の
失敗で延期されたものです。失効したジョブは `stale_target` などを所見に出します（[docs/28](28-launch-preconditions.md)）。

`scheduling` を有効にすると、`project_capacity`（enforce は `blockers`、report-only は `observations`）と `priority_order`（`observations`。`classification` が実効優先度、`used` が前にいる件数）を返します（[docs/29](29-project-scheduling.md)）。

## 取得エラー

HTTP 400 は不正な ID、401 と 403 は認証・認可エラーです。対象不在は JSON の 404 と `explain_target_not_found`、必須の DB 読み取りに失敗すると固定の 500 を返します。CLI と MCP は非 JSON の 404 を `explain_unsupported` として扱い、リダイレクトを追いません。CLI は診断が取得できれば blocker や unknown がある場合も終了コード 0 です。
