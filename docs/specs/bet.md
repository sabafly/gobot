# Bet 機能 仕様書

本書は `sabafly/gobot` における `/bet`（通貨ベット）機能の全面再設計に伴う正式仕様を定義する。
実装およびコードレビューは本書の各要件・不変条件に基づいて行う。

---

## 1. 概要とサポートモード

サーバー内通貨（`models.Currency`）を使って、予想イベントや参加者レースに賭けられる機能を提供する。
モードは以下の **2種類** に統一する（旧 `battle_royale` モードは廃止）。

| モード | 識別子 (`mode`) | 概要 | フェーズ遷移 |
| --- | --- | --- | --- |
| 予想（Poll） | `poll` | 主催者が事前に 2〜25 個の選択肢を設定し、参加者が通貨を賭ける | `voting` → `closed` → `finished` / `cancelled` |
| レース（Race） | `race` | まず出走者（エントラント）を募集し、2名以上集まったら投票（ベット）を開始する | `entry` → `voting` → `closed` → `finished` / `cancelled` |

---

## 2. 状態遷移仕様

### 2.1 ステータス一覧 (`status`)

| ステータス | 説明 | 終端状態 |
| --- | --- | --- |
| `entry` | 出走者エントリー受付中（`race` のみ） | No |
| `voting` | 投票（ベット）受付中 | No |
| `closed` | 投票締切済み・結果確定待ち | No |
| `finished` | 結果確定・配当精算完了 | Yes |
| `cancelled` | キャンセル・全額返金完了 | Yes |

### 2.2 許可される状態遷移

```text
[poll 作成] ──► voting ──► closed ──► finished
                  │           │
                  ▼           ▼
              cancelled   cancelled

[race 作成] ──► entry ──► voting ──► closed ──► finished
                  │         │           │
                  ▼         ▼           ▼
              cancelled  cancelled   cancelled
```

### 2.3 遷移条件と不変条件

1. **`entry` → `voting`**（`race` のみ）:
   - エントラント数が **2名以上** であること。
   - 手動（「投票開始」ボタン）または `entry_deadline` 到達（スケジューラ）で遷移する。
   - `entry_deadline` 到達時にエントラント数が 2名未満の場合は自動的に `cancelled` へ遷移し、参加費と主催者賞金プールを全額返金する。
2. **`voting` → `closed`**:
   - 手動（「投票を締め切る」ボタン）または `vote_deadline` 到達（スケジューラ）で遷移する。
3. **`closed` → `finished`**:
   - 主催者または管理者が 1つ以上の勝者選択肢を選択して確定する。
   - 存在しない選択肢・他セッションの選択肢・重複選択肢は拒否（または正規化）する。
4. **`entry` / `voting` / `closed` → `cancelled`**:
   - 主催者または管理者がキャンセル操作（ボタンまたは `/bet cancel`）を行う、または `race` のエントリー締切時に 2名未満の場合に遷移する。
5. **終端状態の不可逆性**:
   - `finished` および `cancelled` からはいかなる状態へも遷移できない。
   - すべての状態遷移は DB トランザクション内で現在のステータスを検証したうえで条件付き更新（`WHERE id = ? AND status = ?`）または行ロック（`FOR UPDATE`）により原子的に実行し、二重精算・二重返金を完全に防止する。

---

## 3. 権限モデル

| 操作 | 必要権限 |
| --- | --- |
| `/bet create`, `/bet list`, `/bet info` | `bet.use` |
| 投票（ベット）・レースへのエントリー | `bet.use`（コンポーネント操作時はギルドメンバーであれば可、必要に応じ `bet.use` 相当） |
| 投票開始・投票締切・結果確定・キャンセル（ボタンおよび `/bet cancel`） | **セッション主催者本人**、または **管理者**（`bet.admin` 権限 / Discord `ManageGuild` / Discord `Administrator` のいずれか） |

---

## 4. コマンド体系と UX

### 4.1 スラッシュコマンド（ギルド専用）

| コマンド | オプション | 概要 |
| --- | --- | --- |
| `/bet create` | `mode` (必須: `poll` / `race`), `title` (必須: 1〜100文字), `allow_vote_change` (任意: bool, default `false`) | モードに応じた設定モーダルを表示し、セッションを作成する |
| `/bet list` | なし | 現在のサーバーで進行中（`entry`, `voting`, `closed`）のセッション一覧とメッセージへのジャンプリンクを Ephemeral で表示する |
| `/bet info` | `session_id` (必須: UUID またはオートコンプリート選択) | 指定セッションのステータス・選択肢集計・自身のベット状況・管理情報を Ephemeral で表示する |
| `/bet cancel` | `session_id` (必須: UUID またはオートコンプリート選択) | 進行中セッションを強制キャンセルして全額返金し、元メッセージを更新する（主催者または管理者のみ） |

### 4.2 作成モーダル入力項目

- **`poll` 作成モーダル**:
  - `title`（必須、1〜100文字、コマンド引数を初期値）
  - `options`（必須、改行区切りで 2〜25個、各選択肢はトリム後 1〜80文字。空行は無視、重複ラベルは拒否）
  - `prize_pool`（任意、0以上の整数。正の値を指定した場合、作成時に主催者残高から即時差し引き）
  - `vote_deadline`（任意、1以上の整数［分］。指定時は現在時刻 + 指定分を締切に設定）
- **`race` 作成モーダル**:
  - `title`（必須、1〜100文字、コマンド引数を初期値）
  - `entry_fee`（任意、0以上の整数。正の値を指定した場合、エントリー時に出走者残高から即時差し引き）
  - `prize_pool`（任意、0以上の整数。正の値を指定した場合、作成時に主催者残高から即時差し引き）
  - `entry_deadline`（任意、1以上の整数［分］）
  - `vote_deadline`（任意、1以上の整数［分］。`entry_deadline` も指定された場合は `vote_deadline > entry_deadline` を必須とする）

### 4.3 選択肢上限と Discord API 制約

- 最大選択肢数（`poll` の選択肢数および `race` の最大エントラント数）は **25** とする（Discord SelectMenu の上限に一致）。
- 結果確定モーダルの SelectMenu には勝者選択肢のみを並べる（最大25個）ことで、旧仕様の「キャンセル選択肢を含めて26個になり API エラーとなるバグ」を解消する。
- セッションのキャンセルは、パネル上の独立した「キャンセル」ボタン（`entry` / `voting` / `closed` 各フェーズで利用可能）または `/bet cancel` コマンドから行う。
- Components V2 のコンポーネント総数上限（40個）を超過しないよう、投票ボタンは「選択肢ごとのセクションボタン」ではなく、**投票用の単一アクション（または SelectMenu＋モーダル / 10件以下の場合と共通の投票ボタン＋モーダル内 SelectMenu）** を採用し、25選択肢でも確実に 40 コンポーネント以内に収める。
  - 具体的にはパネル上に「投票する」ボタンを配置し、押下時に「選択肢（StringSelectMenu）＋賭け金額（TextInput）」を1つのモーダルで入力させる方式とする。これにより選択肢が 25 個あってもパネルのコンポーネント数を一定（約10個以内）に保てる。

---

## 5. 投票・エントリー・精算・配当ルール

### 5.1 エントリー（`race` モード）

- `status == entry` のときのみエントリー可能。
- 1ユーザーにつき1セッション1回まで。
- エントラント数が上限（25名）に達している場合はエラーを返す。
- `entry_fee > 0` の場合、残高不足であれば拒否し、十分であればトランザクション内で原子的に差し引く。
- エントリー時に `BetSessionOption` を1件作成し、`EntrantUserID` にユーザーID、`Label` に当時の表示名（`EffectiveName()`）を記録する。

### 5.2 投票（ベット）

- `status == voting` のときのみ投票・更新可能。
- 賭け金額 `amount` は 1以上の整数。
- **初回投票**: ユーザー残高から `amount` を原子的に差し引き、`BetWager` を作成する。
- **既存投票の更新（1人1選択肢ルール）**:
  - 金額と選択肢がともに同一の場合は「変更なし」として何もしない。
  - **減額は禁止**（`newAmount < existing.Amount` は拒否）。
  - **投票先変更**: `newOptionID != existing.OptionID` は `session.AllowVoteChange == true` の場合のみ許可。
  - 増額分 `diff = newAmount - existing.Amount` が正の場合、ユーザー残高から `diff` を原子的に差し引く。

### 5.3 配当・精算計算（純粋関数 `CalculateSettlement`）

入力:
- `mode`: `poll` または `race`
- `ownerID`: 主催者ユーザーID
- `prizePool`: 主催者拠出の賞金プール（`>= 0`）
- `entryFee`: 1人あたり参加費（`>= 0`、`race` のみ）
- `options`: 全選択肢（`ID`, `EntrantUserID`）
- `wagers`: 全ベット（`UserID`, `OptionID`, `Amount`）
- `winnerOptionIDs`: 勝者選択肢ID集合（空でないこと）

計算ルール:
1. **通常終了（`finished`）**:
   - `totalBetPool = sum(w.Amount for w in wagers)`
   - `winningWagers = [w for w in wagers if w.OptionID in winnerOptionIDs]`
   - `winnersBetTotal = sum(w.Amount for w in winningWagers)`
   - **ベット配当**:
     - `winnersBetTotal > 0` の場合:
       - `distributableBetPool = totalBetPool + prizePool`
       - 各勝者ベット `w` に対し、`distributableBetPool` を `w.Amount / winnersBetTotal` で按分する。
       - 整数除算の端数（`remainder = distributableBetPool - sum(floor_shares)`）は **最大剰余法（Largest Remainder Method）** により、剰余が大きい順（同値の場合は `w.UserID` 昇順で決定論的にタイブレーク）に `+1` ずつ配分する。これにより `sum(payouts) == distributableBetPool` が常に成り立つ。
     - `winnersBetTotal == 0`（**的中者ゼロ**）の場合:
       - 賭けられた `totalBetPool` は **没収（バーン）** とする（投票者へは返金しない）。
       - `prizePool > 0` の場合は **主催者（`ownerID`）へ全額返金** する。
   - **レース参加費プール配当（`race` モードのみ）**:
     - `entryFeePool = entryFee * len(entrants)`（`EntrantUserID != nil` の選択肢数）
     - `winningEntrants = [opt.EntrantUserID for opt in options if opt.ID in winnerOptionIDs and opt.EntrantUserID != nil]`
     - `entryFeePool > 0` かつ `len(winningEntrants) > 0` の場合:
       - `entryFeePool` を `winningEntrants` 間で均等分配する。
       - 整数除算の余り（`entryFeePool % len(winningEntrants)`）は `UserID` 昇順で先頭の勝者エントラントから `+1` ずつ配分し、合計が `entryFeePool` と完全一致することを保証する。
2. **キャンセル（`cancelled`）**:
   - 全ベット `w` に対し、`w.Amount` を `w.UserID` へ全額返金する。
   - 全エントラント（`EntrantUserID != nil`）に対し、`entryFee > 0` であれば `entryFee` を全額返金する。
   - `prizePool > 0` であれば `prizePool` を `ownerID` へ全額返金する。

### 5.4 通貨加減算の原子性とシーズン整合性

- 差し引き（賭け金・参加費・賞金プール）は、DB トランザクション内で対象ユーザーの `Currency` 行をロックまたは条件付き更新（`WHERE user_id = ? AND guild_id = ? AND points >= ?`）して残高不足を確実に防ぎ、アクティブな `CurrencySeason` がある場合は `CurrencySeasonUser.PointsEarned` も同額減算する。
- 加算（配当・返金）は `currency.AddCurrencyTx` と同等のトランザクション処理（`User` 確保 + `Currency.Points` 加算 + アクティブシーズン `PointsEarned` 加算）で行う。
- したがって、ベットしてキャンセルされた場合の通貨残高およびシーズン獲得ポイントの純増減は厳密に `0` となる。

---

## 6. データモデル（破壊的新スキーマ）

旧テーブル（`bet_hosts`, `bet_options`, `bets`, `bet_entrants`）との衝突を避けるため、新テーブル群を定義する。

### 6.1 `bet_sessions` (`models.BetSession`)
- `ID` (`uuid.UUID`, PK)
- `GuildID` (`snowflake.ID`, not null, index)
- `ChannelID` (`snowflake.ID`, not null)
- `MessageID` (`snowflake.ID`, default 0)
- `OwnerID` (`snowflake.ID`, not null)
- `Title` (`string`, `varchar(100)`, not null)
- `Mode` (`models.BetMode`: `poll` / `race`, `varchar(16)`, not null)
- `Status` (`models.BetStatus`: `entry` / `voting` / `closed` / `finished` / `cancelled`, `varchar(16)`, not null, index)
- `AllowVoteChange` (`bool`, not null, default `false`)
- `EntryFee` (`int64`, not null, default `0`)
- `PrizePool` (`int64`, not null, default `0`)
- `EntryDeadline` (`*time.Time`, index)
- `VoteDeadline` (`*time.Time`, index)
- `Locale` (`string`, `varchar(10)`, not null, default `'ja'`)
- `CreatedAt` (`time.Time`)
- `UpdatedAt` (`time.Time`)
- `SettledAt` (`*time.Time`)

### 6.2 `bet_session_options` (`models.BetSessionOption`)
- `ID` (`uuid.UUID`, PK)
- `SessionID` (`uuid.UUID`, not null, index, FK -> `bet_sessions.id` ON DELETE CASCADE)
- `Position` (`int`, not null)
- `Label` (`string`, `varchar(100)`, not null)
- `EntrantUserID` (`*snowflake.ID`, nullable; `race` モード時の出走者ユーザーID)
- `IsWinner` (`bool`, not null, default `false`)
- 一意制約: `(session_id, position)`、および `race` での重複エントリー防止をサービス層＋インデックスで担保（MySQL / SQLite 両対応で `EntrantUserID` の NULL 許容ユニーク制約またはトランザクション内チェック）。

### 6.3 `bet_wagers` (`models.BetWager`)
- `ID` (`uuid.UUID`, PK)
- `SessionID` (`uuid.UUID`, not null, uniqueIndex `idx_bet_wager_session_user`, FK -> `bet_sessions.id` ON DELETE CASCADE)
- `UserID` (`snowflake.ID`, not null, uniqueIndex `idx_bet_wager_session_user`)
- `OptionID` (`uuid.UUID`, not null, index, FK -> `bet_session_options.id` ON DELETE CASCADE)
- `Amount` (`int64`, not null)
- `CreatedAt` (`time.Time`)
- `UpdatedAt` (`time.Time`)

---

## 7. スケジューラ・DM通知・非同期処理

### 7.1 スケジューラ (`scheduler.go`)
- 1分ごとに実行し、以下の対象IDを取得する:
  1. `status = 'entry' AND mode = 'race' AND entry_deadline IS NOT NULL AND entry_deadline <= now`
  2. `status = 'voting' AND vote_deadline IS NOT NULL AND vote_deadline <= now`
- 各セッションを **独立したトランザクション** で処理する（1件の失敗が他セッションに影響しない）。
- DB トランザクション完了後に Discord メッセージを更新し、キャンセルされた場合は DM 通知を非同期送信する。
- 旧仕様のインメモリ `schedulerCache` は廃止する（DB の `status` 遷移自体が冪等性を保証するため）。

### 7.2 DM 通知 (`dm.go`)
- `finished` または `cancelled` への遷移完了後、DB トランザクション外の goroutine で関係者（投票者・レース出走者・賞金プール返金対象の主催者）へ結果 DM を送信する。
- ユーザーの `DMEnabled == false` は `models.User.SendDM` 側で尊重する。
- 1ユーザーへの送信失敗はログ出力のみで後続ユーザーの通知を継続する。

### 7.3 トランザクションと Discord REST の分離
- すべてのハンドラおよびスケジューラにおいて、DB トランザクション内で Discord REST API（`CreateMessage`, `UpdateMessage`, `SendDM`）を呼ばない。
- メッセージ送信失敗時（特に `/bet create` で賞金プール差し引き直後にメッセージ送信が失敗した場合）は、補償トランザクションでセッションをキャンセルし賞金プールを返金する。
