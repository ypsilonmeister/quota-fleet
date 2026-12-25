# 28. チェーン登録時のモデル自動選択（Issue #211）

v2 チェーンの登録時に、定義で指定していない工程のモデルをサーバーが決める。判断はすべてコードで行い、LLM は使わない。決めた結果と理由は run に保存し、途中で選び直さない。Gate の判定、`definition_json`、`definition_hash` は変わらない。

## 1. 消費量の統計

runtime が起動時と `refresh_interval` ごとに、`done` のチェーン工程の `usage_start` / `usage_end` を集計して `usage_stats` を全行入れ替える。`mode: off` でも動く。失敗時は前回の行が残る。

- キー: `(pool, agent, model, effort, step_kind)`。モデルは `launched_model`、空なら `model`。2 回目以降のレビューは `review_r2` / `design_review_r2`。
- 窓またぎ、残量の増加、アカウント不一致のサンプルは使わない。直近 `window`、かつプールの最新アカウントに限る。
- 同じプールの他ジョブと実行区間が重なれば `mixed`。区間は最後の attempt の `usage_start` → `usage_end`（代替は `claimed_at` → `completed_at` → `updated_at`）。過去の attempt は `usage_intervals`（#108、[29](29-usage-consumption.md) の集計と共通）の区間を使い、記録がない古いものは起動時点だけを使う。
- 週次・短期それぞれに solo と all（solo + mixed）の n、中央値、最大値を持つ。最大値は表示だけに使う。

参照: `GET /usage/stats`（read）は保存した値。`quota-fleet usage stats [--json] [--db PATH]` は DB からその場で集計する（保存しない）。`--overlap=claimed-completed --until RFC3339` は 2026-12-22 の実測調査の判定方法を再現する突き合わせ用。

限界: fleet 外の利用（対話利用など）は検出できない。`usage_intervals` の記録がない過去の attempt が区間に食い込んで動いていた場合も検出できない。`GET /usage/consumption` は混入・再試行を除いた実測の報告、`GET /usage/stats` は登録時の選択に使う値で、除外の扱いが異なる。

## 2. 設定

```yaml
chains:
  model_selection:
    mode: off            # off | apply
    min_samples: 5
    window: 336h
    refresh_interval: 1h
    separate_implement_review: true
    steps:
      design:
        candidates:
          - {agent: claude, model: claude-opus-5-5, effort: medium}
          - {agent: codex, model: gpt-6.3-astra, effort: medium}
      design_review:
        candidates:
          - {agent: claude, model: claude-sonnet-5-5, effort: medium}
          - {agent: codex, model: gpt-6.3-astra, effort: medium}
          - {agent: agy, model: gemini-helium-high}
      design_fix: {follow: design, effort: low}
      implement:
        candidates:
          - {agent: claude, model: claude-sonnet-5-5, effort: medium}
          - {agent: codex, model: gpt-6.3-astra, effort: medium}
          - {agent: agy, model: gemini-4-neon-high, weights: [heavy]}
      review:
        candidates:
          - {agent: codex, model: gpt-6.3-astra, effort: medium}
          - {agent: agy, model: gemini-helium-high}
          - {agent: claude, model: claude-opus-5-5, effort: medium}
      fix: {follow: implement, effort: low}
```

`apply` では 6 工程すべての記載が必要。候補の並びは品質の優先順で、先頭が既定値。緊急度の閾値と許容幅は `quota.pace.urgent_pace` と `quota.pace.tie` を使う。表は `serve`、`config check`、`doctor` が検証する。上の表は初期案なので、`apply` にする前に確認すること。

## 3. 定義

- `apply` の v2 では、工程の `agent` / `model` を省略できる。`off` の新規登録では従来どおり `agent` が必須。v1 は変わらない。
- `weight`（v2 のジョブ工程のみ）: `light` / `standard` / `heavy`。`standard` は省略と同じ。
- `agent` と `model` を両方指定した工程は変えない。片方、`effort`、`pool` の指定は候補の絞り込みになる。候補が 1 つも残らなければ 400。
- `fix` / `design_fix` は元工程に追従する。指定と両立しなければ、元工程の候補表から選ぶ。候補表からも選べない場合、元工程は追従できる候補に絞る。`implement` と `review` には `follow` を使えない。

## 4. 選択

1. 指定、`weight`、ホストで起動できるか（agent、`--model` を渡せる起動テンプレート、実機で確認したモデル一覧）で絞る。
2. まだ残量に現れていない消費（待ち・実行中・保持のジョブ、計測後に終わったジョブ、実行中チェーンの残り工程、同じ登録で決めた工程）をプールごとに引く。レビューはすべて通ると仮定する。
3. `healthy` で、余力が推定コスト以上の候補を残す。短期残量 5% 以下のプールは外す（全滅なら戻す）。
4. 既定値の統計が不足なら既定値。そうでなければ統計不足の代替を外し、最大ペースが `urgent_pace` を超えるならその `1 - tie` 倍以上に絞って、並び順の先頭。
5. `separate_implement_review` では review を implement / fix と別系統にする。使える review がなければ implement を選び直す。両側とも明示指定なら同系統でも通す。自動の `fix` が review に残る唯一の系統を使う場合は、`fix` を別の系統から選び直す。

推定週次コストは、整数%のプールで比率（`short_weekly_ratio_percent`。スナップショット優先、次に設定）があれば短期中央値 × 比率、なければ週次中央値。solo が `min_samples` 未満なら all の値を上限寄り（`upper_bound`）として使う。

理由コード: `explicit`、`default`、`default_insufficient_stats`、`default_alternative_insufficient_stats`、`default_no_stats`、`default_usage_unavailable`、`default_all_blocked`、`pace_surplus`、`default_unavailable`、`next_healthy_insufficient_stats`、`family_separation`、`follow`、`follow_conflict`。プールの残量を理由に登録を拒否することはない。

## 5. 保存と提示

`chain_runs.selection_json` に保存し、`POST /chains`、`GET /chains/{id}` の `model_selection`、UI のチェーン詳細、ジョブの選択理由（`selection_mode: chain`）で示す。自動選択がないチェーンでは何も増えない。再送と resume は保存した選択をそのまま使う。

## 6. 導入とロールバック

1. `mode: off` で入れ、`GET /usage/stats` が更新されることを確認する。
2. 候補表を確認して `apply` にする。

`apply` で登録した run は `definition_json` の `agent` が空のことがある。旧バイナリに戻す前に、そうした run がすべて完了または取消されていることを確認する。`mode` を `off` に戻すだけなら、登録済みの run は保存した選択で進む。
