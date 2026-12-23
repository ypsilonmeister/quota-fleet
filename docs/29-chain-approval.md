# チェーンの承認工程（Issue #115）

v2 のチェーンの途中に、人の承認を待つ工程を置く。定義の形は [docs/22](22-chain-runs.md) を参照。

## 定義

固定位置の任意工程が 2 つある。どちらも `action: approval` だけを書く。

```yaml
steps:
  design_approval:  {action: approval}   # design_review が approved → 人が承認 → implement
  publish_approval: {action: approval}   # review が ok_to_merge → 人が承認 → publish
```

- `design_approval` には `start: design` と `steps.design_fix` が必要。
- `design_approval` があれば `design_fix`、`publish_approval` があれば `fix` の `instructions` に `{{approval.comment}}` が必要。
- `{{approval.comment}}` は design_fix / design_review / fix / review の `instructions` だけで使える。差し戻しがなければ空。
- 承認できるトークン（`approve` を持ち、登録者と別名）が設定になければ登録を 400 で拒否する。
- `scripts/register_chain_v2.py` は `--approve-design`、`--approve-publish`（既定オフ）で工程を加える。

## 承認できる人

`approve` スコープを持つ名前付きトークンで、run の登録者以外。`approve` は `operate` に含まれず、既定スコープにも入らない。

```yaml
api:
  tokens:
    - {name: human, token: "<secret>", scopes: [read, approve]}
```

サーバーが確かめるのはトークンであって人ではない。`approve` を持つトークンをエージェントやワーカーに渡さないこと。

## 動き

- レビューが通ると run は `running` のまま承認待ちになる。失敗ではなく、seq も消費しない。
- 承認すると次のスイープで implement / publish に進む。Gate はこの時点の使用量で判定する。
- 差し戻しは、そのレビュー結果を `changes_needed` に覆すことを意味する。保存した verdict は書き換えない。ラウンドを 1 つ使い、残りがなければ `max_rounds_exceeded` で止まる（`round_limit.approval_comment`）。通常の resume で再開できる。
- 差し戻した commit を、再レビューが `ok_to_merge` に戻すことはできない（`reuse_verdict_on_same_head`）。
- 再レビューを通ると、もう一度承認を求める。
- `chains.stall_after` を超えると `chain_stalled` を 1 回報告する。停止はしない。
- resume で開始したトークンが新しい登録者になる。その後に承認工程があり、別の承認者がいなければ 409 `approver_unavailable`。
- 承認待ちの間に共有 workdir の `design.md` が書き換わっても検出しない。

## 操作

| 手段 | 承認 / 差し戻し |
|---|---|
| API | `POST /chains/{id}/approval` `{"seq":4,"decision":"approve"\|"reject","comment":""}` |
| CLI | `quota-fleet chain approve <run_id> --seq N`、`chain reject <run_id> --seq N --comment ...` |
| MCP | `decide_chain_approval` |
| UI | `/ui/approvals` |

コメントは差し戻しで必須、最大 8 KiB。応答は 200（同じ内容の再送は `already_decided: true`）、400（本文不正）、401（名前付きトークンなし）、403（`approve` なし・登録者本人）、404、409（承認待ちでない・`seq` 違い・別内容で決定済み・run が終端）。

読み取りは `GET /chains/{id}` の `approvals[]`、`pending_approval`、`GET /chains?awaiting_approval=true`（`chain list --awaiting-approval`）、`GET /status` の `chains.pending_approvals`。

通知は `chain_approval_requested`（webhook・ファイルは at-least-once）。web push は title と工程名だけを 1 回送る。

## 旧版への切り戻し

旧版は承認工程を知らないため、DB トリガー 2 本で次の書き込みを拒否する。承認工程が消えた定義での resume と、承認のない implement / publish 工程の作成。旧版では resume が 500 になり、未承認の running は進まずに再試行を続ける。

1. serve を止め、DB をバックアップする。
2. トリガーが 2 本あることを確認する。欠けていれば切り戻さない（新版を一度起動して作り直す）。旧版の稼働中も消さない。
3. 承認工程を持つ running と stopped の run を列挙する。running は可能なら完了か cancel にする。stopped は旧版では再開できない。
4. 旧版を起動する。旧版は未知のスコープを拒否するので、`approve` を含まない設定を使う。新版に戻すときは承認者の設定も戻す。

```sql
SELECT name FROM sqlite_schema WHERE type = 'trigger' AND name LIKE 'trg_chain_approval_%';

SELECT id, status, current_seq, stop_reason, title FROM chain_runs
WHERE status IN ('running', 'stopped')
  AND (json_extract(definition_json, '$.steps.publish_approval.action') IS NOT NULL
    OR json_extract(definition_json, '$.steps.design_approval.action') IS NOT NULL)
ORDER BY status, created_at;
```

更新するときは、serve を先に更新する（旧版は承認工程の登録を 400 にする）。
