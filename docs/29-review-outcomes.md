# レビュー判定の答え合わせ（Issue #111）

v2 チェーンがレビューした PR の結末を `serve` が GitHub から読み、レビュー判定と突き合わせる。人間の差し戻しは直接観測できないので、**PR の結末とレビュー後のコミットから推定した代理指標**である。レビュー判定、チェーンの分岐、Decision 1 の閾値は変えない。

## 1. 設定

```yaml
chains:
  publish:                    # 読み取りにこの App を使う。publish.enabled は false でもよい
    app_id: 123
    installation_id: 456
    private_key_file: /etc/quota-fleet/app.pem
  outcomes:
    enabled: true             # 既定 false
    check_interval: 1h        # 既定 1h、最小 10m
```

GitHub には `pull_requests` / `contents` / `metadata` の read だけを要求し、書き込まない。無効のときは GitHub を読まないが、保存済みの結果は表示できる。止めるには `enabled: false` にして再起動する。

| PR の状態 | 次の確認 |
|---|---|
| open | `check_interval` 後。最後の判定から 30 日を過ぎたら 1 日後 |
| closed | 1 日後（再オープンの検出）。クローズから 30 日で終了 |
| merged | なし |
| 読み取り失敗 | 1 時間から倍々、上限 24 時間。状態は前回のまま |

確認は 1 分ごとの巡回で行い、1 回の巡回で最大 20 PR を順に読む。

## 2. 判定の突き合わせ

対象は、取り込めたレビュー工程の判定のうち PR 番号を持つもの。決着（マージ、なければクローズ）より後の判定を除いてから、同じ PR・同じ `reviewed_commit` では最新だけを評価する。

レビュー後の変更（`change_after`）:

| 値 | 条件 |
|---|---|
| `none` | レビューしたコミットより後のコミットがない |
| `sync_only` | 後のコミットがすべて base の取り込みマージ |
| `changed` | それ以外のコミットがある |
| `unknown` | レビューしたコミットが PR にない（rebase・force push）、または 100 件超 |

分類:

| 判定 | PR の結末 | 分類 | 一致率 |
|---|---|---|---|
| ok_to_merge | merged、`none` / `sync_only` | `agree_ok` | 一致 |
| ok_to_merge | merged、`changed` | `ok_then_changed` | 不一致 |
| ok_to_merge | closed | `ok_then_closed` | 不一致 |
| changes_needed | merged、`none` / `sync_only` | `overruled` | 不一致 |
| changes_needed | closed | `agree_rejected` | 一致 |
| changes_needed | merged、`changed` | `fix_followed` | 対象外 |
| どちらか | merged、`unknown` | `undetermined` | 対象外 |

「差し戻しの推定件数」は `ok_then_changed` + `ok_then_closed`。作者が自発的に追加したコミットも含まれる。評価対象が 15 件未満の率は「参考値」と表示する。

集計軸は、レビュアー（`agent` × モデル系統）、実装とレビューの系統の組（`same` / `cross` / `unknown`。#61）、Decision 1（判定器のモデル別、その中でレビュアー別）。

### Decision 1

`decision_log.review_job_id` が評価対象のレビュージョブを指す記録を使う。決着以前の記録のうち、ジョブと判定器のモデルごとに最新の 1 件を採る。決着後の記録しかないレビューは件数だけを出す。

正解（`passed` / `not_passed` / `excluded`）は、チェーンの判定と PR の結末だけで決める。Decision 1 の答えは使わない。closed は `not_passed`、変更なしのマージは `passed`、追加変更後のマージはチェーンが ok_to_merge なら `not_passed`、changes_needed なら `excluded`。スコア帯は 0.1 刻み（下端を含み、最後の帯だけ 1.0 を含む）。

## 3. 参照

- `GET /review-outcomes?from=&to=`（read）。RFC 3339。`decided_at` で絞り、`from` を含み `to` を含まない。省略時は直近 90 日。`mismatches` は新しい順に最大 100 件、`unsettled` は期間に関係ない現在の PR 数。
- `GET /chains/{id}` の `pr_outcome`（追跡している PR がなければ省略）。
- UI は `/ui/review-outcomes`。

## 4. 限界

- v1 チェーンと、チェーンを通さない PR は対象外。
- マージ後の revert は数えず、検出もしない。
- 追加コミットの作者や、クローズの理由は区別しない。GitHub の「Request changes」は使わない。
- `sync_only` のマージコミットに手作業の修正が混ざっていても検出しない。
- closed には、検証用や作り直しの PR のような品質と無関係のものも含まれる。手動の除外はない。
- マージは人間の判断とみなす。自動マージを使う repo では意味が変わる。
- 一致は判定の正しさを証明しない。人間がレビュー結果を見てマージしていれば、率は高めに出る。
- `review_job_id` のない Decision 1 の記録は集計に入らない。
- Decision 1 の帯は、fix に進んだレビューを `excluded` にするので、その場合の性能は読めない。
- 決着の前後は GitHub の時刻と `serve` の時刻で比べる。時計のずれより近い記録は取り違える可能性がある。
