---
name: fleet-chain-design
description: quota-fleet で Issue をチェーン（design→review→implement→review→fix→publish）として登録・再開するときに使う。register_chain_v2.py の標準経路、工程の担当とプール残量、max_rounds、停止理由ごとの再開可否、PR フローを扱う。Issue 本文の書き方は fleet-issue-writing を使う。
---

# fleet のチェーン設計・登録・再開

## 1. 前提と正本

仕様の正本は [docs/22](../../docs/22-chain-runs.md)（§13 publish、§14 標準 v2 登録、§15 再開）。このスキルは運用判断の要点だけを書く。矛盾があれば docs/22 が優先。Issue 本文の書き方は [fleet-issue-writing](../fleet-issue-writing/SKILL.md)。

## 2. v2 登録の標準経路

```sh
scripts/register_chain_v2.py <issue URL> \
  --host <worker> --repo-path <repo> --base-ref origin/main \
  --branch chain/issue-N-<trial> --workdir /work/issue-N-<trial> \
  --step-settings steps.json --trial <trial> [--max-rounds M] --render-only
```

- まず `--render-only` で定義を確認し、問題なければ外して登録する。
- `request_id` は `v2:<owner/repo#N>:<publish repo>:<trial>` で自動生成される。同じ引数の再送は同じ定義（冪等）、定義が違えば 409。
- `workdir` とブランチは trial ごとに一意にする。通常の登録（`POST /chains`）は同じ workdir を使う run 同士を制限しないので、一意にするのは運用者の仕事になる。`workspace_in_use`（409）が出るのは再開 run が絡むときだけ: 再開 run が running の間にその workspace へ登録するとき、または running の run がある workspace へ resume するとき（docs/22 §15）。
- 登録前に確認する: `quota-fleet chain list` で同じ Issue・trial の run がないか。ワーカー上で workdir とブランチ（`git branch --list`、リモート）が未使用か。既存があれば trial 番号を上げる。
- `--state-checks --preconditions` を付けると、implement・review・fix の起動直前に PR と workdir を確認し、失効していれば起動せず停止する（docs/28。serve で `state_checks.preconditions_enabled` が必要）。
- 触るファイルが分かる場合は `--predicted-paths FILE`（JSON の文字列配列）で申告する。登録後に `quota-fleet chain overlaps` で他の run との重なりを確認する（警告だけ、docs/30）。
- 接続先とトークンは `QUOTA_FLEET_API_URL`（または `--url`）と `QUOTA_FLEET_TOKEN`。

## 3. 工程ごとの担当の決め方

- `quota-fleet status` や `quota-fleet gate check` で、各プールの**週次**枠と**5時間**枠の残量を見る。
- 残量に対して**先に尽きる**窓を基準に担当を割り振る。トークンを多く使う工程（design、implement）は余裕のあるプールへ。
- 実装とレビュー、設計（改訂）と設計レビューは、別系統のモデルに分けるのを既定とする。期間方針で一つの系統に寄せている場合はそれに従う。docs/22 §14 では推奨であり必須ではない（Issue #166 で系統の照合は廃止済み）。
- `steps.json` の形は docs/22 §14 の例を参照する。
- review / design_review は 2 ラウンド目から同じレビュアーのセッションを続ける（docs/22 §2）。見落としが致命的になるチェーンでは、その工程に `"fresh_session": true` を指定して毎回新規起動にする。

非収束の早期停止（docs/22 §6、Issue #120）は `--convergence-guard record|stop`（既定 `off`）で付ける。まず `record` で結果を比べる。同じ指摘の連続で工程を減らせるのは `max_rounds` 4 以上の run。

## 4. max_rounds の決め方

- 既定 3。上限は `chains.max_rounds_cap`（既定 10）。
- 設計レビューと実装レビューに独立に適用される。review は最大 `max_rounds` 回、fix は最大 `max_rounds − 1` 回。
- 範囲が絞れていて論点が少なければ 3。設計の論点が収束途中なら 5 に広げる（#176 trial 4 の実例）。
- 範囲が曖昧なまま上げても、止まる位置が後ろにずれるだけ。先に Issue を直す。

## 5. 停止理由ごとの再開可否（docs/22 §15）

| 停止理由 | resume |
|---|---|
| `step_failed`、`verdict_unavailable`、`publish_target_unavailable`、`release_failed`、`admission_rejected`、`step_cancelled`、`max_rounds_exceeded`、`stale_target`、`workdir_repo_mismatch`、`non_convergence` | 可 |
| `publish_precondition_failed` | 送信予定の確定前だけ可 |
| `design_changes_needed`、`step_budget_exceeded`、`internal_inconsistency`、`publish_rejected`、`publish_outcome_unknown`、`publish_target_changed` | 不可。新しい trial で登録し直す |
| seq 1 で停止（`no_reusable_checkpoint`） | 不可。再利用できる成果がない |

既定の開始工程: design_review→design_review、design_fix と設計の max_rounds→design_fix、implement→implement、review→review、fix と review の max_rounds→fix、non_convergence は review で停止なら fix・fix で停止なら review、publish（送信予定の確定前）→review。

```sh
quota-fleet chain show <run>        # 停止理由と工程を確認
quota-fleet chain resume <run> --request-id <新しいID> \
  [--entry-step E] [--on-stale reverify] [--max-rounds N]
```

注意:
- resume は新しい run を作り、保存済み定義を複製して `request_id` と `max_rounds` だけを置き換える。
- implement から再開すると、元の implement が作った Draft PR とは別に 2 本目ができ得る。再開前に確認する。
- review / fix からの再開では、`.qf-chain` と `.fleet` 以外に未コミットの変更があると拒否される。

## 6. 走行中のチェーンに Issue コメントの範囲変更は届かない

run は登録時の定義で動き、fix / review は Issue コメントの追記を読み直さない。resume も保存済み定義を複製するだけなので同じ。

実例: #177 trial 2 の再開 run e2f62ecd で、Issue に範囲変更をコメントしても fix が変更ゼロで終わり、head が動かないためレビューが前回の verdict を引き継いで、3 ラウンドで停止した。証跡: https://github.com/ypsilonmeister/quota-fleet/issues/177#issuecomment-7645003853

対処: Issue に trial の範囲コメントを書いたうえで、新しい trial（新しい trial 番号・workdir・ブランチ）を設計工程から登録する。

## 7. PR フロー

- implement は Draft PR を作り、`qf.publish-target/1` を書く（標準テンプレートどおり）。
- review は PR head の exact SHA をレビューし、所見を PR へコメント投稿する（fleet の運用規約）。
- PR 本文は「概要／変更内容／検証（実測した head）／未達・要判断／経緯」の節で書き、最後の行は `<!-- qf-pr-body-head: pending -->` にする。review が `ok_to_merge` のときに本文を最終化し、値を `reviewed_commit` にする。コーディネーターが手で直す場合も同じ形式にする（docs/22 §14）。
- publish が `pr_body_stale` で止まったら、Draft のまま review から resume する。Ready になっていれば `gh pr ready --undo` で Draft に戻してから resume する（docs/22 §13）。
- publish（`gh_pr_ready`、docs/22 §13）は、確定済み PR に一致する `ok_to_merge` のときだけ Ready 化する。マージは人間が行う。
- 統合キューを有効にしたリポジトリでは、Ready の PR を 1 件ずつ main と照合し、衝突していれば Draft に戻して解消と再レビューの run を作る。状態は `quota-fleet integration list`、`parked` の対処は docs/30 §2.5。

注記: 標準テンプレートの review 指示は、報告を `.qf-chain/<run>/<round>-review.md` に書くところまでで、PR コメントの投稿は含まない。PR コメントを必須にしたいときは、Issue の受け入れ条件に書く（review は Issue を基準にレビューする）か、運用で補う。

## 8. 登録前チェックリスト

- [ ] Issue が fleet-issue-writing のチェックリストを満たしている
- [ ] `--render-only` で定義を確認した
- [ ] 同名の run・workdir・ブランチがない（`quota-fleet chain list`、ワーカー上の確認）
- [ ] プール残量を見て担当を決めた
- [ ] `max_rounds` を決めた
- [ ] publish 先の許可とトークンが設定済み（docs/22 §13）
