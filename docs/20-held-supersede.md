# 代替キー（supersede_key、Issue #23）

同じ役割のジョブを登録し直すと、まだ開始していない古い登録を自動で取り消す。
ラウンドごとの publish が保持一覧に何件も残り、解放の順番次第で古いものが先に動くのを防ぐ。

## 1. 使い方

`POST /jobs` の `supersede_key`、MCP `create_job` の `supersede_key`、CLI の
`quota-fleet job create --supersede-key <key>`（API 経由と `--direct`）で指定する。
前後の空白は除き、空なら未指定。大文字小文字を区別する。256 バイト超と制御文字は 400。
Web UI の登録フォームには入力欄がない。

**ラウンドをまたぐ同じ役割のジョブには、同じ `supersede_key` を付ける。**

```bash
quota-fleet job create --title publish --request-id pr42-publish-r2 --supersede-key 'owner/repo#42/publish'
```

### キーの命名

キーは不透明な文字列で、一致すれば代替する。scope はないので、対象の区別もキーに含める。
`owner/repo#番号/役割` の形にする。`publish` のような短いキーは、無関係な登録どうしが取り消し合う。
応答の `superseded_job_ids` / `superseded_held_ids` で、何を取り消したかを確認できる。

## 2. 登録時の扱い

| 古い登録（同じキー） | 扱い |
|---|---|
| held | `cancelled`、`cancel_reason` に理由 |
| queued / waiting | `cancelled`、`last_error` に理由 |
| claimed / done / failed / cancelled | 触らない |
| released（解放済みの保持） | 作成されたジョブの状態で、上の行に従う |

理由は `superseded: newer registration request_id=<id> supersede_key=<key>`。

- 新旧は登録順で決める。時刻やジョブ ID は使わない。
- 取り消すのは直接の対象だけ。子孫には波及せず、残った waiting の子は `orphan_waiting` で通知される。
- `operate` スコープのないトークンは、同じトークン名で登録したものだけを代替できる（[docs/12](12-api-tokens.md)）。
  認証なしと `--direct` はすべてを代替する。
- queued は現在の状態で判定する。レート制限の再キューや reset で queued に戻ったジョブも対象になる。
- claimed のジョブは止めない。古いジョブが claimed から queued に戻ると、次の同じキーの登録までは実行され得る。
- 代替されたジョブを人が `requeue` した場合は、その操作を優先して queued に戻す。
- チェーン実行（[docs/22](22-chain-runs.md)）のジョブと保持は対象外。定義にもキーはない。
- キーを付けずに登録したジョブは対象にならない。

### キー付きの登録を拒否する場合（400、何も書かない）

- 親なしの `draft: true`
- `request_id` の前後に空白がある
- 親が存在しない
- 親、または親が待つ祖先が `failed` / `cancelled`、もしくはこの登録で取り消される

## 3. 再送

| 状況 | 結果 |
|---|---|
| ジョブあり、キー一致 | 既存ジョブを返す。何も取り消さない |
| 保持中、キー一致（enforce） | 202、`created: false` |
| ジョブか保持があり、キー不一致（片方が未指定の場合も含む） | 409 |
| キー付きの保持（held / cancelled）があり、ジョブを直接作成することになる（off / dry-run / `--direct` など） | 409。held は解放か取消で処理する |

## 4. 解放時と実行先変更時

保持の解放と `PATCH /gate/held/{id}/agent` は、書き込みの直前に、後から登録された同じキー（権限の範囲内）の
登録がないかを確認する。登録時に取り消しているので、通常はここに来ない。

- 解放: ジョブを作らず、保持を `cancelled` にする。手動解放は 409 `{"released": false, "reason": "superseded: ..."}`。
- 実行先変更: 409。実行先、version、変更履歴を変えない。保持は次の解放処理が取り消す。

## 5. 応答

該当するときだけ出す。`POST /jobs`、`GET /jobs/{id}`、`GET /gate/held` が対象で、`GET /jobs` の一覧には出さない。

| フィールド | 内容 |
|---|---|
| `supersede_key` | 登録のキー |
| `superseded_job_ids` / `superseded_held_ids` | この登録が取り消したもの（履歴。後で再キューされても残る） |
| `superseded_by` | 今この登録を取り消しているもの（`{"job_id": 12}` か `{"held_id": "held-..."}`）。再キューで消える |

保持一覧（API と UI）は、経過時間（`held_seconds`）、親と親の状態、キー、取消理由も出すので、
同名の保持を区別できる。

## 6. データ

`supersede_registrations`（キー付きの登録ごとに 1 行）と `supersede_events`（取消の履歴、追記のみ）を使う。
`jobs` / `held_jobs` の列は変えないので、旧バイナリに戻しても無視されるだけである（その間は代替されない）。
