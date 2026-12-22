# GitHub の実状態を受け入れ条件にする（state_checks、Issue #95）

ワーカーが終了コード 0 で終わっても、push や PR の Ready 化が実際に行われたとは限らない。
`state_checks` を指定したジョブは、既存の `acceptance_criteria` に加えて、serve が GitHub の
固定 GraphQL query で観測した状態がすべて一致した場合だけ `done` になる。指定がないジョブの
動作は変わらない。初期設定は無効。

## 1. 設定

```yaml
state_checks:
  enabled: true
  v2_enabled: false         # v2 チェーンを導入するときに true
  app_id: 123456            # chains.publish とは別の読み取り専用 GitHub App
  installation_id: 7890123
  private_key_file: /etc/quota-fleet/state-app.pem
  repositories:
    owner/repo:             # 小文字
      node_id: R_kgDO...    # 不変の repository node ID
      register_tokens: [coordinator]   # 登録できるトークン名（register scope が必要）
      evidence_tokens: [coordinator]   # 証跡を読めるトークン名（read scope が必要）
```

- App は許可する repo にだけインストールする。権限は Pull requests / Contents / Metadata の read。
- `legacy` と `mcp-register` は許可対象にできない。
- `private_key_file` を設定した場合、`transport: local` のホストは併用できない。鍵・DB・serve の
  プロセス環境はワーカーから隔離すること。
- 接続先は `https://api.github.com` 固定。プロキシは使わず、リダイレクトは追わない。
- `enabled: false` や許可の削除は、評価中のジョブも失敗に倒す。ロールバックする場合は、先に
  進行中の `state_checks` 付きジョブを完了または取り消す。

起動前に失効を確認する `preconditions` は、同じ App と許可の設定を使う別の機能
（[docs/28](28-launch-preconditions.md)）。

## 2. 宣言

`POST /jobs` と、チェーンラン v1 の工程雛形に指定する。1〜4件で、すべて AND。
未知キー・重複キー・型違いは 400。

```yaml
state_checks:
  - kind: github_pr         # repo, pr, state が必須
    repo: owner/repo
    pr: 32
    state: OPEN             # OPEN | CLOSED | MERGED
    is_draft: false         # 以下は任意: head_sha, head_branch, mergeable
  - kind: github_branch     # repo, branch が必須
    repo: owner/repo
    branch: fix/issue-90
    not_head_sha: "<着手時の base の SHA>"   # 任意: head_sha, not_head_sha
```

- `head_branch` を指定すると、PR の head repository が指定 repo であることも要求する。
- `mergeable` は CI・承認・ブランチ保護の判定ではない。
- `not_head_sha` は祖先関係を保証しない。
- 登録は名前付きトークンが必要（未認証 401、未許可 403）。同じ `request_id` の再送は、条件と
  登録者名が一致すれば 200、違えば 409。
- 単体ジョブの CLI・MCP 登録には指定できない。チェーン登録では定義 JSON に含める。

## 3. v1 チェーンで前工程の値を使う

implement が PR を作る場合は、定義のトップレベルに対象を固定する。

```yaml
state_target: {repo: owner/repo, branch: fix/issue-90}
```

- implement の指示には `{{state_target.path}}` と `{{state_target.nonce}}` が必須。
- implement の `state_checks` には、`head_sha: {from: implement.head_sha}` の branch 条件と、
  `pr: {from: implement.pr}`・`state: OPEN`・同じ `head_branch`・`head_sha` の PR 条件の両方が必須。
- implement エージェントは指定パスに次の JSON（4 KiB 以下）を書く。

```json
{"schema":"qf.state-target/1","run_id":"…","seq":1,"nonce":"…","pr":17,"head_sha":"<40桁の小文字16進>"}
```

- 後続工程では `{{state_target.pr}}` と `{from: implement.pr}` が使える。publish では
  `head_sha: {from: verdict.reviewed_commit}` も使える。

## 4. 評価

- ワーカー終了後に評価する。手動の complete は 409。
- 不一致は即 `failed`（`state_check_failed`）。成果物の欠損・不正は `target_missing` /
  `target_invalid`。チェーンは `step_failed` で停止する。
- 通信障害・429・rate limit・5xx・`mergeable` の UNKNOWN・成果物の一時的な読み取り失敗は、
  評価だけを最大3回（1回30秒、次の試行は5秒後・15秒後以降）繰り返す。60秒を超える
  `Retry-After` はその場で終了する。上限超過や照会不能は `state_check_unavailable`。
- 終端後に GitHub の状態が変わっても判定は変えない。再確認は新しいジョブまたは run で行う。

## 5. 証跡

試行ごとの `qf.state-check/1` を保存する。`evidence_tokens` に載ったトークンだけが
`GET /jobs/{id}` の `state_check_evidence` で読める。`result_text`・`last_error`・通知には
ジョブ ID・条件番号・結果・理由コードだけを載せる。

## 6. 導入時の確認

隔離した検証用 repo と実際の App で v1 の implement と publish を通し、保存された証跡と
GitHub の ref・PR・SHA を照合する。未許可 repo・未許可トークンの拒否と、serve とワーカーの
資格情報の分離を確認してから、新規テンプレートに適用する。


## 7. v2 チェーンの state checks

`state_checks.enabled` と `state_checks.v2_enabled` の両方を有効にする。登録と再開に使う
名前付きトークンには `register`・`publish` スコープが必要。対象 repo は `state_checks.repositories` で
許可し、publish App も導入する。`state_checks` の `node_id` は GitHub の node ID と一致させる
（不一致は登録・再開・評価で拒否する）。

`state_target: {repo: owner/repo, branch: fix/issue-95}` で対象を固定する。repo は
`publish_repo` と一致させ、`worktree_spec.branch` を指定する場合は同じ branch を使う。
implement と fix には、それぞれ申告 SHA に一致する branch と OPEN PR の条件が必須。
PR は `pr: {from: implement.pr}` で指定する。チェックを置ける工程は implement・review・fix。

- implement と fix は `{{publish_target.path}}` に次の JSON を書く。各工程の seq と
  `{{publish_target.nonce}}` を使い、fix は implement が記録した PR 番号を引き継ぐ。
- implement は `head_sha: {from: implement.head_sha}`、fix は `head_sha: {from: fix.head_sha}`
  で申告 SHA を照合する。fix に `not_head_sha: {from: verdict.reviewed_commit}` を指定すると
  レビュー時から head が変わっていない場合に失敗する。標準プロファイルは指定しない。変更しない
  fix は現在の head を申告し、run は `stop_on_unchanged_fix` により失敗ではなく判断待ち
  （`fix_no_change`、docs/22 §6）で止まる。作業前に head が移動していた場合は申告を書かず、
  `step_failed` にする。
- review の宣言は任意。標準の宣言は、保存済みの最新 head（`head.latest`）と今回の verdict
  （`verdict.reviewed_commit`）を、同じ PR の head に照合する。宣言を省略した場合も
  verdict が保存済み head と一致しなければ run は `verdict_unavailable` で停止する。

```json
{"schema":"qf.publish-target/2","run_id":"…","seq":1,"nonce":"…","pr":17,"head_sha":"<40桁の小文字16進>"}
```

合格した implement・fix の SHA は、ジョブが `done` になるトランザクションで記録される。
review・fix からの再開時には、再検証した PR head を新 run の最初の head として保存する。
同じ DB で同一 repo・branch を使う state 付き v2 run が進行中なら、登録・再開は
409（`state_target_in_use`）を返す。

`GET /chains/{id}` の工程には試行数、条件ごとの結果と理由、保存済み head と成果物の
ダイジェストを含む要約が出る。期待値・観測値の詳細には従来どおり証跡の読み取り権限が必要。

標準プロファイルは `scripts/register_chain_v2.py --state-checks` で選ぶ。スクリプトは
`--repo-path` の `--base-ref` を SHA に解決し、worktree の基点と implement の
`not_head_sha` に使う。登録元からワーカーの repo を読めない場合は、ワーカー上で
確認した SHA を `--base-sha` に渡す。

GitHub の状態は照会時点の観測で、push や PR 作成の実行者までは判定しない。Ready 化は
従来の `gh_pr_ready` が事前・事後に再照合する。ロールバックは対象 run を完了または
取り消してから `v2_enabled: false` に戻す。
