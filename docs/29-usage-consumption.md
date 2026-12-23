# ジョブ単位の利用枠消費量（#108）

`usage_plugin` を設定したプールでは、ジョブの開始直前と終了直後の残量を `jobs.usage_start` / `usage_end` に記録する。`usage_delta` はこの2値から読み出し時に計算する。保存はしない。値は表示専用で、Gate・Selector・admission は使わない。

## 計測不能になる場合

窓（週次・短期）ごとに判定する。

| 場合 | 表示 |
|---|---|
| 前後の残量が同じ | `weekly_unchanged` / `short_unchanged: true`。互換のため `*_used_pct` の `0` は残る。UI は「計測不能（変化なし）」 |
| 間でリセット時刻が変わった | `*_skip_reason: reset_crossed`。リセット前後の消費は推計しない |
| 片方の測定がない・アカウントが違う等 | `usage_delta.reason` または `*_skip_reason` |

## 重複区間

同じプールの別ジョブの区間が、両端を含めて重なれば「重複区間あり」とする。相手の成否とアカウントは問わない。

- 自分の区間: `claimed_at` と開始測定の早い方から、`completed_at`（なければ終了測定）と終了測定の遅い方まで。
- 相手の区間: `jobs` に残る区間と、`usage_intervals` 表の区間の和集合。後者は requeue・reset・チェーン取消で `jobs` から消える試行を残す。
- `done` の相手の終端は `completed_at` と終了測定の遅い方。納品で進む `updated_at` は使わない。`completed_at` のない `done` ジョブと `failed` / `cancelled` のジョブは `updated_at` も見るので、終端が遅めに出ることがある。

`GET /jobs/{id}` の `usage_delta.overlap`（`job_ids` は最大20件、総数は `job_count`）と `quota-fleet job get` の `usage_overlap:` 行で見る。一覧の応答には付かない。省略は「未判定」。

### 検出できないもの

- fleet の外（対話セッションなど）の消費。`overlapped: false` は単独消費の保証ではない。
- 未測定の試行が再投入された場合。
- この機能の適用前に始まり、適用後の再投入で `jobs` から消えた試行。旧バイナリへ戻している間の再投入も同じ。

前提条件の不一致で起動前に取り消したジョブも、`jobs` に `claimed_at` が残れば重複に数える（過剰側）。

## 集計: `GET /usage/consumption`

スコープは `read`。UI は `/ui/usage`。`limit` は走査する直近の `done` ジョブ数（既定 200、1〜1000）。工程（`chain_steps.step`、チェーン外は `""`）・エージェント・モデル・プール・effort ごとに、窓別の中央値・最小・最大を返す。

除外は1ジョブにつき1つの理由で数える。

1. `retried`: `attempts != 1`、再投入の記録がある、または区間が2つ以上。最後の試行の値しか残らず過小になる。前提条件の待機で起動前に待っただけのジョブも入る。
2. `not_comparable`: `usage_delta.reason` がある。
3. `overlapped`: 重複区間がある。

除外されなかったジョブは、窓ごとに `sample_count`・`unchanged_count`・`skipped` のどれか1つに入る。標本が3件未満なら `status: "unmeasurable"`（`insufficient_samples`、0件は `no_comparable_samples`）。

### 読み方

- 残量%の分母はプールごとに違う。比率は返さない。「レビューは実装の何割か」は同じプールの行を見比べる。
- 変化なしの窓は統計に含めないので、消費の小さいジョブが抜けて高めに出る。`unchanged_count` が多いグループほど偏りが大きい。
