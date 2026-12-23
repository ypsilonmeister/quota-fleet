# 19 Selector（エージェント／モデル自動選択）の実装

docs/10 の設計のうち **S1（記録のみ）** と **S2（未指定時の自動適用）** の実装メモ。S3（チェーン自動編成）は未実装。Selector の実装は `internal/selector` にある。

## 1. 位置づけ
- 単体ジョブの登録（`POST /jobs`）では、`internal/api` の `handleCreateJob` がリクエストから role / weight を含む `admission.Request` を組み立て、admission で検証・選択する。Gate の判定も mode に応じて admission を使う。
- チェーンのステップ登録では、`internal/chain` の `PlanStep` がステップ名を role として `Admission.Decide` に渡す。`Decide` は Selector を含む前処理の後に Gate を判定する。
- Selector は Gate の**前段**。ジョブ登録時に agent / model / pool の未指定項目を決め、その結果を Gate が従来どおり判定する。Gate の判定ロジックは変更していない。
- **明示指定は絶対に上書きしない**。補完されるのは空の項目だけ。

## 2. 設定と mode の切替
```yaml
selector:
  mode: record   # off | record | apply（既定 off）
```
`GET /meta` の `selector_mode` で確認できる。変更は fleet.yaml を書き換えて `serve` を再起動する。

| mode | 未指定の扱い | 実行に使う値 | 記録 |
|---|---|---|---|
| off | 従来どおり（Selector は動かない。role / weight は受理するが無視） | 指定どおり | なし |
| record (S1) | 選択を計算 | **既定フォールバック** `codex / gpt-6.2-sol / pool codex`（空の項目のみ。agent が codex 以外の明示なら model / pool は pools.applies_to で解決できる範囲） | `selection_mode=recorded` |
| apply (S2) | 選択を計算 | **選択結果**（空の項目のみ） | `selection_mode=applied` |

agent と model の両方が明示されているジョブは Selector を呼ばず、`selection_mode=explicit` で記録する（record / apply のとき）。

推奨手順: off → record で一致率を見る（selected_* と実際の agent/model を比較）→ 問題なければ apply。昇格はメンテナが判断する（docs/10 §6）。

## 3. 登録 API
`POST /jobs` で `agent` / `model` / `pool` が任意。追加のヒント:
- `role`: `implement | review | judge | fix | publish | misc`（未指定は implement 扱い）。不正値は record / apply で 400（off は無視）。
- `weight`: `light | standard | heavy`（未指定は standard 扱い）。不正値は record / apply で 400（off は無視）。
title や指示文からの推定はしない（docs/10 §2）。

## 4. 対応表（コード: `internal/selector/selector.go` の `table`）
先頭から順に評価し、**最初に健全な候補**を採る。

| role | light | standard | heavy |
|---|---|---|---|
| implement | agy Neon Medium / Codex sol | Codex sol / agy Neon Medium / claude sonnet 5.5 | claude opus 5.5 / codex astra / agy Neon xhigh |
| review | agy Neon Medium | Codex sol / claude sonnet 5.5 | heavy implement と同じ並び（※） |
| fix / publish / misc | implement と同じ行 | 同左 | 同左 |
| judge | agy Neon Medium（※※） | 同左 | agy Neon xhigh |

※※ judge ロールは docs/10 §4 の表どおり Selector の対象で、record／apply とも agy Gemini（Neon）の専用ルーティングを使う。対象外なのは Gemini Decision 評価器の内部処理であって、judge ロールのジョブ割り当てではない。
apply の review は親ジョブの系統で候補を除外しない（Issue #166 で廃止、2026-12-09）。レビュー生成時の起動指定の確認は [docs/22 §2](22-chain-runs.md) を参照。

親付きの light 自動レビューは light 行の候補を使う。light 行の候補がすべて枯渇・クールダウン・未測定で選べない場合は、理由を HTTP 400 で返して登録を停止する。
agy のモデル ID（`gemini-4-neon-medium` 等）は既存テストの表記に合わせた仮置きで、実機の `agy models` との突き合わせは未了。

## 5. 選択ロジック
1. 明示値と矛盾する候補を除く。
2. 各候補の pool を Gate と同じ `quota.EvaluatePool`（同じ usage スナップショット、同じ stale 判定）で評価する。
3. 健全な最初の候補を採用。**枯渇**プールは候補から外し、理由に記録する。**未測定／unknown／stale** のプールも候補に入れない（docs/10 §1）。全候補が未測定のときは自動割り当てをせず見送る（手順 5 の前の abstain）。
4. 健全な候補が無く、実測が stale／欠落のとき: 決定論の既定順（表の先頭の非枯渇候補）にフォールバックし、理由に `FALLBACK ... (usage stale or missing)` と書く。
5. 全候補が未測定のとき（abstain）: 自動割り当てをしない。ジョブは既存の既定（codex / gpt-6.2-sol / pool codex、明示値は維持）で登録し、`selection_mode=abstained`、選択記録（`selected_*`）は空（明示指定があっても空）、理由に「全候補が未測定のため自動選択を見送った」と残す（docs/10 §1。例外なし）。理由の末尾には実行される値の内訳を `agent=…(default) model=…(default) pool=…(explicit)` の形で書く（値が無い項目は `(unset)`）。fix で親ジョブがあっても追従せず、その旨を理由に残す。
6. 全候補が枯渇（または枯渇と未測定の混在）のとき: 表の先頭を残し、Gate の保持に委ねる（理由に記録）。
7. 明示値が表のどの行とも合わないときは、明示値のまま、足りない項目は空のままにし、その旨を理由に記録する。

同格候補の評価式（残量×リセットまでの近さ）は docs/10 §7 の未決のままで、現状は表の順。

## 6. 記録の読み方
ジョブ（`GET /jobs/{id}`、UI のジョブ詳細）に以下が出る。
- `selected_agent` / `selected_model` / `selected_pool`: Selector の選択（record では実行値と異なり得る）。
- `selection_mode`: `explicit` | `recorded` | `applied` | `abstained`（off では空）。
- `selection_reason`: 役割・重さ、各プールの状態、除外理由、フォールバックの有無、record のときは実行した既定値。
store には jobs テーブルの列追加マイグレーションで保持する（既存 DB は起動時に追加）。Gate 保持（enforce）されたジョブも、保持時のペイロードに含まれて解放後のジョブへ引き継がれる。

## 7. 未実装・留意
- S3（チェーン自動編成）、host 制約、親モデルによる別系統レビューの強制（Issue #166 で撤回）。ジョブごとの判定に使った残量スナップショットは紐づけて保存しない（理由文字列に要約のみ）。期間ごとの入力の履歴は [docs/29-simulate.md](29-simulate.md)。
- Gate が `alt_pools` で別プールに倒した場合、ジョブの `pool` は Gate の結果、`selected_pool` は Selector の選択のまま残る。

## レビュー修正で確定した挙動（PR #22）

- **Gate の入力**: enforce / dry-run とも、Selector 適用後に実際に実行されるプール（apply は選択結果、record は既定 codex）を評価する。apply で全候補が枯渇、record の既定プールが枯渇している場合は Gate が保持（HTTP 202）する。
- **部分指定の補完**: role/weight の行に適合候補が無い場合は全既知候補（固定順）へ広げて、指定された agent / model / pool と両立するものを探す。agent+model が表の既知ペアなら pool も補完（apply のみ）。表に無い組み合わせは指定値のまま保持し、足りない項目は空のまま理由に記録する。
- **off**: 従来の API 挙動を完全に維持する（コーディネーター確定）。agent / model 未指定でもエラーにせず従来の既定で受理し、role / weight ヒントは検証も使用もせず無視する（不正値でも 400 にしない）。Issue #21 本文の「未指定はバリデーションエラーになる現行挙動」は誤りで、この確定内容で「要合意」を解消した。record / apply でのみ不正な role / weight は 400。
- **fix**: record / apply とも、`parent_id` があり agent/model 未指定なら提案先は親ジョブの agent/model に追従する（docs/10 §4「実装者と同一」）。record は提案を記録するだけで実行は既定値のまま。親が取得できない場合は implement 行。親のプール（親ジョブに記録された実際の `pool`。空の場合のみ親の agent/model から pools.applies_to、次いで対応表で解決）が枯渇し健全な別系統がある場合は、勝手に系統は変えず（Gate の保持に委ねる）、選択記録の理由に docs/10 §4 の別系統への切替提案（切替先の agent/model）を含める。切替先は、同じ role×weight の行 → 同じ role の他 weight（light → standard → heavy）→ 表の全候補の順で、最初に見つかった「プールが健全で、系統（モデル由来。docs/10 §2）が親と異なる」候補。**judge**: docs/10 の表どおり Selector の対象で、record／apply とも agy Gemini（Neon）へ割り当てる。対象外なのは Decision 評価器の内部処理であり、judge ロールのジョブ割り当てではない。
- **未測定プール**: `unmeasured` のプールは自動選択から除外する。**全候補が未測定のときは abstain**（自動割り当てをせず、既存の既定で登録、選択記録に「全候補が未測定のため自動選択を見送った」旨と理由を残す。`selection_mode=abstained`）。枯渇と未測定が混在し選べる候補が無いときは、枯渇プールを残して Gate の保持に委ねる。採用したプールを「excluded」とは記録しない。理由には usage 欠落（missing）／stale／unmeasured／exhausted を区別して記録する。
- **usage スナップショット**: 1 リクエストにつき 1 回だけ読み込み、Selector の選択と Gate の判定で同じスナップショットを使う。
