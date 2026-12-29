# 方針の再生(`quota-fleet simulate`)と入力の記録

Issue: #112

Gate / Selector / pace の方針を過去に記録された入力で再生し、本番へ影響を与えずに比較するための機能です。DB は読み取り専用（`mode=ro` + `PRAGMA query_only=1`、単一読み取りトランザクション）で開き、ライブのホスト・エージェント・HTTP サービスには一切アクセスしません。記録を始める前の期間は再生の対象になりません。

## 使い方 (`quota-fleet simulate`)

```bash
quota-fleet simulate \
  (--from RFC3339 | --last DURATION) [--to RFC3339] \
  [--config fleet.yaml] [--db path/to/fleet.db] \
  [--candidate-config path/to/candidate.yaml] \
  [--gate-mode off|dry-run|enforce] \
  [--selector-mode off|record|apply] \
  [--selector-table path/to/table.yaml|json] \
  [--usage-format legacy|v1] \
  [--stale-after 45m] [--gate-check-interval 1m] \
  [--pace-mode off|shadow|apply] [--pace-urgent 1.0] [--pace-tie 0.2] \
  [--reserve-percent pool=pct,...] \
  [--alt-pools primary=alt1,alt2] \
  [--project-budget-mode off|shadow|enforce] \
  [--ignore-cooldown] \
  [--baseline recorded|config] \
  [--missing-snapshot skip|carry-forward|error] \
  [--snapshot-format-mode recorded|policy|strict] \
  [--details] [--max-diffs N] [--json]
```

- `--last` は Go の duration（`24h`, `168h`）に加えて日数指定（`7d`, `30d`）を受け付けます。
- `--pace-mode apply` はシミュレーション専用です（`fleet.yaml` / `--candidate-config` 側のバリデーションは引き続き `off | shadow` のみ許可し、本番設定には影響しません）。
- `--alt-pools` は繰り返し指定可能です（`primary=` で代替プールを空に上書き、`*=a,b` でワイルドカード既定値を指定）。
- `--baseline`:
  - `recorded`（既定）: DB に記録された実績と比較します（手動解放 `gate_manual_release`・エージェント変更 `agent_changed`・保留キャンセル `cancelled_while_held` を注釈します）。
  - `config`: 未改変の `--config` と候補方針の両方をシミュレーションし、同一条件で比較します。

## 再生モデルと設計上の判断

### 1. 再生粒度（離散イベント駆動 + 定期 `gate_check_interval` スイープ）
- 登録・snapshot 変化・cooldown イベント・ジョブ完了は記録された厳密なタイムスタンプで離散イベントとして処理します。
- 保留中ジョブがある間は `quota.gate_check_interval`（既定 `1m`、`from + k * interval` 整列）で定期スイープを実行し、`reset_at < now` のウィンドウ失効・cooldown 満了・`schedule` 境界通過を実運用の `GateChecker` と同じ周期で再現します。

### 2. snapshot 欠損区間の扱い (`--missing-snapshot`)
- 連続した 2 行の `first_seen_at - prev.last_seen_at <= 2 * poll_seconds` は内容変化を跨ぐ連続観測として扱い、欠損にはしません。
- `status='error'` の行は観測済みの読み取りエラーであり、常に `SnapshotErr` として評価します。
- 未観測の空白区間（`serve` 停止・`history.enabled: false`・保持期限超過など）の扱いは 3 モードから選べます（既定 `skip`）:
  - `skip`（既定）: 未観測区間内の測定プール登録は比較対象から除外（`skipped_unobserved_snapshot`）し、保留スイープも停止（`serve` 停止を再現、区間を跨いだ保留は `estimated: true` / `spanned_unobserved_gap` を付与）。`unmeasured` のみのジョブは通常どおり評価します。
  - `carry-forward`: 直前の `status='ok'` snapshot を引き継ぎ（`stale_after` は評価時刻で適用）、`estimated: true`（`carry_forward_snapshot`）を付与します。
  - `error`: 未観測区間を `snapshot_error` として評価し、`estimated: true`（`unobserved_as_error`）を付与します。

### 3. Legacy / Schema v1 / 混在期間の扱い (`--snapshot-format-mode`)
2026-12-29 の Schema v1 切替（#102）を跨ぐ混在期間にも対応しています。
- `recorded`（`--usage-format` 未指定時の既定）: 各行の記録時 `format`（`legacy` / `v1`）で評価し、混在期間では全体差分に加えて `by_format.legacy` / `by_format.v1` の内訳を出力します。
- `policy`（`--usage-format` 明示指定時の既定）: 全期間を指定フォーマットで評価します。`v1 -> legacy` では `status: "error", weekly: null` を `0%` 枯渇と誤認しないよう安全に射影し、`cross_format_v1_to_legacy` / `cross_format_legacy_to_v1` の `estimated` フラグと注意点を明示します。
- `strict`: 候補方針の `usage_format` と一致する区間だけを再生し、不一致区間は `skipped_format_mismatch` として除外します。

### 4. 出力と推定・計測不能の明示 (#108)
- **3 軸の差分**: (1) hold / release 件数と解放時刻差、(2) 選択プール件数と遷移行列、(3) 待ち時間分布（`hold_wait` と `total_wait [estimated]` の `min`/`p25`/`median`/`p75`/`p90`/`max`）。
- **実行時間・消費量 (#108)**: 同一プールかつ比較可能な記録値がある場合は記録値（`recorded`）を使用します。別プールへの迂回や未記録・重複（overlapped）・変動なし（unchanged）・リセット跨ぎの場合は `(agent, model, pool, effort)` の過去中央値（3 件以上）を `estimated` として使い、3 件未満は `0` で埋めず **`unmeasurable`（計測不能）** と明示します。
- **前提（外生性）**: 過去の `usage_snapshot_history` 残量と `cooldown_events` は外生入力として扱います（別プールへの迂回による残量の合成的な加減算は行いません）。

## 記録するもの

`quota-fleet serve` だけが書きます。どれも判定には使わず、記録の有無で登録・解放の結果は変わりません。

| 記録 | 内容 |
|---|---|
| `usage_snapshot_history` | `quota.usage_file` を起動直後と `gate_check_interval`(既定 1 分)ごとに読んだ結果 |
| `cooldown_events` | cooldown の発火(`triggered`)、延長(`extended`)、解除(`cleared`: `success` / `manual` / `snapshot_recovered`)、突き合わせ(`observed`) |
| `jobs.admission_request` | Selector と Gate が値を埋めたり置き換えたりする前の要求。保留中は `held_jobs.payload_json` の中にあります |

### `usage_snapshot_history`

- 内容が同じ間は 1 行の `last_seen_at` を延ばし、変わったら行を足します。
- 再起動後の初回、観測が 2 周期より長く空いた後は、同じ内容でも新しい行にします。観測していない時間を観測済みにしないためです。
- 読み取りに失敗した場合も `status='error'` と `error_code` を記録します。生のエラー文は保存しません。同じ `error_code` が続く間は 1 行です。
- 保存するのは判定に使う項目だけです。`collector`(`host` を含む)は保存しません。プールのエラー文は既知のコード以外を置き換えます。
- `usage_file` が空なら行を書きません。

### `cooldown_events`

状態の変更と同じトランザクションで書きます。`last_job_id` などだけの更新では書きません。`consecutive_hits=0` の行は解除済みの状態です。`serve` の起動時に、最新のイベントと現在の状態が食い違うプールには `observed` を 1 行足します。検出した文字列は保存しません。

### `admission_request`

`role`、`weight`、`agent`、`model`、`pool`、`alt_pools`、`effort`、`has_session`(session ID は入れません)、`review_of_job_id` を持ちます。指示文とタイトルは入れません。Selector が off のときに受理した未対応の `role` / `weight` は保存せず、`invalid_hint: true` にします。API の応答と `inspect` の bundle には出しません。

`job create --direct` は Selector と Gate を通らないので記録されません。この版より前に登録したジョブにもありません。

## 設定

```yaml
quota:
  history:
    enabled: true      # 既定 true
    retention: 2160h   # 既定 90 日
```

`enabled` は `usage_snapshot_history` と `cooldown_events` の記録と削除を止めます。`admission_request` はジョブの列なので常に記録します。

期限を過ぎた行は起動時と 1 日 1 回削除します。期限をまたぐ snapshot の行は残します。cooldown は、期限より前の最新の 1 行が解除済みでなければプールごとに残します。

内容が毎分変わる場合、snapshot の行は 90 日で約 13 万行になります。DB が大きくなりすぎる場合は `retention` を短くするか、`enabled: false` にしてください。
