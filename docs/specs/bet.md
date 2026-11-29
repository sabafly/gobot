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
6. **締切の即時強制**:
   - スケジューラ実行前であっても、`EnterRace` は `entry_deadline <= now` を、`PlaceWager` は `vote_deadline <= now` をロック取得後に検査し、期限到達後の受付を拒否する。

---

## 3. 権限モデル

| 操作 | 必要権限 |
| --- | --- |
| `/bet create`, `/bet list`, `/bet info` | `bet.use` |
| 投票（ベット）・レースへのエントリー | ギルドメンバー（パネル上のボタン操作） |
| 投票開始・投票締切・結果確定・キャンセル（ボタンおよび `/bet cancel`） | **セッション主催者本人**、または **管理者**（`bet.admin` 権限 / Discord `ManageGuild` / Discord `Administrator` のいずれか） |

---

## 4. コマンド体系と UX

### 4.1 スラッシュコマンド（ギルド専用）

| コマンド | オプション | 概要 |
| --- | --- | --- |
| `/bet create` | `mode` (必須: `poll` / `race`), `title` (必須: 1〜100文字), `allow_vote_change` (任意: bool, default `false`) | モードに応じた設定モーダルを表示し、セッションを作成する |
| `/bet list` | なし | 現在のサーバーで進行中（`entry`, `voting`, `closed`）のセッション一覧とメッセージへのジャンプリンクを Ephemeral で表示する（4,000文字上限を超えないようボタンページネーションで分割） |
| `/bet info` | `session_id` (必須: UUID またはオートコンプリート選択) | 指定セッションのステータス・選択肢集計・自身のベット状況・管理情報を Ephemeral で表示する |
| `/bet cancel` | `session_id` (必須: UUID またはオートコンプリート選択) | 進行中セッションを強制キャンセルして全額返金し、元メッセージを更新する（主催者または管理者のみ） |

### 4.2 作成モーダル入力項目

- **`poll` 作成モーダル**:
  - `title`（必須、1〜100文字、コマンド引数を初期値）
  - `options`（必須、改行区切りで 2〜25個、各選択肢はトリム後 1〜80文字。空行は無視、重複ラベルは拒否）
  - `prize_pool`（任意、0以上の整数。正の値を指定した場合、作成時に主催者残高から即時差し引き）
  - `vote_deadline`（任意、`1 <= mins <= math.MaxInt64 / int64(time.Minute)` の整数［分］）
- **`race` 作成モーダル**:
  - `title`（必須、1〜100文字、コマンド引数を初期値）
  - `entry_fee`（任意、0以上の整数。正の値を指定した場合、エントリー時に出走者残高から即時差し引き）
  - `prize_pool`（任意、0以上の整数。正の値を指定した場合、作成時に主催者残高から即時差し引き）
  - `entry_deadline`（任意、`1 <= mins <= math.MaxInt64 / int64(time.Minute)` の整数［分］）
  - `vote_deadline`（任意、`1 <= mins <= math.MaxInt64 / int64(time.Minute)` の整数［分］。`entry_deadline` も指定された場合は時刻変換前に分数同士で `vote_mins > entry_mins` を必須とし、同一基準時刻 `now` から絶対時刻を生成する）

### 4.3 Discord API 制約・4xx エラー未然防止仕様

すべてのメッセージ・モーダル・コンポーネント・オートコンプリート送信前に以下の Discord API 上限を満たすことを保証する:

- **選択肢上限**: 最大 **25** 件（SelectMenu の上限に一致）。キャンセルは独立ボタンで提供し、25件時でも上限を超過しない。
- **Components V2 コンポーネント総数**: 再帰的な子コンポーネントを含め **40個以下**。パネルは単一の「投票する」ボタン＋モーダル内 SelectMenu 構成とし、25選択肢でも総コンポーネント数を一定（約10個以内）に維持する。
- **Components V2 `TextDisplay` 総文字数**: 1メッセージ内の全 `TextDisplay` 合計を **4,000文字以内** に厳格制御する。
  - `/bet list`: 各ページを文字数予算（3,500文字以内）で分割し、「前へ / 次へ」ボタンでページ切替する。
  - パネル本体・`/bet info`・DM 通知: 25選択肢×80文字や25勝者×80文字のような最大負荷ケースでも 4,000文字を超えないよう、選択肢表示や勝者一覧を文字数予算内で動的に省略する。
- **通常メッセージ `Content` 文字数**: 結果発表等の `Content` は **2,000文字以内**（安全上限 1,950文字）に収まるよう、長い勝者一覧は件数付き省略形式へ自動フォールバックする。
- **モーダル / ラベル / 選択肢 / ボタン / オートコンプリート**:
  - モーダル `Title` ≤ 45文字、各 `Label` ≤ 45文字、TextInput `Placeholder` ≤ 100文字、Button `Label` ≤ 80文字、SelectMenu `Option.Label` 1〜100文字、Autocomplete `Choice.Name` 1〜100文字（最大25件）、`CustomID` ≤ 100文字。

---

## 5. 投票・エントリー・精算・配当ルール

### 5.1 エントリー（`race` モード）

- `status == entry` かつ `entry_deadline` 未到達のときのみエントリー可能。
- 1ユーザーにつき1セッション1回まで、上限25名。
- `entry_fee > 0` の場合、残高不足またはセッション参加費プール合計が `int64` 上限を超える場合は拒否し、問題なければトランザクション内で原子的に差し引く。
- エントリー時に `BetSessionOption` を1件作成し、`EntrantUserID` にユーザーID、`Label` に当時の表示名（`EffectiveName()`、80文字以内）を記録する。

### 5.2 投票（ベット）

- `status == voting` かつ `vote_deadline` 未到達のときのみ投票・更新可能。
- 賭け金額 `amount` は 1以上の整数。セッション全体のプール合計（ベット合計＋主催者賞金プール＋参加費プール）が `int64` 上限を超える賭けは徴収前に拒否する。
- **初回投票**: ユーザー残高から `amount` を原子的に差し引き、`BetWager` を作成する。
- **既存投票の更新（1人1選択肢ルール）**:
  - 金額と選択肢がともに同一の場合は「変更なし」として何もしない。
  - **減額は禁止**（`newAmount < existing.Amount` は拒否）。
  - **投票先変更**: `newOptionID != existing.OptionID` は `session.AllowVoteChange == true` の場合のみ許可。
  - 増額分 `diff = newAmount - existing.Amount` が正の場合、ユーザー残高から `diff` を原子的に差し引く。

### 5.3 配当・精算計算（純粋関数 `CalculateSettlement` / `CalculateCancellation`）

- すべてのプール合算・参加費乗算・按分・ユーザー別合算は `math/big` で計算し、`int64` への変換前に必ず範囲（`<= math.MaxInt64`）を検証する。オーバーフロー時はラップアラウンドさせず明示的にエラーを返す。
- **通常終了（`finished`）**:
  - `winnersBetTotal > 0`: `(totalBetPool + prizePool)` を勝者ベット額比率で按分し、端数は **最大剰余法（Largest Remainder Method、同値は UserID 昇順）** で配分する。
  - `winnersBetTotal == 0`（**的中者ゼロ**）: 賭けられた `totalBetPool` は **没収（バーン）** とし、`prizePool > 0` は **主催者へ全額返金** する。
  - `race` 参加費プール（`entryFee * entrantCount`）: 勝者エントラント間で均等分配し、余りは UserID 昇順で `+1` ずつ配分する。
- **キャンセル（`cancelled`）**:
  - 全ベット・全参加費・主催者賞金プールを全額返金する。

### 5.4 通貨加減算の原子性とシーズン整合性

- 差し引き（賭け金・参加費・賞金プール）は、DB トランザクション内で対象ユーザーの `Currency` 行を条件付き更新（`WHERE user_id = ? AND guild_id = ? AND points >= ?`）して残高不足を確実に防ぎ、アクティブな `CurrencySeason` がある場合は `CurrencySeasonUser.PointsEarned` も同額減算する。
- 加算（配当・返金）は `currency.AddCurrencyTx` と同等のトランザクション処理（`User` 確保 + `Currency.Points` 加算 + アクティブシーズン `PointsEarned` 加算）で行う。
- **同一シーズン内** でベットしてキャンセルされた場合、通貨残高およびシーズン獲得ポイントの純増減は厳密に `0` となる。
- **シーズン境界をまたいで** キャンセルまたは精算された場合、通貨残高は常に全額返金・精算される一方、シーズン獲得ポイントは他の経済コマンドと同様に処理時点のアクティブシーズン（存在する場合）に計上される（元の旧シーズンへ遡及修正は行わない）。

---

## 6. データモデルと破壊的変更・デプロイ運用

### 6.1 旧テーブルの扱い（破壊的変更・デプロイ前運用手順）

- 本仕様は破壊的変更として新規テーブル群（`bet_sessions`, `bet_session_options`, `bet_wagers`）を導入し、旧テーブル（`bet_hosts`, `bet_options`, `bets`, `bet_entrants`）からの自動移行・自動精算は行わない。
- **デプロイ前手順**: 新バージョンを本番環境へデプロイする前に、運用側で旧 `bet_hosts` に残存する未決済セッション（`status IN ('entry', 'voting', 'closed')`）を既存の `/bet` パネルからすべて精算またはキャンセル完了させておくこと。

### 6.2 `bet_sessions` (`models.BetSession`)
- `ID` (`uuid.UUID`, PK)
- `GuildID` (`snowflake.ID`, not null, index)
- `ChannelID` (`snowflake.ID`, not null)
- `MessageID` (`snowflake.ID`, not null, default `0`)
- `OwnerID` (`snowflake.ID`, not null)
- `Title` (`string`, `varchar(100)`, not null)
- `Mode` (`models.BetMode`: `poll` / `race`, `varchar(16)`, not null)
- `Status` (`models.BetStatus`: `entry` / `voting` / `closed` / `finished` / `cancelled`, `varchar(16)`, not null, index)
- `AllowVoteChange` (`bool`, not null, default `false`)
- `EntryFee` (`int64`, not null, default `0`)
- `PrizePool` (`int64`, not null, default `0`)
- `EntryDeadline` (`*time.Time`, index)
- `VoteDeadline` (`*time.Time`, index)
- `PanelNeedsSync` (`bool`, not null, default `false`, index — 状態遷移後のパネル編集が失敗した際にスケジューラで自動再同期するためのフラグ)
- `Locale` (`string`, `varchar(10)`, not null, default `'ja'`)
- `CreatedAt` / `UpdatedAt` / `SettledAt`

### 6.3 `bet_session_options` (`models.BetSessionOption`)
- `ID` (`uuid.UUID`, PK)
- `SessionID` (`uuid.UUID`, not null, uniqueIndex with `Position` / `EntrantUserID`, FK -> `bet_sessions.id` ON DELETE CASCADE)
- `Position` (`int`, not null)
- `Label` (`string`, `varchar(100)`, not null)
- `EntrantUserID` (`*snowflake.ID`, nullable)
- `IsWinner` (`bool`, not null, default `false`)

### 6.4 `bet_wagers` (`models.BetWager`)
- `ID` (`uuid.UUID`, PK)
- `SessionID` (`uuid.UUID`, not null, uniqueIndex with `UserID`, FK -> `bet_sessions.id` ON DELETE CASCADE)
- `UserID` (`snowflake.ID`, not null)
- `OptionID` (`uuid.UUID`, not null, index, FK -> `bet_session_options.id` ON DELETE CASCADE)
- `Amount` (`int64`, not null)
- `CreatedAt` / `UpdatedAt`

---

## 7. スケジューラ・DM通知・トランザクション分離

### 7.1 DB トランザクションと Discord REST の分離・パネル再同期
- すべてのハンドラおよびスケジューラにおいて、DB トランザクション内で Discord REST API を呼ばない。
- 状態変更を伴うサービスメソッドはすべて **コミット前の同一トランザクション内で `SessionView` を構築して返す** ため、コミット後の読み取り失敗によって精算結果や通知情報が失われない。
- 状態遷移コミット時に `PanelNeedsSync = true` を記録し、`updatePanelMessage` 成功時に `MarkPanelSynced` で `false` へ戻す。一時的な Discord API 障害でパネル更新に失敗しても、1分ごとのスケジューラが状態遷移や返金を繰り返さずにパネル編集のみを自動再試行する（403/404 等の恒久エラー時は無限リトライを避けるためフラグを解除してログ記録）。
- パネル初回投稿後の `SetMessageID` は最大3回リトライし、復旧できない場合は投稿済みメッセージを削除したうえで補償キャンセルを実行する。補償キャンセルの成否を正確に呼び出し元へ伝え、失敗時は「返金済み」と偽らずセッション ID を通知して `/bet cancel` による再試行を可能にする。

### 7.2 スケジューラ (`scheduler.go`)
- 1分ごとに以下を各セッション独立トランザクションで実行する:
  1. `status = 'entry' AND mode = 'race' AND entry_deadline <= now` の自動遷移（2名以上→`voting`、2名未満→`cancelled`＋返金）
  2. `status = 'voting' AND vote_deadline <= now` の自動締切（`voting`→`closed`）
  3. `panel_needs_sync = true AND message_id != 0` のパネル再同期リトライ

### 7.3 DM 通知 (`dm.go`)
- `finished` または `cancelled` 遷移後、DB トランザクション外の goroutine で関係者へ結果 DM を送信する。
- `db.First` で `gorm.ErrRecordNotFound` の場合のみデフォルト `DMEnabled: true` とし、その他の DB エラー時はログ出力してそのユーザーへの通知をスキップする（`DMEnabled = false` の設定を迂回しない）。
