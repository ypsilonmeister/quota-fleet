# 28. 機密文字列スキャン（Issue #114）

ジョブの指示文と、publish 対象の PR に混入した機密文字列を、AI を介さない決定的な検査で止める。検出器は組み込み（`internal/secretscan`）で、外部バイナリは使わない。

| 検査点 | 対象 | `enforce` で検出したとき |
|---|---|---|
| 登録 | `POST /jobs`（API / UI / MCP / CLI）、`job create --direct`、`POST /chains`、resume の本文、許可の登録 | 400。job / hold / run / gate decision を作らない |
| publish 直前 | v2 チェーン（`gh_pr_ready`）の PR 差分、途中の commit、commit message、ファイル名、PR の題名と本文 | Ready 化せず `outcome=decision_required` で停止 |

## 限界

- v2 はエージェントが push して Draft PR を作った後に publish 工程が動く。このスキャンが防ぐのは Ready 化とその後の merge で、**GitHub への最初の送信は防げない**。実在の鍵を検出したら失効・再発行する。
- v1 チェーンの publish はエージェントのジョブで、サーバーは PR を特定できない。v1 は登録時の検査だけになる。
- worker の workdir にある `.env` は読まない。
- エージェント間で渡るレビュー指摘（`prev_review.unresolved_findings`）は対象外。
- 既存の job / hold / run は遡って検査しない。
- 検査後の 2 回目の PR 読み取りから Ready 化までの間に PR が変わる隙は残る。head の変化は事後照合で検出する。base の変化は検出しない。

## 設定

```yaml
secret_scan:
  mode: enforce            # off | dry_run | enforce。省略は enforce
  env_files: [/etc/quota-fleet/known.env]   # serve ホスト上の絶対パス
  internal_hosts: [db01.corp.example]       # publish のみ
  rules:
    - {id: corp-token, pattern: 'corp_[a-z0-9]{32}', phases: [register, publish]}
```

- `env_files` の値と、serve が持つ秘密（API トークン、evaluator の API キー、`hosts.*.agents.*.env` のうち名前が `TOKEN` / `SECRET` / `PASSWORD` / `KEY` を含むもの）は、完全一致を `known-value` で検出する。12 文字未満は使わない。
- `rules` の `pattern` は改行に一致してはならない（`\s` や `[^a]` も改行に一致するので、`[ \t]` などを使う）。
- 設定は起動時に 1 度だけ読む。`env_files` が読めなければ `serve` と `job create --direct` は失敗する。
- `dry_run` は登録も publish も止めず、登録はログに、publish は DB に記録する。`off` は検査しない（GitHub への追加の呼び出しもない）。

## ルール

| rule | 対象 |
|---|---|
| `github-token` / `anthropic-key` / `openai-key` | `gh[pousr]_…`、`github_pat_…` / `sk-ant-…` / `sk-…`、`sk-proj-…` |
| `google-api-key` / `aws-access-key` | `AIza…` / `AKIA…`、`ASIA…` |
| `slack-token` / `slack-webhook` | `xox[abprs]-…` / `hooks.slack.com/services/…` |
| `private-key` | PEM の秘密鍵（BEGIN から END まで。公開鍵と証明書は対象外） |
| `url-credentials` | `scheme://user:password@host` |
| `secret-assignment` | `…TOKEN` / `…SECRET` / `…PASSWORD` / `…API_KEY` などへの 16 文字以上の値の代入 |
| `known-value` / `internal-host` | 上の設定 |
| `env-file` | publish のみ。`.env`、`.env.*` の追加・変更（`.example` / `.sample` / `.template` は除く） |

`secret-assignment` と `url-credentials` は、参照（`${VAR}`、`$VAR`、`{{…}}`、`<…>`）、同じ文字の繰り返し、`example` / `changeme` / `placeholder` / `dummy` を含む値を除外する。`secret-assignment` はさらに、空白を含む引用文字列と、引用されていない式（括弧を含むもの、数字のないドット区切りの識別子）を除外する。固有形式の鍵には除外を適用しない。

検出結果が持つのはルール、場所、行、列、fingerprint（DB ごとの鍵を使う HMAC-SHA256 の先頭 16 バイト）だけで、一致した文字列は応答・ログ・通知・DB に出さない。名前自体がルールに一致する場合は `[withheld]` にする。明細は 100 件まで、件数は全件を数える。

## 登録エラー

```json
{"error": "secret scan rejected the request: github-token at instructions:12:8 (fingerprint …)",
 "code": "secret_detected", "blocked_total": 1, "findings": [{"rule":"github-token", "...": "..."}]}
```

同じ `request_id` で既に登録されたリクエストの再送は、従来どおり既存の行を返す。登録経路の他のエラーも、原則として入力値を引用せず、位置と許される値を返す（`mode` に関係なく適用する）。唯一の例外は受け入れ条件（`acceptance_criteria`）の構文エラー（Issue #232）で、登録時スキャンが正常に完了し、未許可・許可済みの検出がいずれも 0 件だった場合（`!withhold`）に限って該当行を単一行・制御文字置換・長さ制限付きで引用する。`secret_scan.mode: off`、`dry_run` のスキャン失敗、またはブロック／許可済み一致がある場合は行を伏せ、行番号・理由・期待する記法だけを返す。

## 誤検知の許可

許可は値とルールの組に効く。`operate` スコープが必要で、**`operate` のトークンをエージェントに渡さない**。MCP ツールはない。

| 操作 | API | CLI |
|---|---|---|
| 許可 | `POST /secret-allowances` `{fingerprint, rule, reason}` | `quota-fleet secret allow <fingerprint> --rule … --reason …` |
| 一覧 | `GET /secret-allowances` | `quota-fleet secret list` |
| 取消 | `DELETE /secret-allowances/{fingerprint}` | `quota-fleet secret revoke <fingerprint>` |

登録は許可の後に同じリクエストを再送すれば通る。取消は次の検査から効く。

## publish 直前の検査

本文の head 照合などの公開条件を確認した後、`already_ready` の判定より前に検査する。検査後に PR を読み直して公開条件を適用し直し、base が変わっていれば 1 回だけ取得からやり直す。

- 途中の commit も検査する。merge commit は、すべての親との差分に現れる内容だけを検出する。
- `patch` がないファイルは blob を読む（純粋な rename と削除を除く）。
- 上限: commit 100、ファイル 3000、blob 1 件 1 MiB、取得合計 32 MiB、時間は 60 秒と lease の残り − 30 秒の短い方。

| 状況 | `stop_reason` / detail | outcome |
|---|---|---|
| 未許可の検出 | `secret_detected` | `decision_required` |
| 量の上限超過、件数の不一致、形式の不正、merge の差分を取り切れない | `secret_scan_incomplete` / 種別 | `decision_required` |
| 通信失敗、401 / 403、5xx、429、時間切れ、base の再変更 | `publish_precondition_failed` / `secret_scan_unavailable` | `failed` |

`secret_scan_incomplete` の種別は `commit_limit`、`file_limit`、`blob_size`、`total_size`、`count_mismatch`、`invalid_response`、`merge_diff`、`merge_findings`。人が確認した範囲は、通知に出る fingerprint を `--rule scan-incomplete` で許可する。fingerprint はリポジトリ、PR、base、head、種別に結び付くので、base か head が変われば許可し直す。PR を分割してもよい。

記録は `GET /chains/{id}` の `secret_scan`、`chain show`、通知、UI で読める。

## 停止からの再開

本物の値なら鍵を失効させ、履歴から除いて push してから resume する。誤検知なら許可してから resume する。再開は review からで（[docs/22 §15](22-chain-runs.md#15-停止した-run-からの再開post-chainsidresumeissue-104)）、Ready 済みの PR は Draft に戻してから再開する。
