# skills

quota-fleet の運用者（コーディネーター）とエージェント向けのスキル集。Issue #176・#177 の運用で得た教訓をまとめている。仕様の正本は [docs/22](../docs/22-chain-runs.md)。

| 名前 | 用途 | パス |
|---|---|---|
| fleet-issue-writing | チェーンに渡す Issue と trial 範囲コメントの書き方 | [fleet-issue-writing/SKILL.md](fleet-issue-writing/SKILL.md) |
| fleet-chain-design | チェーンの登録・担当・max_rounds・再開・PR フロー | [fleet-chain-design/SKILL.md](fleet-chain-design/SKILL.md) |

## 使い方

各ホストのスキルディレクトリ（Claude Code、Codex など）へ、スキルのディレクトリごとコピーまたはシンボリックリンクする。自動展開・配布はしない。

各 `SKILL.md` は先頭に YAML frontmatter（`name` と `description`）が必要。Codex のスキルローダーは frontmatter のない `SKILL.md` を拒否する。`name` はディレクトリ名と一致させる。
