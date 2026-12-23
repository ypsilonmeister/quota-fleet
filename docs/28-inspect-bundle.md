# 事後検証バンドル(`quota-fleet inspect`)

ジョブ、保留項目、チェーン 1 件の調査資料を、ローカルのディレクトリか書庫 1 つにまとめます(Issue #123)。DB とジョブ状態は変更せず、アップロードもしません。Linux 専用です。`serve` が動いていなくても使えます。

```text
quota-fleet inspect <id> [--include CLASS[,CLASS...]] [--json]          # 確認だけ。何も書かない
quota-fleet inspect <id> --include CLASS --show ENTRY                   # マスク後の本文を 1 件表示
quota-fleet inspect <id> --bundle [--format dir|tar.gz|zip] [--output PATH]
quota-fleet inspect <id> --bundle --include CLASS --confirm DIGEST
共通: [--config fleet.yaml] [--db PATH] [--max-log-bytes N]
```

`<id>` は、正の整数ならジョブ、UUID ならチェーン run、`held-...` なら保留項目です。

## `--include`

| 種類 | 内容 |
|---|---|
| `logs` | 各 attempt の stdout / stderr(Linux の stderr は stdout に合流済み) |
| `prompt` | タイトル、scope、指示文、受け入れ条件、チェーン定義の本文 |
| `evaluation` | `result_text`、`last_error`、verdict の理由、未解決の指摘の本文 |
| `notes` | 理由や詳細の文、usage plugin の stderr |

`--include` を付けて生成するときは、同じ指定で一度確認し、表示された `plan_digest` を `--confirm` に渡します。内容が変わっていると `plan_changed` で何も書きません。実行中のジョブはログが伸びるので、終了後に実行してください。

## 収録するもの、しないもの

- DB の列は `internal/store/inspect.go` の `InspectColumns` で分類した分だけを出します。未知のコードは `other` になります。
- 状態遷移の完全な履歴は保存されていないため、`timeline.json` は記録が残っている出来事だけです。手動の再キューで消えた値は復元できません。
- 当時の生の usage snapshot と差分は収録しません。正規化した snapshot の履歴は DB に残りますが([29-simulate.md](29-simulate.md))、bundle には入れません。設定と cooldown は生成時点の値(`as_of: bundle_time`)です。
- 欠けているものは `manifest.json` の各項目の `state`(`excluded`、`not_applicable`、`not_recorded`、`missing`、`denied`、`read_failed`、`unsupported_schema`)と `reason` で分かります。
- `run.sh`、pid、session、認証ファイル、`signal.jsonl`、deliveries、作業ツリーのファイル、`agent.resume-rejected.log` は収集しません。

## ログ

- `--max-log-bytes` は変換とマスクの後の 1 本あたりの上限です(既定 1 MiB、最大 16 MiB)。末尾を残し、行の境界で切ります。合計の上限は出力 64 MiB、読み取り 256 MiB です。
- リモートの読み取りは読み取り専用の SSH で行い、`~/.ssh/config` を使わず、未登録のホスト鍵を受け入れません。`~/.ssh/config` の別名に頼る host のログは取れません(`read_failed`)。`proxy_command` のある host には接続せず `read_failed: proxy_unsupported` になります。
- 記録された接続先(`transport`、`ssh`、`os`)が現在の設定と違う attempt のログは読みません(`denied: endpoint_changed`)。
- 後の attempt が上書きし得る run ディレクトリ直下のログは、取り違えの恐れがあるときは読みません(`not_recorded: ambiguous_attempt`)。

## 限界

許可した項目だけを出すことが主な防御で、マスクは補助です。**マスクは完全ではありません。** 形式が未知の機密、4 バイト未満の値、分割や変換をされた値、DB から消えた過去の claim token は残り得ます。16 バイト未満の `agents.*.env` の値はマスクしますが、最終検査の対象外です。共有する前に、人が全ファイルを読んで確認してください。

実行ユーザーは DB の所有者である必要があります。読み取り専用で開いても、SQLite は `-shm` と空の `-wal` を作ることがあります。

## プールの時間割（`schedule`）

`config.json` のプール情報には `scheduled: true/false` だけが入り、時間割のタイムゾーン、曜日、開始・終了時刻は出さない。ただし理由文字列に記録された `profile` と `reserve` は、`selection.json` の `selection_reason` や `text/gate-*-reason.txt` に既存の伏せ字処理を通って残る。判定時刻も `gate.json` にあるため、多数の記録からおおよその時間帯は推測できる。
