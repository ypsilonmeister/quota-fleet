# ホスト Gate（Issue #72 第1段階）

ジョブは登録されたホストに固定される。ホスト都合で待つジョブは同じ ID の
`queued` に残る。親子関係、run ID と step の seq も保持する。親待ちの
`waiting` にはホスト保持を付けない。枠 Gate の `held_jobs` 解放は続き、
解放済みの queued も同じホスト判定を受ける。

## 設定

| キー | 既定値 | 動作 |
| --- | --- | --- |
| `host_gate.mode` | `report-only` | 観測と判定予定を記録する。`enforce` で claim、枠計上、ペース集計に適用する |
| `host_gate.prepare_retry` | `false` | `true` で準備の通信失敗を同一 ID で保持する。報告モードでも有効 |
| `limits.max_claimed` | `3` | fleet 全体の claim 上限 |
| `hosts.<name>.max_claimed` | `0`（全体上限を継承） | 隔離中の試行も含めて数えるホスト別上限。enforce 中は Windows を含む全設定ホストに適用し、到達性を観測する Linux ホストには正の値の明示が必須 |

```yaml
host_gate:
  mode: report-only
  prepare_retry: false
limits:
  max_claimed: 3
hosts:
  linux-worker:
    transport: ssh
    ssh: linux-worker
    os: linux
    max_claimed: 2
  home-win:
    transport: ssh
    ssh: home-win
    os: windows
    max_claimed: 1
```

到達性プローブは Linux のみ。版数チェックと同じホスト設定と接続経路で、
作業ディレクトリを要求しない `true` を 1 分ごとに実行する。タイムアウトは
10 秒。応答有無、観測時刻、マスク済み診断（最大 512 バイト）を保存する。
実行照合の通信エラーは追加プローブを要求する。直前 10 秒以内の観測は
追加プローブを抑える。pause／解除や接続設定変更の前に開始した結果は破棄する。

## 枠、隔離、復旧

プロジェクト別の上限（[docs/29](29-project-scheduling.md)）はホスト枠・全体枠と同時に満たす必要があります。全体枠と違い、隔離中の試行も数えます。

- 観測前、観測が 3 分より古い場合、または最初の失敗で対象ホストへの新規
  claim を保留する。未観測やチェッカー停止、pause だけでは全体枠を解放しない。
- 3 分以内の連続 2 回の失敗で隔離する。既存の試行を `claimed` のままにし、
  全体枠から除外してホスト枠には数える。後退期限後の新しい連続 2 回の
  成功と、既存試行の照合で隔離を解除する。
- 実行中の試行は監視に戻す。終了済みの試行は通常の完了処理へ進める。
  照合は claim token と隔離の世代を照合する。所有権の違う結果や復旧前の
  観測で隔離は解除されない。観測、保持、隔離、通知履歴は再起動後も残る。
- 隔離を解除した結果、全体枠を一時的に超えたら既存試行を維持し、新規
  claim は空きができるまで待つ。安定した上限と試行所有権の下では、隔離中の
  物理的な同時実行数は `limits.max_claimed` ＋隔離中ホストの
  `max_claimed` の合計まで増え得る。既存試行を残したまま上限を下げる場合は、
  隔離分の見積もりに変更前から残っている試行数も含める。
- Windows は到達性隔離の対象外であり、障害中の claimed は全体枠を占有する。
  Windows を含め、通常 claim と ID 指定 claim（外部ワーカーを含む）の判定は
  共通。同じトランザクションで枠を確認して所有権を付与し、通常 claim は
  ブロックされた先頭を飛ばす。
- ペース集計ではホスト Gate によって実際にブロックされた queued を除外し、
  waiting と claimed は引き続き数える。復旧後は既存の cooldown と 429 の
  再キュー処理が適用される。

## 準備失敗と起動の照合

`prepare_retry: true` で、準備コマンドの結果を確定できなかった場合に同じ
ジョブを queued に戻し、実行試行の消費を取り消す。後退はホスト全体に適用し、
準備保持回数に応じて 1 分から倍増（最大 15 分）。同一ジョブの通算で 3 回に達すると運用確認待ちになる。
起動成功や 429 による再キューをまたいで回数を保持し、運用 API で準備を再開するとリセットする。
起動用ファイルのステージング中に通信が切れた場合も、detach 前であれば同じ準備リトライを適用する。
既存の 429 用 `retry_after` は保持する。確定したコマンド失敗は通常の失敗として扱う。
run が終端なら取消が優先される。

Linux の worktree 準備はリモート側の `flock` を使用し、同じユーザーの準備を
直列化する。再利用時には登録リポジトリ、パス、ref／ブランチ、checkout の
整合性を確認する。修復が要る中間状態、または結果を失った Windows の
worktree・所有者修正は運用確認を待つ。作業内容は保全する。

managed worktree（[docs/28](28-managed-worktrees.md)）のジョブは、`prepare_retry` の設定によらず
ロック付きで準備し、再試行の上限・通知・`resume-preparation` の対象になる。`prepare_retry: false` の場合と、
空き容量の不足・worktree 固有の修復待ちでは、ホスト全体を後退させず、そのジョブだけを待たせる。

launcher は Launch の前に意図を永続化する。enforce または準備リトライ有効時に
起動した試行の実行証跡は claim ごとのディレクトリに置く。pid の応答を
記録できず、同じ試行の実行中または終了を確認できない場合は、`Missing`
だけで再キューしない。通常の stale reset と `attempts_cap` は pid 応答済みの
試行、旧来の試行、外部ワーカーの claim、および準備リトライ無効時に
起動意図を記録する前に途切れた試行で引き続き適用する。応答を失った
試行でも、その試行に記録された PID の停止を確認できれば stale reset の
対象となる。設定を
report-only に戻しても、追跡済みの未確定試行には照合が必要となる。
健全なホストでも運用照合待ちの claim は全体枠を使う。枠が埋まると fleet の
新規 claim が止まるため、実行の停止を確認してから `resolve-stopped-claim` を使う。

`preconditions`（[docs/28](28-launch-preconditions.md)）を持つジョブの claim は、設定によらず段階を
`preparing → checking → intent → acknowledged` と記録する。`checking` は CLI 未起動が確定した段階で、
Shepherd と Reconciler はワーカーの状態を読まない。2分を過ぎると `check_interrupted` として
`queued` に戻し、`attempts` とホストの後退には触れない。`prepare_retry: false` で準備中に途切れた
場合も、workspace を保持していなければ状態を読まずに `queued` に戻す。GitHub の障害はホストの障害に数えない。

## Launch fencing（Issue #177、Linux ワーカー）

Linux ワーカーでは、試行（attempt）ごとに専用ディレクトリを作り、CLI を起動する権利を
原子的に取り合う。意図の永続化と同じトランザクションで `launch_attempts` に
計画（モード、モデル、fallback、回収方法、接続先のスナップショット、nonce）を書く。

```
<workdir>/.fleet/runs/<job_id>/
  attempts/<nonce>/        nonce は claim ごとに一意（claim token の digest）
    run.sh prompt.txt agent.pid agent.log agent.exit agent.launch agent.session ...
    owner      シンボリックリンク。run（run.sh が起動権を取った）か revoked（fleet が取り消した）
    done       run.sh が agent.exit を書いた後に作る
    stopped    fleet が「CLI は止まっている」と確認した記録
  current -> attempts/<nonce>   人間向けの案内。fleet 自身は読まない
```

- **起動権**: run.sh は CLI の前に `ln -s run owner` を試みる。失敗（取り消し済み）なら CLI を
  起動せず `revoked-ack` を書いて終了する。`agent.exit` は書かない。`owner` は作成後に
  誰も消さない・置き換えない。
- **staging の排他**: 新しい attempt は、同じジョブの他の attempt がすべて「`owner` 不在
  （取り消して進む）／`revoked`／`run` かつ `done` か `stopped`」のいずれかであることを
  確認してから workdir に触る。`run` のまま終わっていない attempt があれば中止して
  再試行に回す。フェンシング導入前の旧形式（`agent.pid` が直下にある）の実行中の
  attempt も同様に待つ。
- **生存判定**: `agent.pid` は `"<pid> <starttime>"`。`/proc/<pid>/stat` の起動時刻が
  一致し、`/proc/<pid>/environ` の `QF_LAUNCH_NONCE` が attempt の nonce と一致して初めて実行中。
  PID の再利用は `pid_dead`、他の起動の環境を持つ一致は `pid_mismatch`（reset せず通知）。
  `/proc` が読めないか旧形式の `agent.pid` は `kill -0` に落ち、詳細に `pid_unverified` が付く。
- **reconciler**: Missing を観測すると、ワーカー上で取り消しを1コマンドで試みる。
  起動権を取れていなければ取り消して再キュー（`outcome=revoked`）、起動済みで
  PID の記録だけが失われていれば記録し直して追跡を続け、起動済みでプロセスが無く
  `done` も無ければ中断として `stopped` を書いてから再キュー（`outcome=interrupted`）する。
  `stopped` を書けなければ reset しない。`attempts_cap` 到達時は reset しない。
- **launch_unconfirmed**: ワーカーに接続できず取り消しを確認できない intent は保持する。
  `quota-fleet job explain <id>` が nonce、最後の取り消し失敗理由、次の手段を表示する。
  `stale_claimed_after` の3倍を超えると `launch_unconfirmed_stuck` を1回通知する。ワーカー上で
  CLI が止まっていることを確認したら `quota-fleet job resolve-stopped <id>` で宣言する
  （`outcome=operator_stopped`）。**宣言の責任は運用者にある**: 次の attempt は古い attempt の
  終了を待たずに進む。
- **ログ**: 各 attempt のログは `attempts/<nonce>/agent.log`（先頭行 `quota-fleet: launch <nonce>`）。
  Linux では `agent.retry-<n>.log` への退避をしない。Windows は従来のまま。
- **制限**: Windows のフェンシングは対象外（`fenced=0` で従来の挙動）。
- **実行先の束縛（Issue #177 段階6）**: attempt は起動時の接続先（`launch_attempts.binding_json` の
  `transport` / `ssh` / `os` / `workdir`）に束縛される。その claim の attempt 行があるあいだ、
  観測・取り消し・停止記録・kill・ログ閲覧（`Status`、`CollectEvidence`、`RevokeAttempt`、
  `MarkStopped`、`RecordAttemptPID`、`FileAccessFor`、`ReadJobLog`）はスナップショットの接続先を使う。
  鍵・known_hosts・proxy などの認証情報は常に現在の設定から読むので、
  鍵の入れ替えは束縛に影響しない。claim 直後で `BeginLaunch` 前（`PrepareWorkdir` / `PlanLaunch`）は
  現在の設定で解決し、reset 後（claim なし）のログ閲覧は最新 attempt のスナップショットを使う。
  読み取りに失敗した操作はエラーで返り、現在の設定に黙って落ちない。`hosts.<h>.ssh` を変えて
  fleet を再起動しても、実行中の attempt は元の接続先で観測が続き、`endpoint_changed` が attempt ごとに
  1回通知される。次の attempt は現在の設定で計画する。
## 運用 API

| 操作 | スコープ | 結果 |
| --- | --- | --- |
| `GET /host-gate` | `read` | モード、ホスト別の観測・診断・pause・後退・claimed・上限、隔離で除外される件数 `isolated_claimed`、直近の `last_sweep` を返す |
| `PUT /host-gate/{host}/pause` | `operate` | pause を永続化し、enforce 中の新規 claim を止める。204 |
| `DELETE /host-gate/{host}/pause` | `operate` | pause 解除。Linux は新しい観測で復旧判定する。204 |
| `POST /jobs/{id}/resume-preparation` | `operate` | 準備を点検・修復した後に保持回数と確認待ちを解除する。ホストの後退期限は維持する。204 |
| `POST /jobs/{id}/resolve-stopped-claim` | `operate` | 対象試行が未起動または停止済みであるとホスト上で確認後、`{"token":"現在の claim token"}` を送る。同じ ID を再キューする。run が既に終端なら取消。別の所有権は 409 |
| `POST /jobs/{id}/claim` | `worker` | ホスト条件で待つ場合は `{"claimed":false,"reason":"unreachable"}` のように理由を返す |

`GET /jobs`、`GET /jobs/{id}`、`GET /chains/{id}` の各 step は
適用対象に `host_gate` を返す。理由、観測時刻、保持開始、次の確認目安、
隔離、未照合、および理由が適用済みかどうかを参照できる。時刻は Unix 秒。
通常の reset は未確定の tracked intent に対して 409 を返す。
pause と準備再開の反映は次回の dispatcher またはホスト sweep で確認できる。

## 報告モードからの切り替え

まず `report-only` で稼働させる。`host_gate.applied` と `isolated_claimed`
を観測し、プローブが健全なジョブを誤って止めると判定した件数、
隔離で除外予定の件数、通知数を確認する。切り替えの目安は連続 7 日間の
誤保持 0 件、説明のつかない heartbeat 欠落 0 件、ホスト Gate 通知が
1 ホストにつき 1 日 3 件以内。加えて対象ホストの切断と復旧の試行で、
同じ試行の照合後にだけ隔離が解け、枠の上限を運用として許容できることを確認する。
条件を満たす fleet から設定を `enforce` にして serve を再起動する。
観測基盤の障害で広範囲に保持が発生した場合はチェッカーを復旧するか、
`report-only` に戻す。準備リトライは独立に切り替えられる。

## 通知

| 種別 | 重複抑止キー | タイミング |
| --- | --- | --- |
| `host_unreachable` | `host-gate:<host>:<incident_at>:host_unreachable` | 最初の応答未確認 |
| `host_execution_unknown` | `host-gate:<host>:<incident_at>:host_execution_unknown` | ホストに照合が必要な claimed がある |
| `host_hold_24h` | `host-gate:<host>:<incident_at>:host_hold_24h` | 障害が 24 時間継続。保持・未照合の ID をホスト単位でまとめる |
| `host_checker_stale` | `host-gate-heartbeat:<last_sweep>`（初回未記録は `never`） | 別の Reconciler が heartbeat を確認し、3 分より古ければ通知 |

ホスト単位の通知は同じ障害期間に種別ごとに 1 件。24 時間経過しても保持は続く。
