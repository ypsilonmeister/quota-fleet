# 変更範囲の静的ガード（change_guard、Issue #119）

ジョブやチェーンが変えてよいファイルと規模を宣言する。serve は起動前に固定した commit からの差分を git で
調べ、違反したジョブを `failed` にする。LLM は使わない。

**これは完了時の検査であり、sandbox ではない。** ファイル編集、commit、push、外部への送信は止められない。

## 1. 宣言

ジョブは `POST /jobs` の `change_guard`、チェーンは定義トップレベルの `change_guard`（全ジョブ工程に適用）。

```yaml
change_guard:
  allowed_paths: ["internal/**", "docs/**"]    # 省略時は全パスを許可
  forbidden_paths: [".github/**", "go.sum"]    # 許可より優先
  max_files_changed: 20
  max_diff_lines: 800                           # 追加行 + 削除行
```

- 1 項目以上が必須。未知キー・重複キー・型違い・`null`・空配列は 400。上限値は 0 以上の整数（0 は変更なし）。
- パターンは各リスト 64 件、1 件 256 バイト、両リストの合計 4 KiB まで。
- ルートからの相対パスに、大文字小文字を区別して全体一致させる。`/` で区切った各要素を Go の `path.Match` で
  比べ、要素全体が `**` のときだけ 0 個以上の要素に一致する。ディレクトリ全体は `docs/**` と書く。
- 先頭・末尾の `/`、空要素、`.`、`..`、`\`、先頭の `!` は使えない。
- 同じ `request_id` の再送で内容が違えば 409。
- Windows ホストには登録できない（400）。登録後に Windows になった場合は起動前に失敗する。
- 単体ジョブの CLI・MCP には引数がない。チェーンは定義 JSON で指定できる。

`scripts/register_chain_v2.py --change-guard FILE` は、定義に入れるとともに design・design_fix・implement・fix の
指示へ制約の全文を付ける。指示（32 KiB）か定義（64 KiB）の上限を超える場合は登録しない。

## 2. 基準 SHA

最初の起動直前に、worker の HEAD とリポジトリのルートを読んで保存する。単体はジョブ単位、チェーンは run 単位
（最初に起動した工程が固定し、全工程を累積差分で検査する）。再キューやエージェント変更では変わらない。
`chain resume` は元 run の基準を引き継ぐ。

次の場合はエージェントを起動せず `change_base_unavailable` で失敗する: git リポジトリでない、HEAD がない、
作業ツリーが清浄でない（§3 の検査で差分がある）、toplevel が workdir かその祖先でない、Windows ホスト。
通信断は `host_gate.prepare_retry` に従う（既定では即 `failed`）。

既存ブランチを使う新しいチェーンでは、開始時の HEAD より前の変更は対象外。

## 3. 検査対象

基準の tree との次の差分の和集合。rename は検出せず、旧パスの削除と新パスの追加の両方を照合し、2 ファイルと数える。

| 観測 | 内容 |
|---|---|
| コミット | HEAD、作業ブランチ（`worktree_spec.branch` か `state_target.branch`）の先端、成果物の `head_sha` / `reviewed_commit` |
| index | 実 index |
| 作業ツリー | 基準から作った一時 index との比較（`assume-unchanged`・`skip-worktree` の影響を受けない） |
| 未追跡 | **基準の** `.gitignore` だけで除外する。`info/exclude`、`core.excludesFile`、ジョブが足した規則は効かない |

- ルート直下の `.fleet/`・`.qf-chain/` の配下は、未追跡の場合だけ除外する。
- ファイル数はパスの和集合。行数はパスごとに観測間の最大値を合計する。mode だけの変更は 0 行。
- バイナリ、`-diff` 属性のファイル、未追跡の入れ子リポジトリは行数が分からないため、`max_diff_lines` があれば
  `lines_unmeasurable` の違反になる。画像などを変えるジョブでは `max_files_changed` を使う。
- symlink はリンク自身のパス、submodule は gitlink のパスで判定する。
- 基準より新しい main を取り込むと、上流の変更も差分に入る。
- 観測の出力が合計 4 MiB を超えると検査できない（`diff_too_large`）。
- worker には git（`--pathspec-from-file` が使える版）と GNU の `sed`・`sort`・`comm`、POSIX sh が必要。
  SHA-256 のリポジトリには対応しない。

## 4. 検査の時期と結果

終了コード 0 または不明のとき、受け入れ評価（LLM judge を含む）の前と、成果物の取得後の 2 回検査する。
非ゼロ終了は従来どおり失敗し、検査しない。

| コード | 意味 | ジョブ | resume |
|---|---|---|---|
| `change_guard_failed` | 制約違反 | `failed`（レート制限の再キューはしない） | 409 |
| `change_guard_unavailable` | 検査できない | 確定（基準・commit・ブランチの欠落、出力過大）は即 `failed`。一時的な失敗は再試行し、上限（`max_eval_retries`）で `failed` | 確定は 409、一時的は 503 |
| `change_base_unavailable` | 基準がない、または取得できない | 起動せず `failed` | 409 |

`last_error` は `change_guard_failed: rule=… path=… (N violations)`。`rule` は `forbidden_path`、
`not_allowed_path`、`max_files_changed`、`max_diff_lines`、`lines_unmeasurable`。
`GET /jobs/{id}` の `change_guard` に宣言、基準 SHA、最新の結果（`qf.change-guard/1`、違反は最大 100 件と総数）を返す。
ファイルの内容は保存しない。

`done` への遷移は、現在の claim の合格記録がなければ拒否する（手動の complete API は 409）。合格記録は
次の遷移と同じトランザクションで書く。外部ワーカーが claim した guard 付きジョブは基準がないため完了できない。

チェーンでは違反した工程で run が `step_failed` になり、レビュー工程は作られない。resume は、確定した開始工程が
`review` のとき（`reverify` で `fix` から移った場合を含む）にだけ、何も書く前に検査する。`fix` から始める再開は
fix の完了時に検査される。

## 5. 限界

- 最終差分だけを見る。途中のコミットに入れて後で消した内容は検出しない。
- push は止められない。push 前に止めるには、ブランチ保護や権限の分離など別の制御が要る。
- `state_checks` のない v2 チェーンで、implement がローカルと違うコミットを push した場合は、レビュー完了時の
  `reviewed_commit` の検査まで分からない。
- worker は同じ OS ユーザーで `.git` を書き換えられる。clean filter などで作業ツリーの観測を欺く余地がある。
  コミットの比較はこの方法では欺けない。
- 基準の `.gitignore` に一致する未追跡ファイルと、未追跡の入れ子リポジトリの中身は判定しない。
- ignore 規則とビルド生成物を同時に足すジョブでは、生成物も変更に数える。
- 検査後に残ったプロセスの変更は防げない（チェーンでは次工程の累積検査で検出する）。
- 全ファイルのハッシュと未追跡ファイルの列挙をするため、大きなリポジトリでは 30 秒の制限を超えることがある。

## 6. 責務の分担

| 仕組み | 見るもの |
|---|---|
| `change_guard` | worker の git 差分の範囲と規模 |
| `state_checks`（[docs/25](25-state-checks.md)） | GitHub 上の PR・ブランチの状態 |
| スクリプト工程（#73） | 決定的な処理の実行 |
| 機密スキャン（#114） | 指示文・差分・PR 本文の内容 |

## 7. 導入と切り戻し

指定がなければ動作は変わらない。古い serve は `change_guard` を知らず黙って無視し得るため、登録した側は
応答の `change_guard` を確認する。旧版へ戻すと検査なしで完了し得るので、戻す前に guard 付きの進行中・保持中の
ジョブと run を完了または取り消す。
