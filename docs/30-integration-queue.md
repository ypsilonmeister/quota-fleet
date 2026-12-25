# 30 重なり予測と統合キュー（Issue #230）

並行するチェーンが同じファイルを触ることを先に知らせ、Ready になった PR を 1 件ずつ最新の main と合わせる。**PR をマージする処理はない。マージは人が行う。**

## 1. 重なり予測

警告だけで、登録・Gate・起動順には影響しない。

### 1.1 申告

チェーン定義（v2 専用、任意）:

```yaml
predicted_paths: ["internal/store/chain.go", "docs/22-chain-runs.md", "internal/integration/**"]
```

`scripts/register_chain_v2.py` では `--predicted-paths FILE`（JSON の文字列配列）で渡す。

design / design_fix のジョブは `.qf-chain/<run>/predicted-paths.json` に書ける（標準テンプレートは指示する）:

```json
{"schema":"qf.predicted-paths/1","run_id":"<run>","seq":1,"paths":["internal/store/chain.go"]}
```

- 使えるのはリポジトリのルートからの相対ファイルパスか `dir/**`。最大 200 件、1 件 256 バイト、ファイルは 32 KiB まで。`..`、`\`、先頭の `/`、空要素、ほかの `*` は不可。定義の不正は 400。
- ファイルは工程の完了と同じトランザクションで取り込む。欠損・不正（別の run ID、古い `seq` など）・読み取り失敗でも工程は失敗させず、`missing` / `invalid` / `unavailable` と記録する。「未申告」は「重なりなし」ではない。
- 有効な申告は `実差分 > 最新の有効な設計申告 > 定義`。後の設計改訂が使えない申告を残した場合は、前の申告を `stale` として使う。
- 実差分（`actual`）は、統合キューを有効にしたリポジトリで PR がキューに入るときに GitHub から 1 回読む。3,000 件を超えるか読めなければ申告を使う。

### 1.2 組

対象は同じリポジトリの running の run と、統合キューで `done` でない PR の run。再開 run、統合 run、同じ PR を持つ run は 1 つの仕事にまとめ、互いには重ならない。

2 つの申告は、同じファイルを持つか、一方の `dir/**` が他方を含むときに重なる。**組は共有パスごと**に作るので、A–B と B–C が重なっても A と C は同じ組にならない。

登録と申告の取り込みではその場で更新する。run の終了、公開先の確定、キューの変化は Chain Driver の次の巡回で反映する（`refreshed_at`）。

| 見る方法 | 内容 |
|---|---|
| `GET /path-overlaps?repo=owner/repo`、`quota-fleet chain overlaps [--repo]` | 共有パスごとの組、本数、未申告の一覧 |
| 登録応答と `GET /chains/{id}` | `predicted_paths`、`path_overlaps`、`path_comparison`（申告のうち実際に変わった数と、申告になかった変更ファイル数） |

予測の精度は主張しない。有効な申告が 15 本たまったら、続けるか「実 PR 同士の差分表示」に置き換えるかを人が判断する。

## 2. 統合キュー

### 2.1 設定

```yaml
chains:
  integration:
    repositories: [owner/repo]   # 省略・空なら無効
    check_interval: 1m           # 既定 1m、最小 30s
```

`chains.publish.enabled: true` と publish App が必要（App の権限は増やさない）。載せていないリポジトリでは、行を作らず GitHub も読まない。リストから外すと新しい照合と登録が止まる。登録済みの統合 run は通常の run として最後まで進む。

### 2.2 入る PR と順序

`gh_pr_ready` が完了し、OPEN・Ready で、base が既定ブランチの PR。有効化の前に完了した publish は直近 30 日分を取り込む。v1 チェーンやチェーンを通さない PR は入らない。順序は publish の完了順で、待機中のものは並べ替えられる。先頭の処理中に割り込みはしない。

### 2.3 状態

1 リポジトリで統合対象（`checking` / `mergeable` / `resolving`）は 1 件だけで、DB の一意索引でも制限する。

| 状態 | 意味 |
|---|---|
| `waiting` | 順番待ち。`mergeable` は問い合わせない |
| `checking` | 最新の main との衝突を確認中 |
| `mergeable` | 衝突なし。人のマージ待ち。`base_combination: unverified`（§4） |
| `resolving` | 解消の登録中か、統合 run が進行中 |
| `parked` | 人の判断待ち。次の PR が繰り上がる |
| `done` | `merged` / `closed` / `base_changed` / `withdrawn` |

先頭は `check_interval` ごと、待機中と `parked` は 10 分ごとと繰り上げ直前に読む。`UNKNOWN` は読み直し、同じ head と main で `CONFLICTING` を 2 回続けて読んだときに衝突とする。読み取りの失敗では状態を変えず、間隔を最大 30 分まで延ばす。

### 2.4 解消と再レビュー

衝突が確定すると、`serve` は次の順に進む。

1. worker の workdir が存在し、清浄で、HEAD が PR の head と一致し、使用中でないことを確かめる。
2. PR を **Draft に戻す**（未レビューの head を Ready に見せないため）。
3. `start: resolve` の run（`request_id` は `integration:<entry>:<attempt>`）を登録する。工程は resolve → review → publish で、自動で作るジョブは解消 1 件と再レビュー 1 件だけ。

- 定義は、その PR を最初に publish した run の定義から作る。resolve の agent・model・effort・pool は `fix`、再レビューは `review` と同じ。`publish_approval` は残る。`state_target`・`state_checks`・`preconditions`・`predicted_paths` は引き継がない。
- 解消は base をマージコミットで取り込む。rebase と force push はしない。解消できなければ `resolve-blocked.md` に理由を書き、ジョブは失敗する。
- `ok_to_merge` なら既存の publish が Ready に戻し、`checking` へ戻る。それ以外の終了は `parked`（理由は run の停止理由）。
- 自動解消は 1 entry につき 3 回まで。
- `start: resolve`、`steps.resolve`、`integration:` で始まる `request_id` は `serve` だけが使える。

### 2.5 `parked` の理由と復帰

「Ready である」だけでは戻さない。戻る契機は次の 3 つで、戻り先は元の順位の `waiting`。

1. 新しい publish の完了（`chain resume` で直した場合）
2. `parked` の間に Draft を観測し、その後 Ready を観測した（10 分間隔なので、間で往復すると検出できない）
3. `integration retry`（自動解消の回数も 0 に戻る。1 も同じ）

| 理由 | `parked` 時の PR | 1 | 2 | 3 | 対処 |
|---|---|:-:|:-:|:-:|---|
| run の停止理由（`max_rounds_exceeded` など）、`run_cancelled` | Draft | ○ | ○ | ○ | `chain resume`（下表）か `retry` |
| `not_ready` | Draft（人が戻した） | ○ | ○ | ○ | Ready にする |
| `workdir_missing` / `workdir_dirty` / `head_mismatch` | Ready か Draft | ○ | ○ | ○ | workdir を直して `retry` |
| `workspace_in_use` / `host_unavailable`（1 時間続いた） | Ready か Draft | ○ | ○ | ○ | 使用中の作業・worker を確認して `retry` |
| `host_unsupported`（Windows か、workdir を読めない adapter） | Ready | ○ | ○ | ○ | 手で解消する |
| `change_guard_unsupported`（`change_guard` を持つ run は自動解消しない） | Ready | ○ | ○ | ○ | 手で解消する |
| `publish_not_allowed` / `approver_unavailable` / `admission_rejected` | Ready か Draft | ○ | ○ | ○ | 設定・権限・枠を直して `retry` |
| `resolve_limit` / `resolve_no_change` | Ready | ○ | ○ | ○ | 手で解消する |
| `review_required`（`serve` が Draft にした PR が衝突なしになった） | Draft | ○ | ○ | ○ | `chain resume` か、人が確認して Ready にする |
| `operator` | 変えない | × | × | ○ | `retry` |

| 統合 run の停止位置 | 操作 | 開始工程 |
|---|---|---|
| review の `changes_needed`、承認の差し戻し（`max_rounds_exceeded`） | `chain resume --max-rounds 2` 以上 | fix |
| review のジョブ失敗・判定欠損、resolve 後の `admission_rejected`、publish（送信予定の確定前） | `chain resume` | review |
| publish（送信予定の確定後） | 再開できない。GitHub の状態を人が確認する | — |
| resolve の失敗・取消 | `integration retry`（`chain resume` は `no_reusable_checkpoint`） | 新しい試行 |

managed worktree は entry が `done` になるまで残す（`parked` も含む）。解放したいときは `withdraw` する。

## 3. API と CLI

| API | スコープ | CLI |
|---|---|---|
| `GET /integration[?repo=]` | read | `quota-fleet integration list [--repo]` |
| `POST /integration/entries/{id}/move` | operate | `integration move <id> --revision N (--before ID \| --last)` |
| `POST /integration/entries/{id}/park` | operate | `integration park <id> --revision N` |
| `POST /integration/entries/{id}/retry` | operate | `integration retry <id> --revision N` |
| `POST /integration/entries/{id}/withdraw` | operate | `integration withdraw <id> --revision N` |

変更は `revision` が必須で、不一致は 409。`resolving` の entry は `park` と `withdraw` ができないので、先に統合 run を取り消す。`withdraw` は PR に触れない。同じ PR の新しい publish が完了すると、新しい entry になる。Web UI と MCP には含めていない。

## 4. 意味的コンフリクト

自前では検出しない。`mergeable` は文字上の衝突しか示さず、main が進んだだけでは既存 PR の CI は再実行されない。衝突を解消した PR だけが、解消ジョブのテストと再レビューで確認される。

GitHub の標準機能で寄せる候補は、必須ステータスチェックと「マージ前にブランチを最新にする」設定。このリポジトリでの動作は確認していない。ブランチ保護と ruleset の変更はオーナーが判断する。

## 5. 限界

- 保証できるのは、`serve` にマージの処理がなく、指示でも禁じることまで。publish App は `contents: write` を持ち、worker の `gh` も権限次第でマージできる。確実に防ぐにはブランチ保護か資格情報の分離が要る。
- 照合と Draft 化の間の push は直後の読み直しで検出するが、なくせない。
- キューの順序は案内で、人は待機中の PR もマージできる。
- `sync_only`（[docs/29](29-review-outcomes.md)）は、取り込みマージに含まれる手作業の解消を区別しない。

## 6. 導入と切り戻し

`serve` を更新し、設定なしで既存チェーンが動くことを確認してから、リポジトリを 1 つ有効にする。本番の前に検証用リポジトリで、Draft 化と Ready 化が App の権限で通ること、同じ行を変える 2 件で先頭だけが対象になること、人のマージ後に 2 件目へ統合 run が 1 本できることを確認する。

起動時に `chain_steps` を一度作り直し、CHECK 制約に `resolve` を加える。旧版は `resolve` を知らず、該当 run を `internal_inconsistency` で止める。切り戻す前に設定から外し、running の統合 run を完了か取り消しにする。Draft のまま残った PR は人が確認する。
