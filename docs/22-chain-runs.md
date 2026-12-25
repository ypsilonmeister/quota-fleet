# 22 チェーン実行（Chain Driver, C1）

Issue #26 の実装メモ。正本は設計ドラフト v2（Issue #26 コメント issuecomment-7180863188）。本書はそのうち **C1**（v2 §2〜§9、§11、§13）として実装した内容と、実装で決めた細部・v2 との差分を書く。

- 実装: `internal/chain`（定義・テンプレート展開・分岐関数・verdict 検証）、`internal/admission`（Selector→Gate の判定の切り出し）、`internal/store/chain.go`・`held_release.go`（永続化と 1 トランザクションの遷移）、`internal/runtime/chain_driver.go`（定期スイープ）、`internal/runtime/shepherd_verdict.go`（verdict の取り込み）、`internal/api/chains.go`、`cmd/quota-fleet/chain.go`。
- §15 の未決事項はすべて決定済み（2026-11-26 メンテナ承認）: `stall_after` 既定 24h・停滞は報告のみ／§3.4 の既存ジョブへの接続は C1 に入れない／publish の `reviewed_commit` 確認は工程側の責務／`POST /chains/{id}/cancel` は作成者にも許可。
- C1 に入れていないもの: resume、Decision 1 の並走、イベント起床、§3.4 の接続（`start: review|fix`・`start_after_job_id`）、supersede の API、任意の工程グラフ。既存の `parent_id` による昇格・波及キャンセルはそのまま（併存）。

## 1. 形と終了性

```
implement ──done──▶ review ──ok_to_merge──▶ publish ──done──▶ completed
                      ▲  │
                      │  └──changes_needed──▶ fix ──done──▶ review
                      └────────────────────────────────────┘
```

- `round` は「何回目のレビューか」。最初の review が 1、fix を作るたびに +1（その後の review は同じ round）。
- `changes_needed` で `round + 1 > max_rounds` なら fix を作らず `stopped: max_rounds_exceeded`。
- 工程予算 `max_steps = 2 × max_rounds + 1` を run に保存し、seq がこれを超える生成は分岐関数とトランザクションの両方で拒否して `stopped: step_budget_exceeded`（固定形では到達しない二重の歯止め）。
- よって review ≤ `max_rounds`、fix ≤ `max_rounds − 1`、implement・publish は各 1 回。`max_rounds` = 1 / 3 / 10 で常に `changes_needed` を返すと、工程数は 2 / 6 / 20（上限 3 / 7 / 21）で止まる（`TestChainTerminationMaxRounds`）。

## 2. 登録（`POST /chains`、スコープ `register`）

```yaml
request_id: qf-26-chain-1        # run 用の冪等キー
title: "#26 チェーン自己駆動化"
scope: ypsilonmeister/quota-fleet#26   # 表示・検索用
max_rounds: 3                    # 省略時 3。chains.max_rounds_cap（既定 10）を超えると 400
start: implement                 # C1 は implement だけ（review / fix は 400）
workspace: {host: ..., workdir: ..., worktree_spec: ...}   # workdir は必須。全工程で同じ workdir を使う
steps:
  implement: {title: ..., agent: codex, model: ..., effort: high, instructions: ..., acceptance_criteria: ...}
  review:    {title: ..., agent: claude, instructions: "... {{verdict.path}} ... {{verdict.nonce}} ...", ...}
  fix:       {...}
  publish:   {...}
```

- 工程の雛形に書けるのは `title`・`agent`（必須）・`model`・`effort`・`pool`・`alt_pools`・`instructions`・`acceptance_criteria`・`target_ref`（review / design_review はさらに `fresh_session`）だけ。それ以外のキー（`request_id`・`parent_id`・`draft`・`workdir` など）は **400**（未知キーを拒否するデコード）。
- `effort` はジョブ工程ごとに指定する。前後の空白を除き、空文字は省略と同じ扱いで `definition_hash` も変わらない。許可値は [ジョブの effort](21-job-effort.md) を参照。v2 の `steps.publish` はアクションなので、空文字でも `effort` キーは指定できない。
- 登録時に後続工程も含めて `agent` と `effort` の組み合わせを検証する。ホスト設定があれば起動コマンド（修正工程と、`fresh_session` でないレビュー工程ではセッション再開用も対象）を確認し、SSH 接続が構成されていれば CLI の対応状況も調べる。不正な指定や非対応の CLI は **400**、ホストに接続できず確認できない場合は **503** を返す。
- `workspace.workdir` は必須（`worktree_spec` だけの定義は 400）。`workspace.host` の OS の規約で絶対パスでなければ 400（`~`・相対パス・Windows のドライブ相対など。規則は docs/06 の「workdir の入力規則」、Issue #34）。workdir が空のジョブは Adapter が `WorkdirRoot/job-<id>` を工程ごとに割り当てるため、`worktree_spec` だけでは工程ごとに別の worktree になり、implement の変更を review が見られない。`worktree_spec` を併記した場合、最初の工程が workdir に worktree を作り、後続の工程は既存の worktree（`<workdir>/.git`）をそのまま使う。
- 例外は `worktree_spec.managed: true`（[docs/28](28-managed-worktrees.md)）。`workdir` は空にし、fleet が run に 1 つ割り当てて全工程と resume 先の run が共有する。
- 変数は `{{round}}`・`{{prev.job_id}}`・`{{run.id}}`・`{{run.scope}}`、review だけ `{{verdict.path}}`・`{{verdict.nonce}}`、fix と publish だけ `{{verdict.reviewed_commit}}`。未知・その工程で使えない変数は登録時に 400（生成時も同じ `chain.Expand` を通る）。
- **review の instructions には `{{verdict.path}}` と `{{verdict.nonce}}` が必須**（v2 に無い追加の検証。書けないと必ず `verdict_unavailable` で止まるため）。
- v2 は任意の `predicted_paths`（触る予定のファイルか `dir/**`）を持てる。他の run との重なりは警告だけで、登録も起動順も変わらない（[docs/30](30-integration-queue.md)）。
- 開始点 `resolve` と `steps.resolve` は、統合キューの衝突解消 run を作る `serve` 専用で、`POST /chains` では 400（docs/30）。
- 上限: 本文 64 KiB、`instructions` 1 本 32 KiB。
- 正規化した JSON と SHA-256（`definition_hash`）、`definition_version: 1` を保存し、以後変えない。`request_id` が既存で hash と owner（登録トークン名）が同じなら既存を 200、どちらかが違えば 409。
- run・seq=1 の `chain_steps`・最初の工程の `jobs` 行（または `held_jobs` 行）・`gate_decisions` を **1 トランザクション**で書く（`Store.CreateChainRun`）。admission が要求を拒否したら 400。

### レビューのモデル指定（Issue #61 / #166）

- Issue #166（2026-12-09）で、登録時とレビュー生成時のモデル系統（ファミリー／系列）照合を廃止した。implement / review、design / design_review、design_fix / design_review に同じモデルを含め、任意の組み合わせを指定できる。クォータの分類（`quota.ModelFamily`）は変わらない。
- レビュー生成には、モデルを CLI 引数（`--model {model}` または `-m {model}`）で渡せる起動テンプレート（セッション再開でないこと）が必要。直前の完了済みジョブについては現在の設定ではなく起動時に記録したモデル指定の根拠（`launched_model`）で照合し、記録がない場合は拒否する。
- C1 の工程指定に `weight` はなく、Selector では standard 扱い。親付きの独立した `POST /jobs` の light レビューについては [docs/19](19-selector.md) を参照。

### fix のセッション引き継ぎ（Issue #176）

fix は直前の implement / fix、design_fix は直前の design / design_fix の最後の `done` ジョブのセッションを引き継いで resume する。引き継ぐのは、そのセッションがモデルを指定した起動で始まっていて、エージェント・ホスト・モデルが同じ場合だけで、それ以外は新規起動になる。review と design_review が作る側のセッションを引き継ぐことはない（レビュアー自身の継続は次の節）。

codex の `exec resume` は `--model` がないとセッションのモデルではなく CLI 設定の既定モデルで実行する（codex 0.175.0 で確認）。そのため `session_source` が `captured` か `inherited` の codex の resume には `--model <job.Model>` を付ける。claude はセッションのモデルを保つので付けない。どちらも `captured` / `inherited` の resume では、テンプレートに書かれたモデル指定は取り除く（記録するモデルと実行するモデルを揃えるため）。

### レビュアーのセッション継続（Issue #207）

2ラウンド目以降の review は直前の `done` の review、design_review は直前の `done` の design_review のセッションを resume する（`session_source=inherited`）。初回は再試行を含めて新規起動。作る側と確かめる側、design_review と review の系列は交わらない。`chain resume` で作る新しい run の最初のレビューも新規起動になる。`steps.review` / `steps.design_review` の `"fresh_session": true` でその工程を毎回新規起動に戻せる（他の工程での指定と bool 以外は 400。省略と `false` は同じで、`definition_hash` も変わらない）。

引き継げなかった理由と、引き継いだあと新規起動になった理由は `jobs.session_fallback`（`GET /jobs/{id}` の `session_fallback`、空は省略）に残る。チェーンは止めない。

| 時点 | 値 |
|---|---|
| 工程の作成 | `agent_mismatch` / `model_mismatch` / `host_mismatch` / `no_session` / `launched_model_mismatch` / `resume_unsupported`（resume テンプレートか `resume_reject_prefix` がない） |
| 起動 | `endpoint_mismatch` / `account_unverifiable` / `reviewer_fresh_only`（起動時の工程照会失敗） / `resume_unsupported`（作成後に設定が変わった） / `account_mismatch` / `resume_rejected` / `launch_unverified` |
| 担当の変更 | `reassigned` |

「resume の失敗」は CLI がセッションを開けず作業前に拒否した場合を指し、同じ attempt の中で新規起動に切り替える。resume 開始後の異常終了（文脈長の超過など）は通常の工程失敗になる。

レビュー工程のジョブは、最後の attempt のセッション ID（回収できなければ空）と理由を保存できるまで完了しない。保存や、終了・中断時の工程・attempt の照会に失敗した間は claimed のまま次の巡回で再試行する（照会の失敗は、工程が分かるまで作る側のジョブも同じ）。

旧版の serve は `fresh_session` を 400 にするので、serve を先に更新してから指定する。

### 中断からの resume とセッションの束縛（Issue #177 段階5・6）

**サンプラーと `agent.session.cand`。** fenced な attempt の run.sh は、CLI を起動する直前に背景のサンプラーを起動し、セッション ID を見つけたら `attempts/<nonce>/agent.session.cand`（`<nonce> <UUID|->` の1行）に書いて終了する。CLI の終了コードと前景の動作は変わらない。

- agy: run.sh 起動後に始まり nonce（`QF_LAUNCH_NONCE`）を環境に持つプロセスのうち、argv[0] または argv[1] の basename がコマンド名（`agy`、host override の `command`）のものが開いている `<conversations>/<UUID>.db` を `/proc` から読む。ツール実行の子孫は nonce を継ぐが `.db` を開かず argv も違うので除外される。**最初に観測したスイープ**の UUID がちょうど1つならそれ、2つ以上（subagent の会話を同じスイープで初めて見た）なら `-`。subagent の会話は主会話の約3秒後に同じプロセスが開く（agy 1.5.30 の実地確認）。
- codex: `agent.log` の先頭 40 行の `session id:`。claude: `agent.start` より新しい transcript で `sessionId` と cwd が一致するもの（2つ以上なら `-`）。
- サンプラーは run.sh が終われば終了し、run.sh だけが kill された場合も、各スイープの前に run.sh の pid と start time を確かめて自分で終了する（上限 10 分）。stdout / stderr は `/dev/null`。`/proc` が無いホストと、`env -i` などで nonce が落ちる起動では空振りする（終了後の回収は動く）。
- 終了後の決定規則: agy は CLI 自身の報告（最終行 JSON の `conversation_id`）→ cand → `.db` 走査。報告と cand が食い違えば報告を採り、`agent.log` に `quota-fleet: session candidate … differs from reported …` を書く。codex / claude は従来の回収が `-` のときだけ cand を使う。fallback に入るときは cand を消してからサンプラーを起動し直す。
- 中断（run.sh ごと kill）で `agent.session` が無いとき、`CollectEvidence` は cand を読む（claim が一致し UUID のときだけ。`Evidence.SessionFromCandidate`）。`RequeueInterrupted` が `captured` として保存するので、次の attempt はそのセッションを resume する。

**エンドポイントとアカウントの束縛。** セッションは、記録した attempt の実行先とアカウントの指紋とともに保存される（`jobs.session_endpoint` / `session_account`、空は「比較しない」）。

- 実行先: `endpoint_fp` は `transport` / `ssh` / `os` / `workdir` の指紋（鍵などの認証情報は含まない）。保存された `session_endpoint` が現在の指紋と違えば fresh で計画し、attempt 行に `session_policy=endpoint_mismatch` を記録する（reviewer の fresh-only → endpoint → account の順）。
- アカウント: run.sh は `id -u`・`$HOME`・CLI の状態ディレクトリ（claude: `CLAUDE_CONFIG_DIR`、codex: `CODEX_HOME`、agy: conversations ディレクトリ）の物理パスから指紋 `qf_acct` を作り、`agent.launch` の4番目のフィールド（`acct=<hex>`、`sha256sum` が無ければ空）として記録する。resume の attempt は、記録されたアカウントと違えば resume を起動せずに fallback の fresh 起動へ進み（拒否ログは作らない）、attempt 行に `session_policy=account_mismatch` を記録する。判定は `launch_attempts.expected_account` との比較で、`jobs.session_account` の書き換え順序に依存しない。fallback の無い起動（`resume_reject_prefix` が空）は、アカウントが記録されていれば resume せず `account_unverifiable` で fresh にする。
- `agent.launch` の4フィールド形式は、段階4までの旧バイナリでは不正（`LaunchRecordInvalid`）として扱われ、その attempt のセッションと起動時モデルは信用されず消去される。ロールバック時の注意。
- 既知の制限: 同じパスのまま中身（ログイン先）だけを入れ替えたアカウントは検出しない（CLI の拒否と fallback に任せる）。endpoint 不一致の fresh が ID を回収できなければ古い `session_id` / `session_endpoint` が残り、次の attempt も fresh になる。サンプラーは、主会話を開く前（起動から約2秒）に中断された attempt と、10 分を超えて会話を開く CLI の cand を持たない。comm が同じまま argv の先頭2つにコマンド名を持たない形から持つ形へ exec するラッパーはサンプラーに見落とされる。

v2 では `chains.model_selection.mode: apply` のとき工程の `agent` を省略でき、登録時にサーバーがモデルを決める。任意の `weight` も指定できる（[28](28-chain-model-selection.md)）。

### プロジェクト（Issue #110）

定義のトップレベル `project` は全ジョブ工程に適用します。工程別の指定はありません。resume は元 run の値を引き継ぎます。上限に達した次工程は `project_budget` で hold され、run は `running` のままです（[29-project-budget.md](29-project-budget.md)）。

定義のトップレベルには任意の `project` と `priority` を書けます。全ジョブ工程と resume に引き継がれ、再送では定義の一致を求めます（[docs/29](29-project-scheduling.md)）。

## 3. 工程キーと予約接頭辞

- 工程のジョブ・保持の `request_id` は `chain:<run_id>:<seq>`。分岐名や round を含めないので、同じ seq に 2 つの工程はできない（`chain_steps` の主キー `(run_id, seq)` と `request_id` の UNIQUE）。
- `chain:` は予約。`POST /jobs` は 400、Store の `CreateJob`・`HoldJob`（CLI・MCP もここを通る）も `ErrInvalidInput`。起動時の移行で、チェーン外の `jobs` / `held_jobs` に `chain:` で始まるキーがあれば **起動を拒否**する。
- `integration:` で始まる run の `request_id` も予約で、`serve` の統合 run だけが使う（docs/30）。
- 工程を作るトランザクションの中で、同じキーが `jobs` にも `held_jobs` にも無いことを確かめてから挿入する（F12 の UNIQUE が別々の問題）。

## 4. 原子的な工程確定（`Store.AdvanceChain`）

Driver は 1 run について:

1. トランザクションの外で `LoadChainSnapshot`（run・現在工程・そのジョブ/保持・取り込み済み verdict）を読み、`chain.Decide` で分岐を仮決めする。次工程を作るなら雛形を展開し、`admission.Decide`（Selector→Gate、POST /jobs と同じ関数）を評価する。review の nonce（128 ビット）はここで作る。
2. `BEGIN IMMEDIATE` の中でスナップショットを読み直し、**指紋**（run の status・revision・current_seq・round、工程の job_id/held_id、ジョブの状態、保持の状態、verdict の `raw_sha256`）が手順 1 と一致し、同じ分岐関数が同じ結論を返すことを確かめる。一致しなければ何も書かない（`Skipped`。次のスイープで読み直す）。
3. 結果に応じて、次工程（`chain_steps(S+1)` + `jobs` 行〔queued、`parent_id` = 前工程、Outbox〕または `held_jobs` 行 + `gate_decisions`）とポインタ更新（`current_seq`・`round`・`revision+1`）、完了（`completed`）、停止（`stopped` + 通知行）、R10 の紐付けを書く。どれも `WHERE revision = R` 付き。

| 反例（v2 §4.3） | 固定したテスト |
|---|---|
| 2 つの実行が同じ完了を読み、片方は保持、片方は実ジョブを作る | `TestChainDoubleDriveCounterexamples/one execution holds, the other creates a job`（両方の順序。負けた側の行は無く、Launcher も claim できない。再起動後も工程は増えない） |
| 2 つの実行が異なる verdict を読む | `.../the verdict changes between read and commit`（照合で負け、次のスイープは DB の値で分岐）。`.../the verdict bytes change with the same verdict value` は分岐が同じで `raw_sha256` だけが変わる場合で、指紋の照合だけを外すと落ちる |
| ポインタだけ進んで工程が欠落する | `.../a failure inside the transaction leaves neither pointer nor step`（同じキーの保持行を割り込ませると、ポインタも工程もジョブも残らない。行を消すと収束） |
| cancel の後に古い実行が進める | `.../cancel between read and commit` |
| 初回作成で run だけ・ジョブだけが残る | `.../initial registration is one transaction and idempotent` |
| 書き込みの途中（ジョブ/保持・Outbox・Gate 記録・工程履歴の後、ポインタ更新の後、停止と通知行の後、解放のリンク後、初回作成の後）で失敗する | `TestChainFaultAfterWritesRollsBackEverything`（`Store.SetChainFaultHookForTest` で各点にエラーを注入し、全テーブルの件数と run の行が注入前と一致すること、フックを外すと収束することを確認） |
| 2 つのプロセス（別々の書き込み接続）が同じ run を駆動する | `TestChainDoubleDriveTwoConnections`（同じ DB ファイルに 2 つの Store を開き、片方の読み取りとコミットの間に他方を割り込ませる決定的な順序と、15 回の同時実行。seq 2 の工程・ジョブ・Outbox がそれぞれ 1 行） |

指紋の照合とトランザクション内の再判定は二重の歯止めで、片方だけを外しても上の多くの反例は他方で止まる。両方を外すと保持/実ジョブの二重駆動と verdict の反例が落ちることを確認した。

## 5. 保持の解放と取消（`Store.ReleaseHeld` ほか）

- GateChecker の定期解放と `POST /gate/held/{id}/release` は、判定（トランザクション外）の後に `ReleaseHeld` を呼ぶ。中で held が `held` であること、チェーンなら run が running で現在工程がこの保持であることを照合し、ジョブ挿入（または同じ `request_id` の既存ジョブの採用）・`released`・`chain_steps.job_id`・`revision+1`・`gate_decisions` を 1 トランザクションで書く。**チェーン外の保持もこの経路になった**（`CreateJob` と `MarkHeldReleased` が別トランザクションだった F7' を解消）。
- run が終端なら保持を `cancelled`（`cancel_reason = 'chain <status>'`）にしてジョブは作らない。
- 親が無い・終端・入力不正などの**恒久的な**エラーは held の `last_error` に記録し、チェーンなら同じトランザクションで `stopped: release_failed` と通知行を書く。枠待ち（not releasable）は `ReleaseHeld` に来ないので区別される。一時的な DB エラーはロールバックし、チェーン外の保持では従来どおり `last_error` に記録、チェーンの保持では記録しない（`last_error` は R9 で「恒久」と解釈するため）。
- `CheckOnce` はキーセットで全ページを巡回する（先頭 200 件が枯渇で残っても後ろを判定する）。
- `POST /chains/{id}/cancel`: run を `cancelled`。現在工程が held なら `cancelled`（`chain cancelled`）、draft/queued/waiting のジョブなら既存の `Cancel` と同じ書き込み（波及を含む）。解放済みで `chain_steps.job_id` がまだ NULL（R10 の状態）なら、解放先のジョブを同じ扱いにし、同じトランザクションでそのジョブを工程に紐付ける（`chain_steps.job_id` と `jobs.chain_run_id`・`chain_seq`、`CancelChainRunResult.LinkedJobID`）。取消時に claimed だった未所属ジョブも、これで後の `Reset` が終端 run の工程として claimed → cancelled にし、queued に戻らない。対象のジョブと保持は §6 の所属検証を通ったものだけで、通らなければ触らない（`CancelChainRunResult.Inconsistency`）。別 run・別 seq の保持（`held_jobs.chain_run_id`・`chain_seq` の不一致）は held でも cancelled にしない。**claimed のジョブは止めず**、応答の `running_job_id` と `warning` で知らせる。冪等（既に cancelled なら 200 と `already_cancelled: true`）。operate、または run を登録したトークンに許可。
- `DELETE /gate/held/{id}`: `cancel_reason` は本文の理由（#31 と同じく前後の空白を除き上限で切る。なければ空）。チェーンの現在工程なら同じトランザクションで `stopped: step_cancelled`（`stop_detail` は `held <id> cancelled via gate API[: <理由>]`）と通知行。
- `POST /jobs/{id}/requeue` はチェーンのジョブに **409**（`chain-managed job; register a new chain run`）。worker の complete/fail などは従来どおり。
- `Store.Reset`（Reconciler の自動 reset と `POST /jobs/{id}/reset`）は、run が running ならチェーンのジョブも従来どおり queued に戻す。run が終端（cancelled / stopped / completed）なら、**同じトランザクションで claimed → cancelled** にし（`last_error = chain run is <status>; not reset to queued`）、再び claim できる状態にしない。Reconciler はこの場合 `stale_claimed_cancelled` を報告する（`TestChainResetAfterCancelDoesNotRequeue`）。

`TestChainReleaseHeldVersusCancel` が「取消が先」「解放が先」「同時実行 25 回（不変条件: cancelled の run に生きたジョブが残らない）」「claim 済みを止めない」「DELETE /gate/held」「停止済み run の保持の解放」「恒久エラーと枠待ちの区別」を、`TestGateCheckerCheckOnceWalksAllPages` が 200 件超の巡回を固定する。

## 6. 定期スイープ（`ChainDriver.SweepOnce`）

起動直後に 1 回、その後 `chains.sweep_interval`（既定は `runtime.shepherd_interval`）ごと。`status = 'running'` の run を `(created_at, id)` のキーセットで 200 件ずつ全ページ巡回し、`next_check_at` が未来の run は飛ばす。1 run のエラーは記録して `next_check_at` を指数的に延ばし（上限 30 分）、他の run は止めない。

| # | 現在工程の実体 | 動作 |
|---|---|---|
| R1 | ジョブ queued / claimed / waiting / draft | 待つ。工程の作成から `chains.stall_after`（既定 24h）を超えたら `chain_stalled` を revision ごとに 1 回報告（停止しない） |
| R2 | done、implement / fix | review を作る（`stop_on_unchanged_fix` の fix は下の「fix の head の観測」を参照） |
| R3 | done、review、verdict captured | `ok_to_merge` → publish、`changes_needed` → fix または `max_rounds_exceeded` |
| R4 | done、review、verdict が missing / invalid / unavailable / 行なし / 別工程のもの | `verdict_unavailable` |
| R5 | done、publish | `completed`（`chain_completed` を通知） |
| R6 | failed | `step_failed`（自動リトライなし） |
| R7 | cancelled | `step_cancelled` |
| R8 | 保持 held、`last_error` なし | 待つ（R1 と同じ停滞報告） |
| R9 | 保持 held、`last_error` あり | `release_failed` |
| R10 | 保持 released で `chain_steps.job_id` が NULL | 解放先のジョブが存在し、保持と同じ `request_id` で、所属が未設定またはこの run・seq なら紐付ける。欠損・所属不一致は `internal_inconsistency` |
| R11 | 保持 cancelled | `step_cancelled` |
| R12 | 工程なし／job_id と held_id が両方 NULL／参照先なし／所属不一致 | `internal_inconsistency` |
| T1 | 終端の run の保持が `held` のまま | `cancelled`（`chain <status>`） |
| T2 | 未送信の通知 | 送る（§8） |

v2 の設計開始では、design の完了で round 0 の design_review を作る。設計レビューの
`approved` で implement に進む。`changes_needed` は定義と残りラウンドに応じて
design_fix を作るか停止する（§14）。design_fix の完了で同じ round の design_review
を作る。設計レビューの判定が欠損・不正なら `verdict_unavailable` で停止する。

### fix の head の観測（`stop_on_unchanged_fix`、Issue #172）

v2 の定義に `stop_on_unchanged_fix: true` がある run は、fix の完了後、branch の head がレビュー済み commit のままなら再レビューを作らず `stopped: fix_no_change` にする。分岐関数は DB だけを読むので、Driver が観測して `chain_fix_heads` に確定し、確定まで待つ。

- `state_target` あり: state check が branch と PR に照合した fix の head（`chain_state_heads`）を使う。
- `state_target` なし: `chains.publish` の App の読み取り専用 token（`pull_requests`・`contents`・`metadata` の read）で、PR の `headRefOid` と branch ref を 1 回の GraphQL で読む。どちらかがレビュー済み commit と違えば即「変更あり」。両方一致は、`chains.fix_head_settle`（既定 60s）以降の観測が 2 回続けて一致した場合だけ「変更なし」にする。
- 観測失敗は 30 秒後に再試行し、`chains.fix_head_timeout`（既定 10m）を過ぎたら `unavailable`。App が未設定、または PR の head branch が `worktree_spec.branch` と違う場合は待たずに `unavailable`。1 回の観測は 10 秒で打ち切る。

| 確定した head | fix 報告の申告 | 動作 |
|---|---|---|
| 変更なし（比較対象と head がレビュー済み commit と一致） | 任意 | `fix_no_change` |
| 変更あり、または記録が整合しない | 任意 | review を作る |
| `unavailable` | `no_change` | `fix_no_change`（head 未検証） |
| `unavailable` | なし | review を作る |

申告は `.qf-chain/<run_id>/<round>-fix.md` の先頭行の `qf-fix-outcome: no_change`。直前のレビューを特定できない場合は従来どおり review を作る。

### 非収束の早期停止（`convergence_guard`、Issue #120）

```json
"convergence_guard": {"mode": "record", "unresolved_streak": 2}
```

v2 の定義の任意キー。`mode`（必須）は `record`（判定を保存するだけで進行は変えない）か `stop`（次の工程を作らず `stopped: non_convergence`）。`unresolved_streak` は省略時 2、範囲 2〜10。未知キー・`null`・範囲外・v1・`stop_on_unchanged_fix: true` のない定義は 400。省略した定義は `definition_hash`・指示文・verdict の検証・GitHub への要求が変わらない。判定は DB の値だけで行い、design_review ↔ design_fix は対象外。

| 規則 | 判定する時点 | 条件 |
|---|---|---|
| `unresolved_streak` | review 完了（`changes_needed`） | 同じ指摘 ID が、異なる commit のレビューで連続 N 回未解消（初出は数えない） |
| `tree_repeat` | fix 完了（head が動いた場合） | fix 後の git tree が、この run で `changes_needed` になったレビュー対象（再開 run では直前のレビューも）の tree と一致 |

`max_rounds` と同時に成立した場合は `max_rounds_exceeded` を優先し、判定は `superseded` として残す。N=2 が成立する最短は 3 回目のレビューなので、`unresolved_streak` で工程が減るのは `max_rounds` が 4 以上の run。

**指摘 ID**。guard のある run だけ `qf.review-verdict/2` に任意キー `finding_ids`（`r<初出ラウンド>-<番号>`、重複なし、最大 32 件）を受け付ける。レビュー報告 `<round>-review.md` の `## Finding IDs` 節に `- r1-2: 要約` の形で全 ID を 1 回ずつ書く。欠損・形式不正・報告との不一致では verdict は有効のまま ID が「不明」になり、連続は切れる。次の review には `{{prev_review.finding_ids}}`・`{{prev_review.report_path}}`・`{{prev_review.report_sha256}}` を渡す（3 つ揃うか、すべて `null`。別の run のレビューは `null`）。同じ commit の連続するレビューは 1 回と数える。以前からある ID が直前になければ再発（`reopened`、連続数 0）、未来のラウンドや履歴にない ID が 1 つでもあれば、そのレビューの ID 全体が不明になる。標準テンプレートの指示は `scripts/register_chain_v2.py --convergence-guard record|stop`（既定 `off`）で付く。

**tree の観測**。`chain_fix_heads` の「変更あり」は開始の合図にだけ使う。publish App の読み取り専用 token で、branch ref（その commit の tree）・PR の `headRefOid`・比較対象の tree を 1 回の GraphQL で読み、ref と PR が同じ SHA（`state_target` ありでは検査済み head とも一致）の場合だけ有効にする。

- `record` は 1 回だけ観測し、有効でなければ `unavailable`。
- `stop` は、一致なしなら 1 回で `distinct`。一致は、`state_target` ありなら 1 回、なしなら `fix_head_settle` 以降に同じ SHA で 2 回続けて確定する。無効な観測は確認を破棄して 30 秒後に再試行し、`fix_head_timeout` を過ぎて 3 回以上観測しても確定しなければ `unavailable`。
- App 未設定、head branch の不一致、head の観測が `unavailable`、一致がないまま比較対象の一部が読めない場合も `unavailable`。`unavailable` は成立とみなさず review に進む。
- 観測は `chain_fix_trees` の世代番号で権利を取ってから読み、同じ世代でだけ保存する。複数の Driver や再起動で、古い応答や途切れた確認が確定に使われることはない。

`kind` は直前のレビューと一致すれば `empty_change`、それより前なら `state_repeat`。CI を再実行するためだけの空 commit も成立する。

**記録と表示**。評価 1 回ごとに `chain_convergence_checks` に `result`（`clear`/`match`/`unavailable`）と `action`（`none`/`recorded`/`stopped`/`superseded`）を、工程の確定と同じトランザクションで書く。`GET /chains/{id}`（`chain show`、MCP `get_chain`）の `convergence_checks` に出る。停止時は `outcome=decision_required`、`round_limit.cause=non_convergence`、`round_limit.convergence` に規則・数値・根拠を入れる。`record` の成立は通知しない。

**導入**。serve を先に更新し、新規チェーンを `record` で登録して比べる。`match` の後に `ok_to_merge` になれば誤検知、上限や人の打ち切りで終われば妥当とする。規則ごとに評価 20 回以上かつ誤検知 0 を目安に、run 単位で `stop` を指定する。ロールバック前には guard 付きの running の run を終わらせる（旧版は `finding_ids` を未知キーとして拒否し、`non_convergence` で停止済みの run は `failed` と表示して再開できない）。

```sql
-- match を含む run の結末。tree_repeat は、次の review が記録した head を見ていない行を除く。
SELECT c.run_id, c.seq, c.rule, c.action, r.status, r.stop_reason
FROM chain_convergence_checks c JOIN chain_runs r ON r.id = c.run_id
WHERE c.result = 'match' AND (c.rule <> 'tree_repeat' OR NOT EXISTS (
  SELECT 1 FROM chain_steps s JOIN chain_artifacts a ON a.job_id = s.job_id
  WHERE s.run_id = c.run_id AND s.seq = c.seq + 1
    AND a.reviewed_commit <> json_extract(c.evidence_json, '$.head_sha')));
-- 規則ごとの評価回数（unavailable は分母に含めない）。
SELECT rule, result, count(*) FROM chain_convergence_checks GROUP BY rule, result;
```

スイープの最後に `meta.chain_driver_last_sweep_at` を書く。`GET /status` の `chains` に run の件数・最終スイープ時刻・`driver_stale`（`3 × sweep_interval` 超）・未送信通知の件数と最古を出す。Reconciler は running の run があるのに最終スイープが `3 × sweep_interval` より古ければ `chain_driver_stale` を報告する（最終スイープ値ごとに 1 回）。

所属検証（`ChainSnapshot.OwnershipProblem`）は分岐関数・R10 の書き込み・取消が共有する。工程の保持自体が `chain_run_id`・`chain_seq` でこの run・seq に属すること（`HeldOwnershipProblem`、保持の状態によらず最初に確認する。別 run の未解放保持を正常な待機として扱わず、別 run の解放済み保持を経由した R10 の紐付けもしない）。工程のジョブは `chain_run_id`・`chain_seq` がこの run・seq であること。job_id と held_id を両方持つ工程（通常の解放後）は、保持が存在し `released` で `released_job_id` が工程のジョブと一致すること。R10 は上の表のとおり。

固定したテスト: `TestDecideRepairTable`（分岐関数の全行と所属検証）、`TestChainOwnershipOfReleasedJobs`（実 DB で R10 の他 run のジョブ・欠損ジョブ・保持と工程の食い違い・R10 状態での取消）、`TestChainCancelR10ClaimedThenReset`（R10 の未所属ジョブを claim → run 取消 → reset で cancelled になり再 claim されない）、`TestChainHeldOwnership`（別 run の保持を指す工程で Driver が停止、取消が他 run の保持・解放先ジョブを更新しない）、`TestChainSweepRepairTable`（実 DB で R1〜R12・T1・T2）、`TestChainSweepIsolatesBrokenRun`、`TestReconcilerReportsStaleChainDriver`。

## 7. verdict ファイル V1

1. review 工程を作るとき nonce を `chain_steps.verdict_nonce` に保存し、`{{verdict.path}}` = `.qf-chain/<run_id>/<seq>/verdict.json`（workdir からの相対パス、工程ごとに別）と `{{verdict.nonce}}` を instructions に展開する。
2. レビュアーは `{"schema":"qf.review-verdict/1","run_id":"…","seq":N,"nonce":"…","verdict":"ok_to_merge|changes_needed","reviewed_commit":"<40桁の小文字16進>"}` を書く。
3. **Shepherd** が受け入れ条件の評価に合格した後、同じ FileAccess で読む（`chain_run_id` を持つ review 工程だけ）。パスはサーバーが決めた相対パスで、途中のディレクトリを含めてシンボリックリンク（Windows は reparse point）を通らない通常ファイル・4 KiB 以下であること。検査と読み取りは `adapter.NoFollowReader.ReadFileNoFollow` の 1 操作で、リンク検査 → ファイルを開く（Unix は `O_NOFOLLOW|O_NONBLOCK`）→ 開いたまま経路を再検査 → 開いたファイルとパスが同じファイル（`os.SameFile`）であることを確認 → 開いたファイルから最大 4 KiB + 1 バイトだけ読む。途中で変わった場合は `invalid`（`changed while it was being read`）。リモートでも open 自体に制約をかける。**検査の範囲**: どの実装でも workdir 自体は信頼済みの起点とし、検査するのは workdir より下の各要素（途中のディレクトリと最終ファイル）。workdir のパスはオペレーターが設定する値（ホスト設定・チェーン定義の `workspace.workdir`）で、エージェントが書くのはその下だけ。workdir 自体やその祖先がリンク（Windows は symbolic link・junction）なら、ローカル（`lstatChain` は workdir の下から検査）・Linux（`cd` で解決）・Windows（`FILE_FLAG_OPEN_REPARSE_POINT` なしで開く）のいずれもそのまま辿る。Linux はシェル 1 コマンドで、途中のディレクトリへ `[ -L ]` 確認の後 `cd -P` で入り、`env pwd -P` が期待する物理パスであることを確かめて読み取り元のディレクトリを cwd として固定する。最終要素は python3（無ければ perl）の 1 プロセスが 1 つの FD で処理する。名前を lstat して通常ファイルであることを確かめ、`O_RDONLY|O_NOFOLLOW|O_NONBLOCK` で開く（検査後にリンクへ差し替えられても open が拒否し、FIFO へ差し替えられても open で待たない）。**読む前に**その FD を fstat し、通常ファイルで device・inode が lstat と同じことを確かめる。同じ FD から最大 4 KiB + 1 バイトをメモリへ読み、読み取り後に FD の fstat（mode・links・size・mtime・ctime。改名して戻すと ctime が変わる）が変わっていないこと、名前の lstat が同じ device・inode の通常ファイルであること、cwd が期待する物理パスのままであることを確かめる。ファイルの内容は全検査を通った後にだけ出力し、どこかで失敗すれば `CHANGED` だけを返す（検査に通らないファイルのバイトは出力しない）。python3 も perl もないホストでは、検査なしで読むことはせず exit 5 でエラーにする。Windows は C#（Add-Type）から `CreateFileW` を直接呼ぶ。workdir と途中のディレクトリは `FILE_SHARE_DELETE`・`FILE_SHARE_WRITE` なしで開いたまま保持する（改名・削除・差し替えを拒否）。workdir より下の各要素（途中のディレクトリとファイル）は `FILE_FLAG_OPEN_REPARSE_POINT` で開いて reparse point でないことを確かめる。workdir 自体は上記のとおり起点として扱い、この検査の対象外。ファイルも `FILE_FLAG_OPEN_REPARSE_POINT`・`FILE_SHARE_READ` だけで開き、ディレクトリ・reparse point でなく `GetFileType` がディスクファイルであることを確かめてからハンドルで上限付きで読む。読み取り後にパスを開き直し、ボリュームシリアル番号とファイル ID がハンドルと一致することを確かめる。JSON は値 1 つ・末尾データなし・キーの重複なし・未知キーなし・必須の 6 キーすべて、`run_id`・`seq`・`nonce` が工程と一致、`verdict` は 2 値、`reviewed_commit` は 40 桁。
4. 結果（`captured` / `missing` / `invalid` / `unavailable`）を `chain_artifacts` に `Complete` と**同じトランザクション**で書く（`CompleteWithArtifact`）。不合格で failed になるときは取り込まない（R6）。ホストに届かない等の一時エラーは評価エラーと同じ回数（`evaluator.max_eval_retries`）だけ再試行し、尽きたら `unavailable`。Adapter が FileAccess を持たない（mock）なら `unavailable`。
5. Driver は `chain_artifacts` だけを読み、ワーカーのファイルは読まない。

`TestParseVerdict` と `TestChainVerdictCapture` が「前ラウンドのファイルだけがある（missing）」「前ラウンドのファイルを今回のパスに複製（seq・nonce 不一致で invalid）」「seq だけ書き換えた複製（nonce 不一致）」「書きかけ」「キー重複」「未知キー・未知の値」「末尾データ」「4 KiB 超」「シンボリックリンク（ファイル・親ディレクトリ）」「ディレクトリ」（`TestReadFileNoFollowLocal` が「検査と open の間にリンクへ差し替え」「親をリンクにして open 後に戻す」「open 後に別ファイルへ置換」「FIFO」「読み取り上限」を、`TestLinuxNoFollowReadCommand` が Linux 用のシェルコマンドをローカルの sh で実行して通常・上限超過・欠損・リンクを固定し、`TestLinuxNoFollowReadRaces` が同じコマンドの検査と open の間・読み取り後に差し替えを注入して「FIFO へ差し替え（待たない）」「FIFO へ差し替えて元へ改名で戻す」「リンクへ差し替え」「別ファイルへ改名で差し替えて戻す」「読み取り中に改名して戻す」「親をリンクにして戻す（固定したディレクトリを読む）」「親をリンクのまま残す」「改行・NUL を含むデータ」を固定する。`TestWindowsNoFollowReadScript` は PowerShell の組み立て（二重引用符なし・長さ・フラグ・ID 比較）を確認する）「ホスト不通」「FileAccess なし」「手動 complete（R4）」「done の後の書き換えと再起動で判断が変わらない」を固定する。

`reviewed_commit` は publish・fix に `{{verdict.reviewed_commit}}` として渡すだけで、head との一致確認は工程側（指示と受け入れ条件）の責務（§15-3 決定どおり）。

### 7.1 レビューの残論点（Issue #153）

設計・実装レビューの verdict に `unresolved_findings` を追加できる。最終レビューで解消を求める項目を、最大 8 件、各 240 UTF-8 バイト以内の短い文字列で記録する。件数や項目長の制限を満たせない場合や、JSON 全体が 4 KiB を超える場合は欄を省略し、人が読めるレビュー報告への参照を残す。全体が有効な JSON で 4 KiB 以内なら、この欄の欠損や不正だけでは verdict を無効にしない。`changes_needed` の空配列も残論点は不明とする。同じ SHA の verdict を再利用するときは、前回の構造化された残論点も引き継ぐ。

`unresolved_findings` を受け付けるサーバーを先に展開し、その後でレビュー用テンプレートを更新する。旧版へロールバックする際はテンプレートも戻す。すでに新しいテンプレートを保存した run も確認する。

## 8. 停止と通知

- 停止・完了・明示取消は、その状態を書く同じトランザクションで `chain_notifications(run_id, revision, kind)` を挿入する。停滞報告も同じ表（`chain_stalled`、revision ごとに 1 回）。
- スイープ（T2）が `Notifier` の `Report` に `event_id = chain:<run_id>:<revision>:<kind>`、`chain_run_id`、`payload` を付けて送り、**送信が成功してから** `sent_at` をコミットする。送信後・コミット前に止まれば次のスイープで再送する（at-least-once、重複は `event_id` で除く）。
- 送信の成否を返すため `CheckedReporter`（`ReportChecked`）を追加した。`WebhookNotifier.Report` は従来どおり失敗を飲み込むが、`ReportChecked` はリトライ後の最終エラーを返す。失敗は `attempts`・`last_error`・`next_attempt_at`（指数、上限 1 時間）に記録する。
- `RecordReconcilerDedup` は使わない。
- 停止理由: `verdict_unavailable`、`design_changes_needed`、`step_failed`、`step_cancelled`、`max_rounds_exceeded`、`fix_no_change`、`non_convergence`、`step_budget_exceeded`、`release_failed`、`admission_rejected`、`internal_inconsistency`、publish 直前の機密文字列スキャンの `secret_detected`・`secret_scan_incomplete`（[docs/28](28-secret-scan.md)、`outcome=decision_required`、`round_limit` ではなく `secret_scan` を返す）。取消は `cancelled` で区別する。

- 正常完了は `chain_completed`、通常の失敗とラウンド上限到達は `chain_stopped`、明示取消は `chain_cancelled` で通知する。publish 取消後の外部反映は `chain_publish_cancel_outcome` で続報する。承認待ちは `chain_approval_requested`（[docs/29](29-chain-approval.md)）。
- 上限到達の `round_limit` には停止 seq の captured artifact に基づく最終 verdict、残論点、照合用の digest と resume 手順を載せる。通知は `decision_at_stop=pending` を保存し、遅延配信・再送でも停止時点の情報を伝える。
- `fix_no_change` も `outcome=decision_required` で、`round_limit.cause=fix_no_change` になる（上限到達は `max_rounds`）。`step`・`seq`・`job_id` は止まった fix 工程、`fix_round`・`fix_head_sha`・`fix_head_source` はその head、`review_run_id`・`review_seq`・`review_job_id` と verdict・残論点・報告は根拠のレビューを指す。`rounds_completed` は出さない。古い通知の payload と EventID は保存した値を使う。

## 9. API・CLI・設定

| エンドポイント | スコープ | 内容 |
|---|---|---|
| `POST /chains` | register | §2。201（作成）/ 200（同一の再登録）/ 400 / 409。`require_definition_version=2` を指定すると v2 のみ受理 |
| `GET /chains` | read | `status`・`scope`・`limit`・`cursor`（`<created_at>|<id>`、新しい順）。`include_current_step=true` で現在工程を同じ読み取り時点の値として追加 |
| `GET /chains/{id}` | read | run、全工程（job/held の状態、`decided_branch`、取り込んだ verdict）、通知の送信状態。PR の結末を追跡していれば `pr_outcome`（[docs/29](29-review-outcomes.md)） |
| `GET /review-outcomes` | read | レビュー判定と PR の結末の集計（[docs/29](29-review-outcomes.md)） |
| `POST /chains/{id}/cancel` | operate または登録トークン | §5 |
| `POST /chains/{id}/resume` | register + publish、かつ operate または登録トークン | §15 |
| `POST /chains/{id}/approval` | approve（登録者以外） | [承認工程](29-chain-approval.md) |

- `GET /jobs/{id}`・`GET /jobs` に `chain_run_id`・`chain_seq`、`GET /gate/held` に `chain_run_id`・`chain_seq`・`cancel_reason`（いずれも未設定なら出さない）。
- CLI（HTTP の薄い層。`$QUOTA_FLEET_TOKEN`、`$QUOTA_FLEET_API_URL` または `--url`）: `quota-fleet chain create -f def.yaml`、`chain list`、`chain show <id>`、`chain cancel <id> [--reason]`。YAML は JSON に変換して送る。
- `fleet.yaml`:

```yaml
chains:
  sweep_interval: 5s      # 既定: runtime.shepherd_interval
  stall_after: 24h        # 既定 24h。報告のみ
  max_rounds_cap: 10      # 既定 10（1〜100）
  fix_head_settle: 60s    # fix 後の「変更なし」を確定するまでの待ち。fix_head_timeout より短くする
  fix_head_timeout: 10m   # head の観測失敗を打ち切る時間
```

一覧・詳細の `outcome` は `running`、`completed`、`failed`、`cancelled`、`decision_required` のいずれか。上限到達と変更なしの fix は `status=stopped` と `stop_reason`（`max_rounds_exceeded` / `fix_no_change`）を保持し、`outcome=decision_required` を返す。現在の判断待ちは `chain list --status stopped` から `outcome=decision_required` かつ `decision=pending` の行を確認する。resume 後は元 run の `decision=resumed` と `decision_resumed_run_id` が後継を示す。`chain show <run-id>` の `round_limit` は停止時点の履歴で、後継 run からは `resume_provenance` で元 run を辿れる。「resume しない」という判断の記録は本件の範囲外。

## 10. admission の切り出し（`internal/admission`）

`POST /jobs` の Selector（docs/19）と Gate（docs/03）の判定を、書き込みをしない `Admission` に移した。`Decide` = `Prepare`（role/weight 検証・プール解決・Selector・effort 検証）+ `Gate`（off: create、dry-run: create + would-* 記録、enforce: 保持 or 選ばれたプールで create）。Driver は `Decide` を、`POST /jobs` は間に effort のホスト確認（docs/21 §3）を挟むため `ValidateRequest`→`Select`→`Gate` を個別に呼ぶ。判定の関数は同じで、`POST /jobs` の既存テスト（Selector・Gate・effort）は変更なしで通る。

## 11. v2 からの差分・実装で決めたこと

- スイープのキーセットは `(created_at, id)`（v2 は `(updated_at, id)`）。巡回中に `updated_at` が変わっても取りこぼし・重複が起きないため。
- review の nonce は Driver が admission の前に作り、確定トランザクションで保存する（v2 は「トランザクションの中で」）。コミットされなかった実行の nonce はどこにも残らないので、意味は同じ。
- `chain_completed` の通知行を完了時にも書く（v2 は停止時のみ明記）。
- `chain_runs.check_failures` を追加（`next_check_at` の指数バックオフ用）。
- `held_jobs.cancel_reason` は Issue #30 の列を使う前提だったが、main に未導入のため本変更で追加した（同名・同型。#30 側とは列追加が冪等なので衝突しない）。
- 停滞の起点は工程の `created_at`。
- review / design_review の工程は、Chain Driver が引き継いだセッション（`session_source=inherited`、§2）以外の `session_id` を持っていても新規セッションで起動する（Issue #177 / #207）。起動時に強制し、`launch_attempts.session_policy=reviewer_fresh_only` を記録する。回収した ID は `jobs.session_id` と `launch_attempts.session_id` に入る。`POST /jobs` は、作成したジョブがその工程で `session_id` を持つとき、応答の `warnings` に `session_id ignored for reviewer step` を入れて 201 を返す（`POST /jobs` はチェーン工程を作れないため、この警告は工程の ID を持つジョブがこの経路で返る場合の防御）。
- 各 attempt のログは `.fleet/runs/<job_id>/attempts/<nonce>/agent.log`（Linux）。`agent.retry-<n>.log` は Windows のみ。起動のフェンシングと `job resolve-stopped` は [docs/24-host-gate.md](24-host-gate.md)。
- **未実装**: 通知の Web Push 送出（ファイル / Webhook の Notifier のみ）、UI のチェーン表示。

### MCP からのチェーン操作

- `create_chain(definition)` は v2 定義を受け取る。[§13](#13-v2-の-publish) の専用トークン（register＋publish）と publish App を導入した repo を使い、再送時は同じ `definition.request_id` を渡す。最初の工程が held でも登録成功として返る。
- `get_chain(id)` と `list_chains` には read が必要。一覧は status・scope・cursor・limit を指定できる。現在工程の job／held と保存済みの publish 照合結果を返す。ページごとに観測時点が異なる。一覧は保存された `(created_at, id)` の降順で、同じ秒の整数秒と小数秒を含む場合は SQLite の文字列比較に従う。長文のプレビューは `fields_truncated` に記録し、`has_more` が true の間は同じフィルタと `next_cursor` で続ける。詳細が MCP のサイズ上限を超える場合は `GET /chains/{id}` から取得する。
- `cancel_chain(id, reason)` には operate または登録時と同じ名前のトークンが必要。claimed ジョブや送信予定が確定した publish が続行し得る場合は警告を返す。
- 登録や取消で応答がタイムアウトした場合は、同じキーまたは ID で再送するか、read で状態を照会する。停止 run の再開は [§15 の JSON API](#15-停止した-run-からの再開post-chainsidresumeissue-104) を使う。publish は PR の Ready for review 化まで。

## 12. 未検証事項

- Linux リモート用の `ReadFileNoFollow` のコマンドはローカルの sh（dash・bash）で、最終要素の読み取りを python3（3.14）と perl（5.40）のそれぞれに固定して、差し替えの注入を含めて実行した。SSH 越しの実ホストでは動かしていない。python3 も perl もないホスト（BusyBox だけの最小環境など）では verdict を読めず（exit 5）、工程は `verdict_unavailable` で停止する。perl に Time::HiRes がない場合（Debian 系で perl-base だけのとき）、読み取り後の mtime・ctime 比較は秒単位になる。Windows の C#・PowerShell は組み立てのみ確認し、実ホストでのコンパイル・実行は未確認。
- 実エージェントを使ったチェーンの実運用（v2 §14 の 4）は未実施。
- Webhook 失敗時の再送は `CheckedReporter` を返すテスト用 Notifier で確認した。実 Webhook 受け手での重複排除は未確認。

## 13. v2 の publish

`definition_version: 2` の最終工程は、GitHub.com の PR を Ready for review にする `gh_pr_ready`。既存の v1 は `definition_version` を省略するか `1` とし、publish もジョブとして登録する。v2 ではトップレベルに `publish_repo: owner/repo` を指定し、`steps.publish` を次の形にする。implement・review・fix と workspace は従来の雛形を使う。

```yaml
definition_version: 2
publish_repo: owner/repo
steps:
  publish:
    action: gh_pr_ready
```

- implement の指示には `{{publish_target.path}}` と `{{publish_target.nonce}}` が必要。PR を作成したら、そのパスに `{"schema":"qf.publish-target/1","run_id":"…","seq":…,"nonce":"…","pr":17}` を書く。run ID と工程番号は `{{run.id}}` と `{{step.seq}}` で展開できる。Shepherd は通常の受け入れ条件に合格した後に読み、ジョブ完了と同時に PR 番号を DB に保存する。番号は fix を挟んでも固定される。欠損・不正・手動 complete は `publish_target_unavailable` で停止する。
- review の指示には既存の `{{verdict.path}}`・`{{verdict.nonce}}` に加えて、`{{publish.repo}}`・`{{publish.pr}}` が必要。レビュー対象の PR とコミットを確かめ、§7 の verdict に `repo`・`pr` を追加して `schema` を `qf.review-verdict/2` にする。保存済みの `ok_to_merge` が確定済みの repo と PR に一致すると publish に進む。
- serve は GitHub API だけで repository ID・PR・OPEN・head SHA を照合する。Draft なら送信予定を DB に記録して一度だけ Ready 化を要求し、事後照合する。先に取り消された場合は送信を止める。送信予定の確定後に取消や再起動が起きた場合は読み取りで照合する。成功応答の後に Draft が観測された場合は `publish_target_changed` で停止する。API は期待 SHA を更新条件として受け取らないため、競合の検出は事前・事後の観測範囲に限られる。［[GitHub GraphQL の入力仕様](https://docs.github.com/en/graphql/reference/pulls#markpullrequestreadyforreviewinput)］
- `chain show` の publish 工程に状態・期待 SHA・観測 SHA・理由を表示する。取消後の Ready 化または結果不明は、取消済みの状態を保ったまま `chain_publish_cancel_outcome` で通知する。

- Ready 化の前に PR の差分・履歴・本文の機密文字列を検査する（[docs/28](28-secret-scan.md)）。

### PR 本文の head 照合（Issue #173）

`steps.publish` に `require_body_head: true`（JSON の bool。省略時は `false`、v2 publish 専用）を指定すると、Ready 化の前に PR 本文を照合する。標準テンプレートは有効にする。`false` と省略は同じ定義として扱い、既存定義の `definition_hash` は変わらない。

- 本文の末尾空白を除いた最後の非空行が `<!-- qf-pr-body-head: <40 桁の小文字 hex> -->` で、値が期待 SHA（`ok_to_merge` の `reviewed_commit`）と一致することを求める。値には `pending`（未確定）も書ける。末尾以外の位置にあるマーカーは読まない。
- 不一致なら Ready 化 API を呼ばず、`publish_precondition_failed` / `pr_body_stale` で停止する。すでに Ready の PR も同じ。`chain show` の publish 行に `require_body_head` と `observed_body_head`（SHA、`pending`、`missing`）が出て、通知の detail に `body_head=` が付く。
- 保証するのは「review がその SHA に対して本文を最終化した」という申告があることまでで、本文の内容が正しいことは証明しない。照合は送信予定の確定前だけで、その後の本文変更は検出しない。

`pr_body_stale` からの回復手順は PR の状態で分かれる。

1. **Draft のまま**: `quota-fleet chain resume <run> --request-id <新しいID>`（review から）。新しい review が本文を最終化する。手で直す場合は、末尾マーカーを最終 head にしてから再開する。
2. **すでに Ready**: resume は `pr_already_ready` で拒否する。`gh pr ready --undo <PR>` で Draft に戻してから、同じように review から再開する。

### serve の設定

既定は無効。公開を許可する repo にのみインストールした専用 GitHub App に Pull requests の書き込み権限と Contents の読み書き権限を付与する。serve はアクションごとに対象 repo と権限を絞った installation token を取得する。［[GitHub App の installation token](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app)］

```yaml
chains:
  publish:
    enabled: true
    app_id: 123
    installation_id: 456
    private_key_file: /etc/quota-fleet/publish-app.pem
api:
  tokens:
    - name: chain-publisher
      token: "<管理者が配備する登録用トークン>"
      scopes: [read, register, publish]
```

公開先の許可は App の導入で決まる。App を repo に導入すれば、設定変更も serve の再起動もなく登録できる（yaml の repo 一覧は廃止した）。

- **権限の範囲**: `register` と `publish` の両方を持つ名前付きトークンは、App を導入した全 repo へ publish できる（`legacy` と `mcp-register` は除く）。以前の repo ごとのトークン一覧より広がる。installation の `repository_selection: all` は避ける（doctor が警告する）。
- 登録と再開では installation の repo 一覧を読む。App の導入は、直前に一覧を読んだ場合でも約 10 秒後には反映される。取り消しは最長 60 秒で反映され、走行中 run の Ready 化には即時に効く。
- App 未導入は 403（`the publish GitHub App is not installed on owner/repo`）。GitHub 側を確認できない場合は 503（resume のコードは `publish_grant_unavailable`）で、時間をおいて再試行する。どちらも run は作らない。
- 同じ `request_id` の再送は GitHub を参照せず、既存の run を返す。

旧 `chains.publish.repositories` を持つ環境の移行手順:

1. 現在の fleet.yaml を同じ権限で控える（例: `fleet.yaml.pre-197`）。ロールバックでは、控えの `repositories` を戻してから旧版を起動する（旧版は一覧がないと起動しない）。
2. 旧 yaml のまま新版の serve へ入れ替える。一覧は無視され、起動時に警告が 1 行出る。
3. `quota-fleet doctor --probe-github-repos` で、`github.chains_publish.repo_membership` が WARN（旧一覧の全 repo が一致）になることを確認する。FAIL の repo には App を導入する。このオプションは metadata:read の一時トークンを発行し、使用後に失効させる。
4. 一覧を削除して serve を入れ替え、doctor が PASS になることを確認する。

serve の専用 UID だけが鍵を読めるようにし、ワーカーから鍵・DB・serve のプロセス環境にアクセスできない構成で使う。同じ DB を使う serve は単一の設定世代で運用し、許可変更時は旧設定の serve を停止してから切り替える。新規 v2 登録と送信前の工程を止めるには `enabled: false` に切り替える。送信予定を記録済みの工程を照合できるよう、v2 対応の serve と App の読み取り経路を残す。

本番導入前に検証用 repo で App の実効権限、serve とワーカーの権限分離、Ready 化と通知の到達を確認する。

### GitHub の状態を確認する工程

`state_checks.v2_enabled` を有効にすると、implement・review・fix に GitHub の受け入れ条件を
宣言できる。implement と fix は `qf.publish-target/2` で PR 番号と push 済みの head SHA を
申告し、照合に合格した SHA が run 内に記録される。通常の v2 定義では `qf.publish-target/1`
を使う。`gh_pr_ready` は最後の verdict の SHA を使って Ready 化を確認する。

設定、成果物、登録スクリプトのオプションは [v2 チェーンの state checks](25-state-checks.md#7-v2-チェーンの-state-checks) を参照。

工程の起動前に対象の失効を確認する `steps.<name>.preconditions` は
[起動直前の前提条件チェック](28-launch-preconditions.md) を参照。失効した工程があると、run は
`stale_target` / `workdir_repo_mismatch` で停止し（`outcome` は `cancelled`）、`chain resume` できる。

### 変更範囲の静的ガード

定義トップレベルの `change_guard` は、チェーンが変えてよいパスと規模を全ジョブ工程に適用する。違反した工程は
`step_failed` で run を止める。resume は基準 SHA を引き継ぐ。詳細は [変更範囲の静的ガード](28-change-guard.md)。

## 14. コーディネーター向け標準 v2 登録

新規チェーンは `scripts/register_chain_v2.py` から登録する。登録先の serve は
`steps.design_fix` に対応した版へ更新し、§13 の公開先とトークンを設定しておく。
スクリプトは Python 3 と `quota-fleet` CLI を使う。トークンは
`QUOTA_FLEET_TOKEN`、接続先は `QUOTA_FLEET_API_URL` または `--url` で渡す。

`steps.json` に工程ごとのエージェントとモデルを指定する。実装とレビュー、
設計および設計改訂と設計レビューは、独立した系統のモデルを選ぶことを推奨する（必須ではない）。既存の設定には
`design_fix` の `agent` を追加し、必要に応じて `model` を指定する。個別の
`acceptance_criteria` はテンプレートの条件に追加される。

各ジョブ工程には任意の文字列 `effort` を指定できる（例：`"implement": {"agent": "codex", "effort": "high"}`）。
省略時と空文字列の場合、出力に `effort` は含まれない。`--render-only` で転記結果を確認できる。
`review` / `design_review` には真偽値 `fresh_session` も指定できる（§2 の「レビュアーのセッション継続」。`true` のときだけ定義に出る）。
サーバーは登録時に全ジョブ工程を検証し（§2）、初回・再レビュー・修正を含む各ラウンドのジョブに、その工程の `effort` を引き継ぐ。

```json
{
  "design": {"agent": "codex", "model": "gpt-6.2-sol"},
  "design_review": {"agent": "codex", "model": "gpt-6.2-astra"},
  "design_fix": {"agent": "codex", "model": "gpt-6.2-sol"},
  "implement": {"agent": "codex", "model": "gpt-6.2-sol", "effort": "high"},
  "review": {"agent": "codex", "model": "gpt-6.2-astra"},
  "fix": {"agent": "codex", "model": "gpt-6.2-sol"}
}
```

```sh
scripts/register_chain_v2.py https://github.com/owner/repo/issues/42 \
  --host worker --repo-path /repos/repo --base-ref origin/main \
  --branch chain/issue-42-1 --workdir /work/issue-42-1 \
  --step-settings steps.json --trial 1 --render-only
```

スクリプトは各工程のタイトルの先頭に `owner/repo#N` を付ける。ジョブ一覧や通知でどの Issue の工程か分かる。

`--render-only` を外すと登録する。公開先は既定で Issue のリポジトリになり、
`--publish-repo owner/repo` で指定できる。同じ引数で再送すると同じ
`request_id` と定義を使う。定義を変えて同じ ID を送ると 409 になる。
新テンプレートで既存の試行を再登録すると定義差分で 409 になる。新しい run を
登録する場合は試行番号、workdir、ブランチを変える。

- `start: design` は v2 専用で、`steps.design` と `steps.design_review` を両方指定する。`steps.design_fix` は任意で、標準テンプレートでは指定する。初回の設計と設計レビューは round 0 で動く。
- 設計レビューは毎回新しい seq と nonce を使い、`{{verdict.path}}` に `qf.design-verdict/1` の JSON を書く。キーは `schema`、`run_id`、`seq`、`nonce`、`verdict`。確定した `approved` で round 0 の実装に進み、実装レビューは round 1 から始まる。判定の欠損や不正は `verdict_unavailable` で停止する。
- `changes_needed` のとき、`design_fix` が未指定なら `design_changes_needed` で停止する。指定済みなら次の round の design_fix に進み、改訂完了後に同じ round の design_review を作る。設計レビューと実装レビューにはそれぞれ独立に `max_rounds` を適用する。設計レビューは初回を含めて最大 `max_rounds` 回、改訂は最大 `max_rounds - 1` 回。最後の設計レビューが `changes_needed` なら `max_rounds_exceeded` で停止し、設計レビューの回数と上限を記録する。
- design_fix は共有 workdir の `.qf-chain/{{run.id}}/design.md` と直近の `design-review.md` を読み、指摘に応えて `design.md` を上書きする。Issue URL と検証計画を残し、以前の判断を覆す場合は変更点と理由を記す。再レビューは改訂後の設計を審査して `design-review.md` を上書きする。運用ファイルは全工程でコミット対象から外す。
- 登録時に保存する工程予算は以下のとおり。既存 run は保存済みの予算で続行する。

  | 定義 | `max_steps` | implement の seq |
  |---|---|---|
  | 実装開始 | `2 × max_rounds + 1` | 1 |
  | 設計開始、`design_fix` なし | `2 × max_rounds + 3` | 3 |
  | 設計開始、`design_fix` あり | `4 × max_rounds + 1` | 3 から改訂 1 回ごとに 2 増える |

- publish-target の JSON には現在工程の `{{step.seq}}` を使い、`{{publish_target.path}}` に書く。`{{prev.round}}` は直前工程の round で、fix はこの値で修正元のレビュー報告を参照できる。
- 標準テンプレートは `stop_on_unchanged_fix: true` を指定する（§6）。fix が変更しない場合は push せず、報告の先頭行に `qf-fix-outcome: no_change` と判断が必要な論点を書き、workdir をレビュー済み commit の clean な状態にして終える（再開の条件）。
- 標準テンプレートは `reuse_verdict_on_same_head: true` を指定する。再レビューには `{{prev_review.verdict}}` と `{{prev_review.reviewed_commit}}` が渡る。初回は空欄。再レビューで同じ SHA なら前回の判定を今回の seq と nonce で書き直し、修正点も今回の報告へ引き継ぐ。前回の判定を照合できない場合や同じ SHA で判定を変更した場合は `verdict_unavailable` で停止する。
- レビューが `ok_to_merge` なら fix を省略する。`changes_needed` なら上限まで fix と再レビューを繰り返す。Ready 化は §13 の `gh_pr_ready` が行う。

### PR 本文の更新（Issue #173）

登録スクリプトは、テンプレートの `pr_body_instructions` を implement・fix・review の指示の末尾へ付加する（`--state-checks` の有無によらない）。

- implement は本文を「概要／変更内容／検証（実測した head）／未達・要判断／経緯」の節で作り、最後の行を `<!-- qf-pr-body-head: pending -->` にする。SHA は書かない。署名行などはマーカーより前に置く。
- fix は本文を書き換えない。`<round>-fix.md` の `## PR body impact` 節に古くなる記述（なければ `none`）を書き、あれば 1 行目が `<!-- qf-pr-body-impact run=… seq=… -->` の PR コメントにも投稿する。コメントは resume で作る新しい run からも読める。
- review は `ok_to_merge` のとき、verdict を書く前に本文を最終状態へ書き換え、マーカーを `reviewed_commit` にする。結果は `<round>-review.md` の `## PR body sync` 節に残す。`changes_needed` では本文を変えない。
- 根拠にする PR・Issue のコメント（オーナー裁定と impact の両方）は、`authorAssociation` が `OWNER`・`MEMBER`・`COLLABORATOR` のものに限る。**前提**: fix と review が GitHub 操作に使うアカウントが、対象 repo でこのいずれかと判定されること。満たさないと fix の impact コメントが根拠から外れる。
- 本文の最終化に失敗しても判定は変えない。マーカーを期待 SHA にしないので publish が `pr_body_stale` で止まり、同じ head のまま review から再開できる（§13）。

`--preconditions`（`--state-checks` が必要）は、implement に `workdir_repo`、review と fix に
`workdir_repo` と PR の条件を加える（[docs/28](28-launch-preconditions.md)）。

`require_body_head` を知らない旧版の serve は新テンプレートを登録できないため、serve を先に更新してからスクリプトを更新する。

serve 更新後の確認では、許可済みのリポジトリの実 Issue を登録し、run ID と Draft PR 番号を記録する。完走後に `quota-fleet chain show <run-id>` で publish の完了と期待 SHA を確認し、GitHub の PR が同じ SHA で Ready になったことを照合する。対照として `changes_needed` で上限に達する run では GitHub の Draft 状態が続くことを確認する。

## 15. 停止した run からの再開（`POST /chains/{id}/resume`、Issue #104）

停止した v2 run の完了済み工程を再利用し、**新しい run** として途中の工程から続ける。元の run とそのジョブ・保持・artifact・通知は変更しない。CLI エージェントのセッション再開、自動リトライ、publish の直接再開は行わない。

```sh
quota-fleet chain resume <source_run_id> --request-id <冪等キー> \
  [--entry-step E] [--on-stale reject|reverify] [--max-rounds N] [--reason "..."] [--url URL]
```

本文は `request_id`（必須、`chain:` 始まりは不可）、`entry_step`、`on_stale_checkpoint`（既定 `reject`）、`max_rounds`（0 は元と同じ）、`reason`。未知のキーは拒否する。認可は名前付き Bearer トークンで、`register` と `publish` を持ち、現在の設定で `publish_repo` の公開を許可されていて、`operate` を持つか元 run の登録者であること。

応答は 201（作成）、200（同じ要求の再送、`created: false`）、400 / 401 / 403 / 404 / 409 / 503。エラー本文は `{"error","code","details"}`。503（ホストや GitHub に届かない）では DB に何も書かないので、同じ `request_id` で再送できる。`request_id` は `POST /chains` と同じ名前空間で、他方が使った値は 409。

### 再開できる条件

- 元 run が `stopped` かつ `definition_version: 2`。claimed のジョブがなく、所有関係に不整合がない。
- 同じ元 run から作った running の run がなく、同じ `(workspace.host, workspace.workdir)` を使う running の run がない。逆に、再開 run が running の間は同じ workspace への `POST /chains` も 409（`workspace_in_use`）になる。通常の run 同士は制限しない。
- 検証の開始から run の作成までの間に、同じ workspace の chain run が登録・進行・終了した場合は `workspace_changed`（409）で何も書かない。同じ `request_id` で再送すると検証をやり直す。cancel 済みの run などに claimed の chain ジョブが残る間は `workspace_in_use`。chain に属さないジョブや手作業による変更は対象外。
- 停止理由が `step_failed`、`verdict_unavailable`、`publish_target_unavailable`、`release_failed`、`admission_rejected`、`step_cancelled`、`max_rounds_exceeded`、`fix_no_change`、`non_convergence`、または送信予定の確定前に止まった `publish_precondition_failed`・`secret_detected`・`secret_scan_incomplete`。それ以外（`design_changes_needed`、`step_budget_exceeded`、`internal_inconsistency`、`publish_rejected`、`publish_outcome_unknown` など）は拒否する。`publish_target_changed` は現在は送信予定の確定後にしか起きないため、拒否になる。`publish_precondition_failed` の detail で再開できるのは `grant_unavailable`、`github_auth_unavailable`、`target_unavailable`、`target_mismatch`、`intent_unavailable`、`pr_body_stale`、`secret_scan_unavailable`。`pr_body_stale` で PR が Ready の場合は Draft に戻してから再開する（§13）。
- 停止工程の前に完了済みの工程がある。seq 1 で止まった run は再利用する成果がないので `no_reusable_checkpoint`（再開 run の場合は元の run ID を `details` に返す）。
- 再開 run の seq 1 の fix が `fix_no_change` で止まった場合、checkpoint のレビューは元の run にある。`round_limit.resume_command` はその run を指し、止まった run の再開は `no_reusable_checkpoint`（`details.checkpoint_run_id`）になる。案内した run を再開すると、同じトランザクションで `chain_decision_resolutions` に記録し、止まった run は `decision=resumed`、`decision_resolved_by_run_id` に新しい run ID を返す。

統合キューの run（`start: resolve`、docs/30）では、完了した resolve を implement / fix と同じ「コードを作った工程」として checkpoint にする。resolve で停止した run は再開できない。

| 停止した工程 | 開始工程（既定） | 指定できる手前の工程 |
|---|---|---|
| design_review | design_review | — |
| design_fix、design_review の max_rounds | design_fix | design_review |
| implement（`start: design`） | implement | design_review |
| review | review | — |
| fix、review の max_rounds、fix_no_change | fix | review |
| publish（送信予定の確定前） | review | — |
| non_convergence（review で停止 = `unresolved_streak`） | fix | review |
| non_convergence（fix で停止 = `tree_repeat`） | review（完了した fix 自身が checkpoint） | — |

`non_convergence` から再開した run は guard の設定を引き継ぎ、連続数と比較対象は新しくする（直前の 1 レビューとの tree 比較は残る）。

`admission_rejected` は完了済みの停止工程の次の工程から再開する。

### 再検証

- workdir が存在する。review / fix では HEAD が読め、`.qf-chain` と `.fleet` を除いて未コミットの変更がない。
- review / fix では GitHub を読み取り専用の installation token（`pull_requests: read`、`metadata: read`）で読み、repository ID と PR が固定済みの公開先と一致し、OPEN かつ Draft で、head が workdir の HEAD と同じであることを確かめる。HEAD の不一致は常に `head_sha_workdir_mismatch`。
- fix では head がレビュー済み SHA と同じであること。違えば `head_sha_changed`。`--on-stale reverify` なら review からに戻す。
- レポート（`design.md`、`design-review.md`、`<round>-review.md`）はリンクを辿らず 1 MiB まで読み、`.qf-chain/<new_run_id>/` に複製して SHA-256 を記録する。v2 のジョブが完了するとき、Shepherd はその時点の `design.md`、`design-review.md`（review はさらに `<round>-review.md`）の SHA-256 を完了と同じトランザクションで `chain_report_digests` に記録する。再開時は checkpoint のジョブの記録と一致する内容だけを使う。必須ファイルは欠損なら `artifact_missing`、記録がなければ `artifact_unverified`、内容が違えば `artifact_changed`。任意ファイルは一致しなければ複製しない。`reverify` で戻れるのは fix のレビュー報告（review へ）と design_fix / implement の `design-review.md`（design_review へ）。`verdict.json` と `publish-target.json` は複製しない。
- レビューの起動指定の確認は、元の実装・設計ジョブの起動時モデルを使って通常どおり行う。

### 新しい run

- 保存済み定義を複製し、`request_id` と `max_rounds` だけを置き換える（`start` はそのまま）。元の run のレビュアーのセッションは引き継がず、新しい run の最初のレビューは新規起動になる。seq は 1 から。review / fix から始める場合の round は 1、その他は 0。`max_steps` は `M = max_rounds` として、review `2M`、fix と implement `2M+1`、design_fix `4M+1`、design_review は `design_fix` があれば `4M`、なければ `2M+2`。
- review / fix から始める場合は、再検証した公開先を `chain_publish_targets` に seq 0 の継承行として記録する。
- review / fix から始める場合、元の系統で最後の `changes_needed` レビュー（ジョブ ID は provenance の `prior_review_job_id`）を round 1 の review に引き継ぐ。`reuse_verdict_on_same_head` が有効なら、同じ head でこの判定を覆す verdict は `verdict_unavailable` で停止する。`entry_step: review` を指定した再レビューにも適用する。
- 新しい review は新しい run ID・seq・nonce の verdict を要求し、publish はその run の `ok_to_merge` からしか作らない。枠 Gate・ホスト Gate・取消・`requeue` の 409 は通常の run と同じ。
- run、`chain_resume_provenance`、継承行、最初の工程は 1 トランザクションで書く。`GET /chains/{id}` は再開 run に `resume_provenance`、元の run に `resumed_by_run_ids` を返す。

### 注意点

- 完了時の digest がない run（この記録の導入前に完了したジョブ、Shepherd を経ない完了、読み取りに失敗し続けた完了）の必須レポートは再利用できない。fix は `--on-stale reverify` で review からやり直せるが、design_fix / implement からの再開はできない場合がある。
- 失敗した工程が checkpoint 後に必須レポート（`design.md` など）を書き換えた場合も `artifact_changed` になる。元の内容に戻してから再開する。
- 複製した `<round>-review.md` は、新しい run の同じ round の review が上書きする。記録した SHA-256 は複製した時点の内容。
- implement から再開する場合、元の implement がすでに Draft PR を作っていると 2 本目ができ得る（既存 PR の検出はしない）。再開前に確認する。
- `worktree_spec` を使う run の worktree の準備と検査は通常の工程と同じで、事前検証には含まない。
- レポートの複製は Windows ホストでは未対応（503）。Linux リモートの書き込みコマンドはローカルの sh で試験しただけで、SSH 越しと実 GitHub App・実エージェントでの再開は未確認。
