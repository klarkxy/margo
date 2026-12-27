# Margo ユーザーガイド

[はじめに](README.ja.md) · [詳細リファレンス](reference.ja.md) · [English](guide.md) · [简体中文](guide.zh-CN.md)

- [モデルに接続する](#connect-a-model)
- [PR をレビューして公開する](#review-and-publish-a-pr)
- [自動レビューを設定する](#set-up-automatic-reviews)
- [エージェントやスクリプト向けの CLI](#cli-for-agents-and-scripts)
- [トラブルシューティング](#troubleshoot)

<a name="connect-a-model"></a>

## モデルに接続する

**モデル**でプロバイダーの画面を開き、接続先と API キー、またはキーを保存した環境変数の名前を登録します。接続を確認してから、ツール呼び出しに対応するデフォルトモデルを選びます。レビューを開始する前に、保留中の設定変更を適用してください。UI とレビューの言語は**設定**で切り替えられます（`ja`、`en`、`zh`）。

| 組み込みプリセット | ベース URL | プロトコル |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `openai-responses` |
| `anthropic` | `https://api.anthropic.com` | `anthropic` |
| `deepseek` | `https://api.deepseek.com/v1` | `openai-chat` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` | `openai-chat` |
| `magpie` | `http://127.0.0.1:3425/v1` | 自動 |

OpenRouter など、ほかのプロバイダーやゲートウェイにはカスタムのベース URL とプロトコルを指定します。リモートの接続先には HTTPS を使い、ループバックアドレスでは HTTP も利用できます。Magpie プリセットはローカルゲートウェイを指します。明示的なキーやキー用の環境変数を設定せずに接続すると、検出したローカルインスタンスの利用を Margo に許可します。ゲートウェイの転送先も確認してください。

**データの流れ：**トレイはローカル API 経由でサービスに接続します。Margo はローカルで Git データを読み取り、PR の場合は現在の GitHub アカウントで GitHub からも情報を取得します。そのアカウントにはリポジトリへのアクセス権が必要です。レビュー用のプロンプトと推論に必要な情報は、選択したモデルのエンドポイントに送信されます。送信内容には差分、読み取り専用ツールで取得したソースの抜粋、リポジトリの指示、PR や関連 Issue の議論が含まれる場合があります。モデルプールやゲートウェイのルーティングにより複数の接続先へ送信されることもあるため、候補となるすべての送信先の利用許可を確認します。下書き、実行履歴、レビューの成果物はローカルに保存されます。自動投稿の設定が制御するのは GitHub への書き込みであり、モデルへの送信ではありません。

**キーの扱い：**モデルの API キーは OS の資格情報ストアに保存するか、環境変数から渡します。`config.json` に保存されるのは参照情報です。キーは選択したモデルの接続先への認証に使います。GitHub の資格情報は別に管理され、GitHub の読み取りと許可された書き込みに使われます。環境変数を利用する場合は、実行中のサービスにも渡してください。GUI ランチャーや起動済みのサービスは、現在のターミナルとは異なる環境を持つ場合があります。

<a name="review-and-publish-a-pr"></a>

## PR をレビューして公開する

1. **設定 → 公開**で GitHub にログインするか、既存の `gh` のログインを取り込みます。PR へのアクセス権を持ち、公開する場合は投稿権限も持つアカウントを使用します。Margo 専用のログインを使っても `gh` のデフォルトアカウントは変わりません。
2. **レビュー**で **PR をレビュー** を選択し、GitHub の PR URL または `owner/repo#123` を貼り付けます。監視対象外のリポジトリも指定できます。**実行**で進捗、失敗の理由、未確認の範囲を確認します。
3. **レビュー**に戻ってローカルの下書きを開きます。要約、指摘、レビュー範囲、設計方針の評価を確認します。`investigate` は未検証の情報としてローカルに残ります。インラインコメントの重大度のしきい値により、公開可能な指摘のうちどれがインラインになるかが決まり、それ未満の指摘は要約に含まれます。
4. 投稿内容をプレビューし、必要に応じて指摘を除外します。対象 PR とアカウントを確認してから投稿を確定します。GitHub に投稿しない場合は、下書きのままにするか破棄します。公開が中断して結果が不明な場合は、再投稿より先に元の投稿結果を照合してください。

<a name="set-up-automatic-reviews"></a>

## 自動レビューを設定する

まずはリポジトリを 1 つ選び、下書きをローカルに保存する運用から始めます。**リポジトリ**で監視対象に含め、どの PR が対象になるかをレビュールールで確認します。新規設定の既定ルールでは、接続中のアカウントが作成した PR が対象です。最初は条件に合う PR を選び、リポジトリを監視対象に含める前に、自動投稿の有効な設定を確認します。バックグラウンドサービスを起動しておくと、対象の PR を検出してレビューします。最初の結果は**レビュー**と**実行**で、モデルの消費量は**使用量**で確認できます。

| 開始方法 | 完了後の動作 |
| --- | --- |
| `margo pr --queue` | 監視対象の PR には自動投稿ルールが適用されます。下書きのみにするには `--draft-only` を追加します。 |
| トレイまたはフォアグラウンドの `margo pr` | 下書きは明示的に投稿するまでローカルに残ります。 |
| バックグラウンド監視、その PR の自動投稿はオフ | レビューを実行し、下書きをローカルに保存できます。 |
| バックグラウンド監視、その PR の自動投稿はオン | 対象の PR はアカウントに権限があれば自動投稿します。モデルの応答ストリームの停止（`StreamIdle`）を含む上流の障害では、試行は失敗し、下書きは作成されません。一部の観点が完了した後にレビューの実行時間を使い切ると、不完全な下書きがローカルに残ることがあります。 |

監視範囲と投稿アカウントを確認してから、自動投稿を有効にします。該当するルールの `auto_post` はリポジトリ設定（`repos[].auto_post`）より優先され、リポジトリ設定はグローバルの既定値（`watch.auto_post`）より優先されます。下書きのみで運用する場合は、3 つの階層を確認してください。`margo config explain` で有効な設定とその出所を調べられます。`/margo recheck` で行う個別の再確認には別の条件があります。[インラインでの再確認と要件に関する議論](reference.ja.md#インラインでの再確認と要件に関する議論)を参照してください。

<a name="cli-for-agents-and-scripts"></a>

## エージェントやスクリプト向けの CLI

CLI はトレイと同じリビジョンからビルドします。Windows（PowerShell）では `go build -o margo.exe ./cmd/margo` を実行し、`./margo.exe` で起動するか配置先を `PATH` に追加します。macOS/Linux では `go build -o margo ./cmd/margo` を実行し、`./margo` で起動するか `PATH` に追加します。以下は `margo` を直接呼び出せる前提です。

`margo --help` でコマンド一覧、`margo help <command> [<subcommand>]` で操作別のヘルプ（例：`margo help drafts preview`）を表示できます。`margo <command> --help`（例：`margo pr --help`）も使えます。対応するコマンドでは `--json` を指定します。stdout の JSON を解析し、終了コードを確認し、診断用に stderr も記録してください。JSON の形式はコマンドごとに異なり、エラーによっては stderr の診断のみが出ます。人向けの表や進捗、次のコマンドの案内文の代わりに JSON のフィールドを使ってください。

`MARGO_UI_LANG` で CLI ヘルプの言語を `en`（既定）、`zh`、`ja` から選べます。デスクトップ UI やレビュー報告書の言語とは別の設定です。コマンド名、オプション名、JSON フィールド名は変わりません。

**PowerShell**

```powershell
$env:MARGO_UI_LANG = 'zh'
margo help drafts preview
```

**POSIX**

```sh
MARGO_UI_LANG=ja margo help drafts preview
```

### モデルを設定して確認する

`--key-env` ではシェルやシークレット管理ツールが渡した環境変数を参照します。OS の資格情報ストアを使う場合は、キーをパイプで `--key-stdin` に渡します。どちらかを選び、プロバイダーの追加は一度だけ行います。モデル ID はアカウントで使えるものに置き換えてください。

```sh
margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
margo providers list --json
margo config validate --json
margo doctor --quick
```

資格情報ストアを使う場合のパイプは次のとおりです。

```powershell
$env:DEEPSEEK_API_KEY | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

```sh
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

カスタムの接続先には `margo providers add gateway --url https://gateway.example.com/v1 --protocol openai-chat --key-env GATEWAY_KEY` を使い、`margo models --set gateway/MODEL_ID` でモデルを選びます。`--protocol` を省略すると自動選択します。GitHub には `margo github login --web` または `margo github import`（`gh` が必要）で接続し、`margo github status --json` で確認します。専用アカウントを選択していない無人実行では、`GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` の順に資格情報を調べます。

### ローカルの変更や GitHub PR をレビューする

ローカル差分のレビューは対象リポジトリ内で実行します。`main` は実際のベースブランチに置き換えます。最初のコマンドは作業ツリー（ステージ済み、未ステージ、未追跡のファイル）を `HEAD` と比較します。残りの 2 つは指定ブランチと `HEAD` のマージベースを基準にし、最後のコマンドはコミット済みの変更のみを比較します。ローカル差分のレビューは結果を出力し、GitHub 用の下書きは作成しません。

```sh
margo review --json
margo review --base main --json
margo review --base main --head HEAD --json
```

手動 PR レビューの `margo pr 'owner/repo#123' --json` は完了まで待機します。キューに登録する場合は次のコマンドを使います。返された `request_id` を `REQUEST_ID` に、完了した実行の `draft_id` を `DRAFT_ID` に入れます。増分レビューで変更がない場合など、成功しても下書きが生成されないことがあります。`jobs wait` の終了コード `4` は待機時間の満了を意味し、ジョブが停止したとは限りません。同じ ID を確認するか再度待機してください。

```sh
margo pr 'owner/repo#123' --queue --draft-only --json
margo jobs wait REQUEST_ID --timeout 20m --json
margo drafts preview DRAFT_ID --json
```

プレビューの JSON には、対象（`owner`、`repo`、`number`、`head_sha`）、レビュー本文 `body`、インラインコメント `comments` が含まれます。プレビューは読み取り専用です。`margo post DRAFT_ID` でプレビューし、対話形式で投稿を確定できます。明示的な許可を得た非対話実行には `margo post DRAFT_ID --yes --json` を使います。`--drop` による除外はプレビュー時と投稿時で揃えます。`margo discard DRAFT_ID` はローカルの下書きを破棄します。公開が中断し、未照合の公開意図がある場合は `margo post DRAFT_ID --reconcile --json` で元の結果を確認します。新たなレビューは投稿しません。

自動レビューの設定や診断では、`margo repos set owner/repo --watch include --auto-post false` で監視対象に含め、リポジトリ単位の自動投稿をオフにできます。ルールによる上書きも確認します。`margo config explain --repo owner/repo --author octocat --role MEMBER --json` には対象 PR の実際の作者とロールを指定してください。サービスの状態は `margo serve status` で確認します。

<a name="troubleshoot"></a>

## トラブルシューティング

- **トレイのウィンドウが隠れている、またはオフラインになっている。** トレイメニューから Margo を開きます。サービスが起動しない場合は `margo serve status` で実行中のビルドとログの場所を確認します。CLI とトレイは同じリビジョンからビルドしてください。アップグレード時は両方を停止し、状態をバックアップしてから実行ファイルを置き換えます。
- **プロバイダーの接続確認が失敗する。** ベース URL、プロトコル、モデル ID を確認します。サービスからキーを参照でき、モデルがツール呼び出しに対応しているかを調べます。`margo doctor --quick` は接続確認、`margo doctor` はより詳しい検査です。`margo config path` で設定場所、`margo config validate` で設定の妥当性を確認できます。
- **PR の結果が出ない。** **実行**または `margo jobs REQUEST_ID --json` で実行記録を開きます。GitHub のアクセス権と、自動実行の場合は監視範囲、ルール、CI 条件、予算を確認します。不完全な結果は、確認できた範囲と失敗の詳細を読んでから、再実行や公開を判断してください。
- **すでに公開された可能性がある。** 下書きから元の投稿結果を照合して、重複投稿を防ぎます。

モデルプール、ルーティング、上限、チェックポイント、ファイルシステムについては[詳細リファレンス](reference.ja.md)を参照してください。
