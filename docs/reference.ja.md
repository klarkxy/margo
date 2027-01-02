# 詳細リファレンス

[はじめに](README.ja.md) · [ユーザーガイド](guide.ja.md) · [English](reference.md) · [简体中文](reference.zh-CN.md)

このリファレンスでは、レビュー設定、ルーティング、リソース上限、バックグラウンド処理、ファイルシステムバックエンドを説明します。インストール、プロバイダーの設定、日常的なレビューの手順は[ユーザーガイド](guide.ja.md)をご覧ください。

## 設定ファイルの移行

`margo config path` でファイルの場所を確認できます。新しい形式は `"config_version": 1` です。手動で編集するときは `routes` を明記してください。省略した場合や空の配列では自動レビューのルールは追加されません。初期設定では自分の PR のみを対象とし、自動公開は無効です。旧形式は従来のルールで読み込みます。

`margo config validate`、`margo config explain`、`margo config migrate` は読み取り専用です。ルール、モデル、除外対象、バックアップ先を確認し、`margo config migrate --apply --revision <リビジョン>` で移行します。画面や CLI から初めて旧形式を保存する際にも、同じディレクトリに元のファイルをバックアップします。旧版に戻す前にこのバックアップを復元してください。

## プロバイダーとモデルの上書き設定

現在のプリセットと対応プロトコルは、[モデルに接続する](guide.ja.md#connect-a-model)をご覧ください。次のコマンドで、モデルの検索、モデル単位のプロトコル指定、リポジトリ別または作成者別のモデル指定ができます。

```sh
margo models --filter claude
margo models --set upstream/claude-sonnet-4-5 --protocol anthropic
margo models --set upstream/deepseek-chat --repo owner/repo
margo models --set upstream/deepseek-chat --author 'dependabot[bot]'
```

プロバイダー名とモデル ID は、実際に設定したものに置き換えてください。これらのコマンドは PowerShell と POSIX シェルの両方で使えます。

## モデルプールと宣言的ルーティング

複数のプロバイダーのモデルを `@<pool>` エイリアスにまとめると、レビューの実行単位で利用するモデルを固定でき、自動フェイルオーバーまたはラウンドロビン（`round_robin`）による負荷分散を利用できます。Margo は 1 回の実行で同じプールメンバーを各サブエージェントに割り当て、L0–L2 のプロンプトキャッシュを再利用します。障害のある接続先はエンドポイントごとのサーキットブレーカーで切り離し、予備モデルへの切り替え時はチェックポイントから完了済みのレビュー工程を再利用します。

```sh
margo pools add daily upstream/deepseek-chat deepseek/deepseek-chat --strategy failover --set-default
margo pools add heavy upstream/claude-opus-4-1 --strategy failover --effort high
margo doctor --quick @daily
```

`concurrency` は同時に実行できる PR レビュー数（既定値は 2）、`worker_concurrency` はモデルを問わず同時に稼働できるワーカーの総数（既定値は 8）を制限します。キューに入った PR は、PR の実行枠とワーカー枠の両方に空きができてから開始します。ワーカーが 1～2 枠空くだけでも次の PR の Survey と Planner を先行して実行できますが、ワーカーが満杯なら新しい PR を開始しません。

ローカルから直接依頼したレビュー（`margo pr`、`margo jobs retry`、`margo-tray` の手動レビュー、ローカルの `POST /api/reviews`）はバックグラウンド処理より優先されます。バックグラウンドの `watch`、`batch_retry`、`/margo recheck` は直接依頼に含まれません。バックグラウンド処理で `concurrency` の枠が埋まっていても、ワーカーに空きがあれば、進行中のレビューを止めずに優先枠を 1 つ（`+1`）借りて開始できます。また、ワーカープールと GitHub の読み取りスケジューラーの両方でバックグラウンド処理より先に扱われます。

モデルごとの `max_concurrency` は任意で、既定では無制限です。**全体設定 → モデルとプロバイダー → モデル別設定** で指定します。CLI でも `margo models --model <provider/model> --max-concurrency <N>` から、既定の `@pool` を変更せずに個々のモデルへ設定できます。`overflow` を有効にしたプール（`margo pools add --overflow`）では、実行中のモデルがモデル単位の上限に達していても、ワーカー全体に空きがあれば、レビュー担当または再確認担当のエージェントをプール内で後ろに並ぶモデルで開始できます。そのエージェントは Survey の要約を起点とし、自身の処理が終わるまで同じメンバーを使います。Survey と Planner は常に、そのレビューの実行に割り当てられたモデルを使います。

```json
{
  "models": {
    "upstream/deepseek-chat": { "max_concurrency": 4 }
  },
  "pools": {
    "daily": { "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"], "overflow": true }
  }
}
```

複数のリポジトリや組織を運用する場合、`config.json` の `routes` は一致するルールを上から順に評価し、項目ごとに適用します。`repos` にはグロブと `!` による除外、`authors` には `@login*` 形式のグロブや GitHub のロール（`OWNER`、`MEMBER`、`COLLABORATOR`、`CONTRIBUTOR`、`FIRST_TIME_CONTRIBUTOR` など）を指定できます。この設定は`repos[]`、`owners[]` と `people[]` より優先されます。

```json
{
  "model": "@daily",
  "pools": {
    "daily": {
      "strategy": "failover",
      "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"]
    },
    "heavy": {
      "strategy": "failover",
      "models": ["upstream/claude-opus-4-1"],
      "effort": "high"
    }
  },
  "routes": [
    {
      "name": "bots-fast",
      "authors": ["@*bot*"],
      "model": "deepseek/deepseek-chat",
      "intensity": "light",
      "effort": "low"
    },
    {
      "name": "external-contributors",
      "authors": ["CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR"],
      "intensity": "heavy",
      "effort": "high"
    },
    {
      "name": "core-org",
      "repos": ["my-org/*", "!my-org/legacy-*"],
      "model": "@heavy"
    }
  ]
}
```

任意のリポジトリ、PR 作成者、ロールの組み合わせで、有効な設定と適用元のルールを確認できます。

```sh
margo config explain --repo my-org/service --author guest-dev --role CONTRIBUTOR
```

## 所有者とリポジトリの設定および日次トークン予算

**リポジトリ** でユーザー、組織またはリポジトリを選択します。最上位の `owners[]` は GitHub ユーザーまたは組織が所有するリポジトリの既定値で、今後追加されるものにも適用されます。`people[]` は PR 作成者の設定です。自動検出の対象は `watch.owners` が決めます。所有者の設定や解除では監視リストと個別のリポジトリ設定を維持します。`owners[].include_forks` は検出時の `watch.include_forks` を上書きします。

**リポジトリ → 監視を追加** で所有者のリポジトリを自動検出するか、単一のリポジトリを監視します。**レビュールール → ルール一覧** で順序を変更し、**レビュールール → PR 作成者** で作成者の既定値を設定します。監視を始める前に **レビュールール → ルールの試算** でリポジトリと作成者を指定して確認できます。相談するにはサイドバーの **アシスタント** を開きます。

**公開方法** のスイッチで変更するのは `watch.auto_post` だけです。オンとオフを切り替えても、`repos[].auto_post`、`owners[].auto_post` と `routes[].auto_post` に明示した値は維持されます。**今すぐ全停止** は既定の自動公開をオフにし、自動公開を許可する例外をすべて解除します。下書きのみを明示した設定は残ります。自動公開の範囲を広げるには、GitHub アカウントの検証と対象範囲の確認が必要です。

項目ごとに実行時の指定、値を指定した最初の一致ルール、`repos[]`、`owners[]`、作成者設定（モデルと推論の強度のみ）、全体の既定値の順に適用します。`owners set` と `repos set` では `model`、`effort`、`intensity`、`plan`、`timeout`、`idle_timeout`、`language`、`max_lines`、`inline_min_severity`、`tokens_per_day`、`auto_review`、`auto_post` を設定できます。`generated_globs` は JSON で指定し、3 階層の除外パターンを併用します。

明示的なルールで決まらない場合、`auto_review` で自動レビューの実行またはスキップを決めます。`auto_post` は公開を個別に制御します。両方のフラグと `--include-forks` は `on`/`true`、`off`/`false`、継承に戻す `inherit`/`default` を受け付けます。明示した値は上位の変更後も維持されます。所有者の日次予算は全所有リポジトリで共有し、全体と個別の予算も適用されます。

```sh
margo owners set acme --include-forks off --auto-review off --auto-post off --tokens-per-day 2M
margo owners list --json
margo repos set acme/app --auto-review on
margo config explain --repo acme/app --author reviewer --requested=false --json
margo repos set acme/app --auto-review inherit
```

以下では acme の自動レビューを既定でオフにし、acme/app でオンにします。`repo.auto_review` と `review.decision` を比較し、`source` で適用元を確認します。`owners list` は明示した設定だけを表示します。`margo owners clear acme` で所有者の上書きをすべて解除できます。

```sh
# リポジトリ別にモデル、レビュー設定、日次トークン予算、自動投稿ポリシーを指定
margo repos set my-org/service --model @heavy --effort high --timeout 20m --idle-timeout 3m --language en --tokens-per-day 2M --auto-post false

# 設定済みリポジトリを一覧表示し、default/unlimited で個別の上書きを解除するか、すべてのレビュー上書きを解除
margo repos list
margo repos set my-org/service --tokens-per-day unlimited --auto-post default
margo repos clear my-org/service
```

`margo config limits` で、自動監視のグローバル上限（`watch.limits.per_hour`、`watch.limits.per_day`、`watch.limits.tokens_per_day`）を設定できます。日次トークン予算には接尾辞（`k`、`M`、`B`）や `unlimited` / `0` を使えます。予算はローカル時刻の暦日ごとに、自動監視によるレビューに適用されます。手動レビューは引き続き実行できます。当日のトークン使用量とリポジトリ別の内訳は `margo serve status` で確認できます。

```sh
margo config limits --per-hour 5 --per-day 30 --tokens-per-day 10M
margo config limits --tokens-per-day unlimited
margo config explain --repo my-org/service
margo serve status
```

`max_lines` は変更行数の上限です。全体で `0` または未設定なら無制限です。所有者やリポジトリでは `0`、`default`、`unlimited` で継承に戻します。負の値は無効です。この上限は自動監視によるレビュー、トレイからの個別再試行、一括再試行、`margo jobs retry` に適用されます。トレイまたは `margo pr` で新たに開始する手動レビューは対象外です。Margo が実際にレビューする差分の追加行数と削除行数を合算します。ロックファイル、生成ファイル、バイナリなど、レビューから除外されたファイルは数えません。上限を超えた PR はモデルを呼び出す前にスキップされ、`too_large` として記録されます。同じ HEAD は再試行せず、新しいコミットが追加された時点で再判定します。

```sh
# 変更が 5000 行を超える PR の自動レビューをスキップ
margo repos set my-org/service --max-lines 5000

# リポジトリの設定を継承に戻す
margo repos set my-org/service --max-lines unlimited
margo config explain --repo my-org/service
```

新しいコミットや上限の変更があっても、`too_large` と記録された試行 ID は `margo jobs retry` で再試行できません。自動監視は新しいコミットを再判定します。行数上限を適用せずに現在のコミットをレビューするには、`margo pr` で手動レビューを開始してください。

全体が 100 行、所有者が 500 行、リポジトリが 5000 行の場合、リポジトリ設定の解除で 500 行に戻り、所有者の上限も解除すると 100 行に戻ります。

GitHub の見出しは5種類で、自動処理の判定は3種類です。`approved` は「マージを推奨」、今回の指摘がある場合は「マージを推奨（指摘あり）」です。`needs-decision` は「マージ前に要確認」、レビューが未完了の場合は「現時点では判断できません」です。`changes-requested` は未完了でも「修正後のマージを推奨」と表示します。

自動処理用に先頭2行を `Review:` と `Reviewer:` に固定し、その下にマージの判断を表示します。各指摘の発生条件、実際の挙動、再現手順はインラインまたは本文のどちらか一方に記載します。マージ判断の直下には AI レビューの注意書きを常に表示します。概要と重大度別の集計は本文に表示し、再現手順と履歴は個別に展開できます。既存のスレッドで解決を報告した指摘も総数に含みます。

`inline_min_severity` を `none` にすると、重大な指摘を含む投稿対象の全件を、レビューごとに一つの要約にまとめます。インラインスレッドが作成されないため、個別の `/margo recheck` は使えません。

同じ基準をレビュー本文にも適用します。基準未満の指摘と未解決の再確認項目は、エラーを含めて折りたたみます。`none` ではすべての指摘を折りたたみます。マージの推奨、AI に関する注意書き、PR の概要と件数は表示されます。判断を求める質問は、最終判定が要確認の場合のみ表示されます。

`inline_min_severity` は、インラインコメントとして投稿する指摘の最低重大度です。`critical`、`error`、`warning`、`info`、`none` を指定できます。既定値は `warning` です。その場合、`info` の指摘は別々のインラインコメントや通知ではなく、レビュー要約の折りたたみ可能な `<details>` 欄に入ります。`info` に設定すると、すべての指摘をインラインにする従来の動作に戻せます。リポジトリ、所有者、全体の順で優先され、その値と出所は `margo config explain --repo` で確認できます。

レビューの判定にはすべての指摘が引き続き反映されます。ローカルの下書き、トレイの詳細画面、`margo drafts preview` では、折りたたみ欄に入る指摘が表示で区別されます。投稿済みのレビューには投稿時点のしきい値が保持されるため、後で設定を変えても既存の履歴や投稿結果の照合用プレビューは変わりません。

**全体設定 → 公開方法** で **行内コメントの下限** を指定します。上書きする場合は **リポジトリ** で所有者またはリポジトリを選び、**モデルとレビュー方法** を開きます。

```sh
# 指摘の多いリポジトリで warning と info の指摘を要約の折りたたみ欄にまとめる
margo repos set my-org/service --inline-min-severity error

margo repos set my-org/service --inline-min-severity none

# リポジトリの設定を継承に戻す
margo repos set my-org/service --inline-min-severity default
margo config explain --repo my-org/service
```

`conservative_filter` は重複排除後の軽量な保守的二次検証を制御し、`bug`・`security`・`investigate` のすべての指摘を評価対象として既定で有効（`true`）です。指摘が 0 件の場合はモデル呼び出しを行わず、通常は推論強度を `low` に抑え、エラー時は fail-open で元の結果を保持します。主要な安全性・互換性カテゴリの削除を拒否し、リポジトリ内の矛盾根拠がない純粋な外部依存・バイナリアセット推測は削除します（リポジトリ内の根拠に基づく問題への外部依存削除・格下げはハードガードで阻止します）。部分的に外部検証が必要な指摘や未変更コードの既存指摘は `investigate` に格下げできます。無効にするには `config.json` に `"conservative_filter": false` を設定します（`margo config explain` で確認可能）。

`margo pr` と `margo post` には GitHub の資格情報が必要です。`margo serve` と `margo-tray` は資格情報がなくても起動できるため、起動後にトレイの **設定** にある **GitHub 接続** または CLI で、Margo 専用の GitHub アカウントにログインするか既存のログインを取り込めます。CLI では `margo github login --web`、`margo github import [login]`、`printf '%s\n' "$TOKEN" | margo github login --token-stdin` を使えます。専用の資格情報は OS の資格情報ストアの Margo 専用領域に保存され、ターミナルの既定の `gh` ログインは変わりません。`margo-tray` や `margo github use` によるアカウントの切り替えは、`margo serve` を再起動せずに反映されます。`github.user` が未設定なら `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` の順に参照します。`github.user` が設定されていて、Margo 用の資格情報が保存されていない場合は、`gh auth token --hostname github.com --user <user>` にフォールバックします。

自動レビューの対象を絞り込む際、`watch.authors` が未指定または `null` なら `OWNER`、`MEMBER`、`COLLABORATOR` が使われます。`CONTRIBUTOR` も指定できますが、既定値には含まれません。明示的な空のリストは、どの作成者にも一致しません。未知のロールや前後に空白のある値が含まれている場合は、リストを修正して確定するまで自動判定を一時停止します。トレイがロールを暗黙に除外することはありません。

大規模な変更をレビューする際、計画が 1 ターンで完了し、入力の 80% 以上がキャッシュにヒットした場合は、調査履歴の圧縮効果を確認します。削減量が小さければ同じ接続先で元の履歴を再利用します。各ワーカーの上限は引き続き適用し、別の接続先には圧縮した履歴を渡します。

### プロンプトキャッシュの確認

`metrics.json` の各エージェントの `prompt_reuse` には、入力使用量の報告がある完了ターンについて、入力（キャッシュ書き込みを含む `input`）とキャッシュ読み取り（`cache_read`）が記録されます。`first` は最初のターンです。連続した計測では両ターンの入力の小さい方を `prior_sized`、増加分を `growth` とし、読み取りは前者から割り当てます。長さだけで内容の一致は判断できません。再開時や直前の計測が欠けた場合は `unpaired` です。失敗したリクエストも含む合計使用量は `usage.json` を参照してください。

計画段階の `agents[].planner_outputs` には、ツールを呼び出さずに返した各回答の受理、形式の自動修正、検証に失敗したフィールドやエラーの種類を順に記録します。回答本文は含みません。通常のツール呼び出しは再回答に数えません。

計画と方向別レビューでは、調査から引き継いだ変更の手がかりや同じチェックリストを参照できます。内容や適用範囲が異なる場合や履歴がない場合は全文を含めます。

## レビュー範囲と計画

Margo は追加行と削除行を合算し、変更が 3,000 行を超えるファイルを除外します。残りの変更が合計 20,000 行を超える場合、テスト、ドキュメント、データ、大量削除よりも実装コードを優先します。残存する実装ファイルの変更は、削除が 400 行を超え、追加が削除 10 行につき 1 行以下の場合に限り、大量削除として扱います。手動レビューと自動レビューの両方にこの制限が適用されます。自動レビューの対象を絞り込むには、別途 `max_lines` を設定できます。

リベース後、サイズ超過で新たに除外されたファイルや、除外対象のパッチに変更がある場合、Margo は変更なしとしてレビューをスキップしません。除外済みのパッチが同一であれば、そのファイルだけを理由にレビューを実行することはありません。通常のプッシュでもリベースでも、前回投稿したレビューでサイズ超過により除外したファイルが対象に戻ると、Margo は全体を再レビューします。増分レビューで小さな編集を確認できても、PR のパッチ全体が上限を超えている場合があります。Margo は投稿済みの下書きにその情報を別途保存し、Git が検出した名前の変更を追跡します。一時的に生成ファイルとして除外された場合も、再び対象になった時点でパッチ全体を確認します。旧バージョンの下書きから対象範囲を確実に復元できない場合は、PR 全体をレビューして対象範囲を確認します。そのレビューを投稿すると、増分レビューを再開できます。

調査のターン設定がすべて空欄または 0 の場合、変更規模に応じてまとめとツールなしの回答を促します。小規模では 2、5 ターン後、中規模では 4、8、大規模では 6、11、特大では 10、15 ターン後です。回答と補完を含めて既定の上限は 20 ターンです。いずれかを正の数にすると、すべての規模で共通の設定を使います。トレイの **設定** の **詳細設定** または設定ファイルのトップレベルの `"survey_turns": {"first_reminder": 10, "second_reminder": 15, "max": 20}` が適用されます。省略または0で既定値を使います。上限だけを変更すると、およそ半分と4分の3で通知します。初回通知は再通知より前、再通知は上限の3ターン以上前に設定します。上限の最小値は5です。最後の2ターンはツールなしの回答用です。時間やコンテキストの制限により早く終了することもあります。

各レビュー方向は個別に数え、既定では10ターン完了後に初回通知、その後は5ターンごとに進捗確認を促します。方向別レビューのターン数に上限はなく、通知後もツールを使えます。 **設定** の **詳細設定** または設定ファイルのトップレベルの `"reviewer_turns": {"first_reminder": 10, "interval": 5}` で設定します。省略または0で既定値を使います。再開時は完了済みのターン数を引き継ぎます。時間、コンテキスト、キャンセルの制御は引き続き有効です。

調査の最後の **Open questions** セクションが空の場合や、回答が途中で切れた可能性がある場合、Margo は残りのターン数とコンテキストの範囲内でツールを無効にして一度だけ補完を試みます。同じ見出しが複数ある場合、最後のセクションに本文が必要です。`N/A` という回答も有効です。補完時には、必要な推論予算を含め、プロバイダーが実際に適用する出力上限に応じて空きを確保します。補完に必要な余裕がない場合や、補完後も回答が不完全な場合は、計画に進まず再試行可能なエラーを返します。

計画時の推論強度は既定で `medium` です。明示的な設定により変更される場合があります。計画では評価の前にレビューの観点を列挙し、変更に関わるサブシステム、エントリーポイント、独立した障害モードに応じて必要なだけ観点を分割します。観点数に上限はありません。各観点では一つのリスクに絞り、具体的な質問を三つまで挙げます。

レビュー対象の変更が 1,200 行を超えるか、ファイル数が 25 を超える場合は、異なる観点が少なくとも二つ必要です。空の項目や重複する作業は数えません。明示した `files` の項目が一つでも一致すれば、質問に含まれる他のファイル名で対象範囲が広がることはありません。一意のファイル名、変更前のパス、同じファイルの完全なパスは同一の範囲を指します。保存済みの計画を復元する際に観点の削除や番号の振り直しが必要な場合は、計画を立て直します。計画の出力形式が無効なときに単一の **Full Change Review** に切り替えられるのは、小規模と中規模の変更だけです。キャンセル、タイムアウト、プロバイダーのエラーでは切り替えません。

## インラインでの再確認と要件に関する議論

`margo serve` が監視対象のオープン PR にインラインの指摘を投稿した後、権限のある参加者は、空コミットをプッシュせずに現在のコミットで指摘を 1 件だけ再確認できます。Margo が投稿した元のインラインスレッドに、`/margo recheck` を単独の行として返信します。次の行には反証やコードの場所を任意で添えられます。

```text
/margo recheck
呼び出し元は writeLocked を呼ぶ前に、すでに s.mu.Lock() でロックを取得しています。
```

- **コマンドの対象と投稿元**：追跡対象は、監視中のオープン PR に、このローカル Margo インスタンスが現在の GitHub アカウントで投稿したインラインスレッドだけです。通常の返信、`@` メンション、Markdown の引用、コードブロックやインラインコード、ほかのボットやインスタンスのスレッド、PR 全体へのコメントは再確認の対象外です。
- **実行権限**：`/margo recheck` を実行できるのは、人が使う GitHub アカウント（`type == "User"`）のうち、現在の PR の作成者か、リポジトリの `maintain` または `admin` 権限を確認できた共同作業者です。ボットアカウント、Margo 自身の返信と処理結果の通知、権限のないユーザー、権限を確認できないリクエストは無視されます。返信本文は信頼できない調査資料としてのみ扱い、権限や投稿設定には反映しません。
- **ポーリング・予算・無効化**：新しい返信を探すのは、Margo がこのインスタンスで作成したアクティブなスレッドがある監視対象リポジトリだけです。5 分ごとにリポジトリ単位の差分取得 API（`GET /repos/{owner}/{repo}/pulls/comments`。更新のない区間では条件付きリクエストに `ETag` を再利用）を使います。読み取りには低優先度のキューを使い、通常のレビューの読み取りを優先します。監視を一時停止するとポーリングも止まります。通常の返信でモデルが呼び出されることはありません。明示的な `/margo recheck` は対象の `Recheck` 工程だけを実行し、Survey、Planner、すべてのレビュー担当エージェントを実行し直すことはありません。同一スレッドで短時間に届いたリクエストはまとめて処理し、処理済みコマンドの編集は無視します。同時実行枠、時間・日ごとのレビュー上限（`watch.limits.per_hour`、`watch.limits.per_day`）、日次トークン予算（`watch.limits.tokens_per_day`、`owners[].tokens_per_day`、`repos[].tokens_per_day`）は自動監視と共用します。`config.json` で `{"watch":{"followup":false}}` を設定すると、通常のプッシュに対するレビューとローカル履歴を維持したまま、返信のポーリングとコマンド実行を無効にできます。設定は `margo config explain` で確認できます。
- **投稿時の動作**：個別の再確認で更新するのは指定された指摘だけです。現在のコードやテストを根拠として `rebutted`、`resolved`、`open`、`unclear` のいずれかを記録し、未解決のほかのブロッカーや PR 全体のレビュー基準は維持します。返信には有効な自動投稿ポリシー（一致する `routes[].auto_post`、次に `repos[].auto_post`、`owners[].auto_post`、最後にグローバルの `watch.auto_post`）、現在の投稿アカウント、レビュー言語が適用されます。実行前と投稿前に、PR の状態、`HEAD`、アカウント、権限、スレッドの状態を再確認します。自動投稿がオフの場合やスレッドがすでに解決済みの場合は、確認待ちの返信をローカルの下書きとして残します（`margo drafts preview`、`margo post`、`margo discard`）。GitHub のスレッドを解決済みにしたり再開したりする操作は手動で行います。タイムアウトや再起動後は投稿意図とマーカーを照合するため、各リクエストへの返信は最大 1 件です。
- **要件のコンテキスト**：PR レビューでは、GitHub の正式なクローズ対象 Issue のリンクと、PR の説明にある同一リポジトリの参照を、件数を限定した要件一覧にまとめます。読み取り専用ツール `read_discussion` を使えば、アクセスが許可された関連 Issue と現在の PR のコメントを必要に応じてページ単位で参照できます。本文の上限は 8,000 文字です。クローズ対象と要件の Issue を優先し、残りを言及された他の Issue に配分します。関連 PR の本文は必要に応じて取得します。一覧での省略は読み取りエラーを意味しません。

## レビューの制限時間と再試行

サービスのジョブ全体の制限時間は `watch.job_timeout` で、既定は 45 分です。フラグ、ルート、リポジトリ、全体設定のいずれにも `timeout` がない場合、準備後の残り時間の 80% をレビューの実行時間に割り当てます。`0s` を明示すると実行時間のタイマーが無効になります。ワーカーの待機中もジョブ全体の制限は有効です。

テキスト、推論、ツール呼び出しの新たな出力があるとアイドルタイマー（`idle_timeout`、既定 2 分）がリセットされます。ハートビートや使用量の通知ではリセットされません。出力が続く限り、レビューとジョブの制限時間内で処理を続けます。ターンごとの時間制限はありません。2 回失敗してリクエストの合計時間がアイドル制限に達すると、その接続先での再送を打ち切ります。

同一 PR の同じコミットに対する自動試行の合計時間は、ジョブ制限時間の 1.5 倍までです。失敗、タイムアウト、中断した試行の実行時間を算入します。計画的なサービスの引き継ぎでは、再試行回数と残り時間を維持し、使用済みトークンは引き続き集計します。新しい手動リクエストには独立の時間枠があります。30 分以上かかった試行が失敗すると、再試行まで少なくとも所要時間の 6 分の 1（最大 15 分）待ちます。HTTP 401 が続く場合は接続先ごとに 2、4、8、16 分と待機時間を延ばし、成功するとリセットします。

## CLI の使用例

```sh
# ローカル差分のレビュー（--fresh で保存済みチェックポイントを使わずに実行）
margo
# 作業ツリー（ステージ済み・未ステージ・未追跡の変更）を merge-base(main, HEAD) と比較
margo review --base main
margo review --base main --fresh
# コミット済みの変更のみ: merge-base(main, HEAD)..HEAD
margo review --base main --head HEAD

# GitHub PR の下書きを扱う
margo pr 'owner/repo#123'
margo pr 'owner/repo#123' --fresh
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# バックグラウンドサービスとレビューの実行履歴
margo serve
margo serve status
margo jobs
margo pr 'owner/repo#123' --queue --json
margo jobs <request-id> --json
margo jobs wait <request-id> --timeout 2h --json
margo jobs retry <attempt-id>
```

新たな `margo pr --queue` は手動実行の優先度を維持し、監視対象の PR に現在の自動投稿ルールを適用します。下書きだけを残すには `--queue --draft-only` を指定します。フォアグラウンドの実行、手動再試行、既存の依頼や下書きは対象外です。CLI とサービスの両方を更新してください。

キュー待ちで `attempt_id` が空でも、`pr --queue --json` と `jobs retry --json` は `request_id` を返します。`jobs` で状態を確認し、`jobs wait` で同じリクエストの自動再試行を追跡できます。同じオプションで再送して既存のリクエストを再利用した場合、Ctrl-C で待機だけを終了します。旧サービスでは、明示的に返された試行 ID のみ追跡できます。

サービスの再起動時、`margo pr` と `margo jobs wait <request-id>` は最長 1 分間再接続を試み、同じリクエストの PR とアカウントを確認します。レビューを再送することはありません。キューに残っていることを確認できたら通常の待機に戻ります。`jobs wait` の `--timeout` の期限は変わりません。試行 ID での照会は、引き継ぎ時の中断を含め、指定した試行の結果だけを返します。

コマンド一覧は `margo --help`、個別のフラグや例は `margo help <command> [<subcommand>]`、実際に適用される既定値と優先順位は `margo config explain` で確認できます。

主な動作仕様：

- **統合レビュー処理**：レビューは共通の処理で `Survey -> Planner -> Parallel Directions -> Recheck` を実行します。1 回のレビュー内では、すべてのエージェントがバイト単位で同一の L0–L2 プロンプトキャッシュプレフィックス（`prompts/system.md` とツール定義、`prompts/context-repo.md`、`prompts/context-change.md`）を共有し、内部の推論と工程間の引き継ぎには英語を使います。ユーザー向けの出力には設定された言語（`zh`、`en`、`ja`）を使います。モデルのコンテキスト上限に近づくと、決定的な安全機構が大きすぎるツール結果を切り詰め、処理を締めくくる出力のサイズを制限します。フルレビューでは構造化された成果物 `metrics.json`、`usage.json`、`manifest.json` が生成されます。`margo-tray` はローカルサービス API を経由し、ワーカーのストリームをリアルタイムで表示し、期間別の使用量を確認できます。
- **再開可能なチェックポイント**：レビューでは、入力のフィンガープリントにひもづけて 2 層のチェックポイントを保存します。一方は `survey`、`planner`、観点ごとの `reviewer`、`recheck` の工程単位、もう一方は同じモデルエンドポイントでのエージェント内のターン単位です。処理の中断、一時的な障害の再試行、`margo serve` の再起動、`@pool` のフェイルオーバー時には、完了済みの作業から自動的に再開します。`margo review`、`margo pr`、`margo jobs retry` に `--fresh` を追加すると最初から実行します。差分が変更されると以前のチェックポイントは自動的に無効になります。旧設定の `plan: "groups"` や `intensity` も互換性のため指定でき、実行時は統合レビュー処理が使われます。
- `watch.wait_for_checks` を有効にすると、自動レビューは「CI チェックが存在しないことを確認済み」と「CI チェックを読み取れない状態（403/404 など）」を区別します。チェックが失敗または読み取り不能の場合はレビューを開始しません。サービスの稼働中、同じ HEAD を最大 24 時間にわたって再確認します。待機間隔は監視間隔から始まり、最長 1 時間まで倍増します。設定された監視間隔やレート制限による待機がそれより長い場合は、長い方に従います。一時停止中はこの読み取りも止まります。再試行が終了したら、手動レビューを依頼するか、新しいコミットをプッシュしてください。CI が実行中であることを確認できた場合は別の扱いとなり、HEAD を最初に検出してから最大 30 分待ちます。
- `watch.who: requested` は個人宛てのレビュー依頼を追跡します。チームの所属から個人への依頼を推定することはありません。自動投稿の前に対象条件から外れた場合、下書きはローカルに残ります。レビュー依頼が復元されても既存の下書きは自動投稿されません。
- 手動 PR レビューの下書きはローカルに残ります。監視と一括再試行の自動投稿には、一致する `routes[].auto_post`、`repos[].auto_post`、`owners[].auto_post`、全体の `watch.auto_post` の順で設定を適用します。再試行可能な監視タスクはチェックポイントの完了済みの作業を再利用し、最大 `watch.max_retries` 回（既定 3 回）再試行します。
- モデル提供元による拒否やストリームのアイドルタイムアウト（`StreamIdle`）などの上流の障害では、試行は失敗し、下書きは作成されません。どの観点も完了せずにレビューの実行時間を使い切ると、試行は失敗します。一部が完了していれば、時間やターンの上限に達しても、完了分の指摘がローカルの下書きに残ることがあります。失敗または途中で打ち切られた再確認では指摘を解決済みにできません。不完全な下書きは自動投稿されず、手動投稿でも `partial` または `failed` のレビューは `approved` になりません。
- 投稿の中断後に下書きが照合待ちになったら、`margo post <draft-id> --reconcile` で元のレビュー投稿を照会し、重複投稿を避けます。
- 互換性がある更新では、新しい CLI で `margo serve restart` を実行します。新しいプロセスが設定を確認し、書き込みの完了と旧サービスのジャーナルの終了を待って引き継ぎます。キューと検出の一時停止設定は維持されます。実行中の試行は中断として記録され、互換性のあるチェックポイントから再開されます。未完了のモデル呼び出しは再実行される場合があります。コマンドは新しいサービスの準備が整うまで待ちます。稼働中のビルドは `margo serve status` で確認できます。
- ローカル API 4 では、バックグラウンドサービス `margo serve` と `margo-tray` を同じビルドに同時に更新する必要があります。旧 API から更新する場合は、レビューの終了を待ち、トレイを終了し、`margo serve stop` でサービスを停止して状態ディレクトリをバックアップします。両方の実行ファイルを置き換え、`margo gui` で起動して `margo serve status` でビルドを確認します。旧クライアントで保存すると、所有者や自動レビューの設定が失われるおそれがあります。
- 互換性のある更新では、UI の変更はトレイを別途再起動して反映します。引き継ぎに対応していない旧サービスから初めて更新する場合や、API または状態形式が変わる場合は、作業の完了を待ち、サービスとトレイを停止して状態ディレクトリをバックアップしてから更新してください。

## ファイルシステムバックエンドと LayerFS

必須の外部ランタイムは Git のみです。ファイルシステムバックエンドは `config.json` のトップレベルの `fs` ブロックで設定します。

PR とコミット範囲は既定で `git-tree` から固定コミットを読み取り、準備に失敗すると `local` を使います。ローカル変更は現在の作業ツリーを読み取ります。固定するには `margo review --fs layerfs` を明示します。

コミットの `local` レビューは専用の作業ツリーを再利用します。同時レビューは別々のディレクトリを使います。返却時や整理時に未使用のソースを各リポジトリに一つ、合計 16 件、5 GiB、24 時間まで非公開キャッシュに保持します。 これらは回収目標です。使用中または所有を確認できないスロットはスキップします。回収に失敗した場合は警告を記録し、次回の整理で再試行します。全スロットが安全に使えない場合は一時作業ツリーを使います。

`layerfs` の準備時は LayerFS、Git オブジェクト、専用作業ツリーの順に試します。対象の画像などが 128 件以上の場合は Git を使います。同期失敗時は最長 30 分間待ちます。厳格モードは対象外です。

```json
{
  "fs": {
    "backend": "layerfs",
    "layerfs": {
      "command": "docker",
      "args": ["exec", "-i", "margo-layerfs", "layerfs"],
      "root": "/data/layerfs",
      "sync_timeout": "60s",
      "call_timeout": "15s"
    }
  }
}
```

`margo review` または `margo pr` に `--fs` を指定して、バックエンドをコマンド単位で上書きできます（`local`、`git-tree`、`layerfs`、または CLI 専用の `layerfs-strict`）。`layerfs-strict` はバックエンドエラー時にフォールバックせず、その場で失敗します。このモードの PR レビューはフォアグラウンドで実行され、結果をローカルに出力します。サービス履歴や下書きには保存されません。サービス API と `--queue` はこのモードを受け付けません。依存関係を検索する際は固定したコミットを優先し、ローカルにインストールされたファイルで補う場合はその出所を表示します。途中で打ち切られた読み取りを安全に再開するには、LayerFS が連続したバイトオフセットとそれを裏付ける証明を返す必要があります。LayerFS を有効にした後は `margo doctor` で設定を確認できます。

[LayerFS v2.0.0](https://github.com/Ephemeral-AI-Lab/layerfs/tree/1a8d46c24de70d217fa95e510c85beb2575ecfc6) をソースからビルドしてください。Margo は MCP や FUSE を介さず、2.x の JSON CLI を直接呼び出します。`fs.layerfs.command` には実行ファイルのパスを指定できます。`docker` などのラッパーを使う場合は `fs.layerfs.args` と組み合わせます（`args` を設定する場合は `command` が必須）。空欄の場合は Linux/macOS では `PATH` から探し、Windows では WSL2 から起動します。ディストリビューションは `fs.layerfs.wsl_distro` で指定します。`fs.layerfs.root` は LayerFS ストアのパスです。WSL のストアは `/mnt` ではなく、`$HOME/.cache/margo/layerfs` など Linux 側のネイティブファイルシステムに置いてください。

`docker exec` または `podman exec`（`args[0] == "exec"`）を使う場合、Margo は `exec` の直後に `-e LAYERFS_CALLER=margo` と `-e LAYERFS_ROOT=<root>` を自動で追加します。`LAYERFS_ROOT` が `-e` / `--env` で渡されている場合は、既存の指定が使われます。新規プロジェクトはコンテナ内で `/bin/sh` と `mktemp -d` を使って初期化します。`ssh` の場合、Margo は引数を POSIX シェル向けにクォートし、`LAYERFS_CALLER=margo` と `LAYERFS_ROOT=<root>` を自動で転送します（リモートコマンドに設定済みの値はそのまま使われます）。ほかのカスタムリモートラッパーでは、必要に応じて `LAYERFS_ROOT` をリモートコマンドまたはリモート環境に設定してください。リモートプロジェクトの自動初期化は WSL2、`docker` / `podman exec`、`ssh` に対応します。Margo が管理する `margo/layerfs` キャッシュには追跡対象ファイルの内容が含まれます。公開せずに扱ってください。キャッシュは Git から再作成できます。SQLite の WAL を NORMAL モードで使う場合、電源断時のデータ耐久性は保証されません。

外部ストアを使う場合は `margo review --layerfs-root /home/me/layers --layerfs-project shop/api --layerfs-branch feature` を実行します。`--base` を指定しなければ分岐点から比較します。特定の 2 つの参照を比較するには、ブランチの指定を `--base A --head B` に置き換えてください。外部プロジェクトのレビュー対象はコミット済みのデータのみで、Git へのフォールバックはありません。LayerFS は外部ストアの検索でバイナリを対象外とし、大きなパッチを省く場合があります。省略されたパッチについては、Margo がサイズを理由とする除外として表示します。管理対象のスナップショットでは 8 MiB を超える Git blob をスキップするため、検索で一部のファイルが見つからないことがあります。Git で完全な検索範囲が必要なら `--fs local` または `--fs git-tree` を使ってください。

## ライセンス

Copyright 2026 klarkxy. Apache License, Version 2.0 に基づいて公開しています。詳細は [LICENSE](../LICENSE) をご覧ください。
