# Managed worktree（Issue #118）

`worktree_spec.managed: true` を指定すると、fleet がチェーン run または単発ジョブに git worktree を 1 つ割り当て、
台帳 `worktree_allocations` で管理する。指定しない定義・ジョブの動作は変わらない。対象は Linux ワーカーだけ。

## 指定方法

```yaml
# POST /chains
workspace:
  host: linux-worker
  worktree_spec: {repo_path: /home/u/src/app, base_ref: origin/main, managed: true}

# POST /jobs
host: linux-worker
worktree_spec: {repo_path: /home/u/src/app, base_ref: origin/main, managed: true}
```

次の条件を満たさない指定は 400 になる。

- `host` は設定済みの Linux ホストで、その `workdir_root` は絶対パス。
- `repo_path` は絶対パス。`workdir` は空。割当先と `repo_path` は `deny_paths` に触れない。

`base_ref` の既定は `HEAD`。fleet は fetch しない。ブランチは `worktree_spec.branch`、`state_target.branch`、
`qf/<allocation_id>` の順で決まる。工程の雛形では `{{workspace.workdir}}` と `{{workspace.branch}}` を使える。
`scripts/register_chain_v2.py` では `--managed-worktree`（`--workdir` と排他）で指定する。

パスは `<workdir_root>/qf-worktrees/<allocation_id>`。チェーンは全工程と resume 先の run が同じ worktree を使う。
ブランチは割当が `removed` になるまで占有され、重複する登録は 409 `worktree_branch_in_use` になる
（一度も claim されず参照もない割当は、次の登録時に閉じられる）。

管理下のパスを `workdir` に明示したジョブは、そのパスが `reserved` か `present` の割当と完全に一致する場合だけ
受け付け、同じ割当に紐付ける。managed のジョブは外部ワーカーの claim（`POST /jobs/{id}/claim`）では取れない。

## 状態と準備

| 状態 | 意味 |
| --- | --- |
| `reserved` | 登録済み。CLI はまだ動いていない |
| `present` | 準備を確認済み。成果があるものとして扱う |
| `removing` | 掃除が確保した。結果を確認できるまで使えない |
| `removed` | 終端 |

準備は `host_gate.prepare_retry` の設定によらず、ロック付きで行う。`present` の worktree は未コミットの変更が
あっても再利用する。消えていたり壊れていたりした場合は作り直さず、運用確認待ちにする
（`worktree_missing` / `worktree_invalid` / `worktree_endpoint_changed`）。通信の失敗と空き容量の不足は、
そのジョブだけを 1 分から後退させて再試行し、3 回で運用確認待ちにする。原因を直してから
`resume-preparation` で再開する。`quota-fleet job explain <id>` で理由を確認できる。

## 掃除

```yaml
worktrees:
  cleanup: off            # off（既定） | report-only | enforce
  keep_completed: 72h     # 正常終了からの保持
  keep_failed: ""         # 空は自動では消さない
  sweep_interval: 10m
  disposable_paths: []    # 消してよい ignore 済みパス（例: node_modules）
  min_free_mb: 0          # 作成前の空き容量の下限。0 は検査しない
```

`disposable_paths` は worktree のルートからの相対パス。そのパス自身と配下に一致し、パターンは使えない。

消すのは、次をすべて満たす worktree だけ。強制削除の機能はない。

- 未完了の run・ジョブ・保持からの参照、作業場所の保持、結果が未確定の attempt がない。
- `attention` がなく、ホストが pause・隔離中でなく、接続先が割当時と同じ。
- 保持期間を過ぎている。
- ワーカー上の検査を通る。

| 拒否理由 | 内容 |
| --- | --- |
| `ownership_mismatch` | パス、登録、所有の印が割当と合わない |
| `attempt_unconfirmed` | 停止を確認できない attempt がある |
| `process_running` / `process_check_failed` | worktree を使うプロセスがある／確認できない |
| `git_operation_in_progress` / `branch_mismatch` | merge や rebase の途中／別のブランチ |
| `dirty` / `status_failed` | 変更がある（追跡している `.fleet`・`.qf-chain` を含む）／確認できない |
| `ignored_files` | `disposable_paths` 以外の ignore 済みファイルがある |
| `not_removable` | 書き込めない、または別ユーザー所有のディレクトリがある |
| `submodules` | 初期化済みサブモジュールがある |
| `unpushed` | どのリモートにもなく、fleet が GitHub で確認した head でもないコミットがある |

削除の前に `.fleet` と `.qf-chain` は `<workdir_root>/qf-worktree-archive/<id>/` へ移す。掃除後のジョブのログは
そこから読む。ローカルブランチは残る。退避先は自動では消さない（保持期間は #116）。

途中で通信や serve が止まった場合は `removing` のまま残り、次の巡回でワーカーの状態を確認して続きを判断する。
削除が途中で終わった可能性があるときは `attention=cleanup_incomplete` を付け、自動では触らない。
`attention` は Web Push などの通知（`worktree_attention`）で 1 回知らせる。

## 運用コマンド

| CLI | API | スコープ |
| --- | --- | --- |
| `quota-fleet worktree list [--state S]` | `GET /worktrees` | read |
| `quota-fleet worktree show <id>` | `GET /worktrees/{id}` | read |
| `quota-fleet worktree cleanup <id>`（判定だけ） | `POST /worktrees/{id}/cleanup` `{"apply": false}` | operate |
| `quota-fleet worktree cleanup <id> --apply` | 同 `{"apply": true, "generation": N}` | operate |
| `quota-fleet worktree forget <id>` | `POST /worktrees/{id}/forget` | operate |

`cleanup --apply` が省くのは保持期間だけ。`forget` は手で片付けた後に台帳を閉じる操作で、ワーカーにパスも
git の登録もない場合だけ通る。破棄してよい dirty な worktree は、ワーカー上で自分で消してから `forget` する。

## 導入と切り戻し

- **serve を先に更新する。** 旧 serve は `managed` を指定したチェーンを 400 にするが、ジョブでは無視して
  管理外の `job-<id>` に worktree を作る。MCP は応答に割当がなければ警告する。
- 旧バイナリに戻す前に、managed の run を終わらせるか取り消し、`cleanup: off` にする。
- 掃除は `report-only` で判定（`worktree show` の直近の判定）を確認してから `enforce` にする。

## 残るリスクと対象外

- 検査から削除までの間に、worktree の外を cwd にするプロセスが ignore 済みファイルを書いても検出できない。
- cwd も環境も読めないプロセス（root のコンテナ、別ユーザー）は検出できない。worktree を別ユーザーと
  共有する構成では `cleanup: off` にする。
- `reset --hard` などでブランチから外れたコミットは検査できない。
- 別の clone や別ホストから同じリモートブランチへの push は防がない（#113）。
- Windows、Web UI、ブランチの削除、サブモジュールの初期化は対象外。
