# 方針の再生(`quota-fleet simulate`)と入力の記録

Issue: #112

Gate / Selector の方針を過去の入力で再生して比べるための機能です。**現在あるのは入力の記録だけで、`simulate` コマンドはまだありません。** 過去の入力は後から取れないので、記録を先に始めます。記録を始める前の期間は再生の対象になりません。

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
