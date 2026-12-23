# プロジェクト別の同時実行枠と非プリエンプティブな優先度（Issue #107）

ジョブに `project` と `priority` を付けると、プロジェクトごとの同時実行数の上限と、待機中ジョブの
claim 順を制御できます。どちらも既定は `off` で、設定しなければ挙動は変わりません。実行中のジョブは
中断、移動、降格しません。

## 設定

```yaml
scheduling:
  project_limits:
    mode: report-only        # off | report-only | enforce（既定 off）
    max_claimed:
      research: 1
      quota-fleet: 2
  priority:
    mode: report-only        # off | report-only | enforce（既定 off）
    aging: 12h               # 1段上がるまでの待ち時間（既定 12h、最小 1m）
```

この節だけは未知のキーを起動時エラーにします。上限は1以上の整数です。`limits.max_claimed` を超える値は
効果がなく、`doctor` が警告します。上限のないプロジェクトは無制限です。反映には `serve` の再起動が必要です。

## 登録

- `POST /jobs`、`POST /chains`（定義のトップレベル）、CLI `job create --project --priority`、MCP `create_job` で指定します。
- `project` は `^[a-z0-9][a-z0-9._-]{0,63}$`。自己申告の運用ラベルで、利用者を隔離するセキュリティ境界ではありません。
- `priority` は `urgent` / `normal`（既定）/ `background`。`urgent` の登録には `register` に加えて `operate` が必要です。
  `job create --direct` は DB を直接扱う運用者の経路なので、スコープを見ません。
- `project` は利用量の帰属と [プロジェクト別の利用上限](29-project-budget.md)（Issue #110）と共通の 1 つの値です。
  明示した名前を受理する条件は次のいずれかです。それ以外の新規登録は 400（`unknown project`）です。
  - `projects` で宣言している
  - `scheduling.project_limits.max_claimed` に名前がある
  - `quota.project_budget.mode` が `off` で、`scheduling.project_limits` を設定している（`mode: off` だけでもよい）
- 受理した値は mode が `off` でも保存します。上限が `off` 以外のとき、設定にない `project` は
  `warnings: ["project_not_configured"]` を返します（登録は成功します）。
- 子ジョブは `project` を省略すると親の値を引き継ぎます。`priority` は引き継ぎません。
- held の解放、再キュー、429、reset、担当変更、チェーンの各工程と resume は値を保ちます。
- 登録後の変更はできません。

同じ `request_id` の再送:

| 再送の内容 | 単体ジョブ（held を含む） | チェーン |
|---|---|---|
| 正規化後に同じ値 | 既存を返す | 他の定義と owner も同じなら既存 run を返す |
| 保存値があるのに省略 | 既存を返す | 409 |
| 違う値を明示、または後から追加 | 409 | 409 |

## 判定

- **上限**: そのプロジェクトの `claimed` 全件を、claim と同じ書き込みトランザクションで数えます。隔離中の
  ホストの試行も数えます。上限に達したプロジェクトのジョブは飛ばし、後ろの適格なジョブを claim します。
  ID 指定 claim は `{"claimed": false, "reason": "project_capacity"}` を返します。
- **優先度**: 実効優先度の降順、同じ段では従来の `created_at, id` 順です。`aging` ごとに1段上がるので、
  `background` は `2 × aging` で `urgent` と同列になります。適格性（Gate、cooldown、workspace など）の
  判定は変えません。ID 指定 claim には優先度を適用しません。
- **held の解放順**: `priority` が enforce のときだけ、定期解放の1巡を優先度順に処理します。
- **cooldown の probe**: 上限が enforce のとき、空きのあるプロジェクトの held 解放では、上限待ちの
  `queued` を probe の予約に数えません。`claimed` と親待ちの `waiting` は予約のままです。probe は claim の
  トランザクションで1件に保ちます。このため、同じプールの `queued` が2件になることがあります。
- 全体の枠が埋まっていれば、`urgent` も空きを待ちます。予約枠や公平配分はありません。

## 確認

| 面 | 内容 |
|---|---|
| `GET /status`、`GET /meta` | `scheduling`（mode と、プロジェクト別の `used` / `limit` / `queued` / `held`）。両方 `off` なら出ません |
| explain | `project_capacity`（enforce は blocker、report-only は observation）、`priority_order`（実効優先度と前にいる件数） |
| `GET /schedule/decisions` | 判定の記録（新しい順、`cursor` / `limit`） |
| `GET /schedule/decisions/summary?from=&to=` | 下の指標。mode の組ごとに分けて集計します |
| `inspect` | 対象ジョブの `project`、`priority`、判定の記録（理由の詳細は含みません） |

記録の `kind` は `claim`、`claim_by_id`、`limit_blocked`（塞がったプロジェクトの組が変わったときだけ）、
`held_probe`（定期解放で probe を2件以上が取り合ったとき）です。`claim` の行は、実際の選択と次の比較用の
選択を持ちます。指示文と title は記録しません。自動削除はしないので、件数とサイズを確認してください。

| 選択 | 上限 | 優先度 | 差の意味 |
|---|---|---|---|
| `fifo` | なし | なし | 従来の選択 |
| `limit` | あり | なし | `fifo` との差 = 上限の効果 |
| `shadow` | あり | あり | `limit` との差 = 優先度の効果 |
| `strict` | あり | 加齢なし | `shadow` との差 = 加齢の効果 |

（「あり」はその機能が `off` でない場合です。）

| 指標（`summary`） | 内容 |
|---|---|
| `over_limit` | プロジェクト別の、claim 直前に上限に達していた割合 |
| `limit_difference` / `priority_difference` / `aging_difference` | 上の表の差が出た claim の割合 |
| `idle` | 上限により `limit` の候補がなかった claim の割合 |
| `held_probe_difference` | 優先順なら probe の勝者が変わった割合 |
| `waits`、`background_max_wait_ms` | 待ち時間の p50 / p95 / 最大 |

report-only は毎回の1手だけを比べます。上限を適用し続けた場合の連鎖的な変化、待ち時間の改善幅、
probe の予約規則の変更で増える解放は再現しません。

## 導入と切り戻し

1. 両方 `off` で配備します。
2. 登録側で `project` を付け始めます。
3. 両方 `report-only` にし、2週間かつ 200 claim 以上を集めます。
4. 緊急・レビュー系の待ちと他プロジェクトの上限超過が重なった例があり、`idle` が 5% 以下なら、上限を
   `enforce` にします。重なりがなければ `report-only` か `off` に留めます。
5. 1週間問題がなければ優先度を別に判断します。`priority_difference` か `held_probe_difference` が 0 でなく、
   `urgent` が claim の 20% 以下であることが目安です。

数値は判断を始めるための初期値です。戻すときは mode を `report-only` か `off` にして再起動します。データの
修正は不要です。旧バイナリへ戻すこともできますが、旧版が作ったジョブ（held の解放、チェーンの次工程を含む）は
`project` と `priority` を失うため、障害時に限ります。
