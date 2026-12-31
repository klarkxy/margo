# Margo

<p align="center">
  <img src="assets/margo.png" alt="花のついた市松模様の帽子をかぶった Margo のクレヨン画" width="300">
</p>

[English](../README.md) · [简体中文](README.zh-CN.md)

Margo は Git の差分と GitHub のプルリクエスト（PR）を対象とする、ローカルファースト・CLI 中心のコードレビューエージェントです。レビューの実行、根拠のある指摘とレビュー範囲の確認、下書きの公開、バックグラウンドでの自動巡回までを `margo` CLI と `margo serve` デーモンで完結でき、開発者・スクリプト・コーディングエージェント向けに設計されています。オプションのデスクトップトレイアプリ（`margo-tray`）はローカル API 経由でサービスに接続し、稼働状況を確認する監視ダッシュボードとして機能します。

## CLI をインストールする

`PATH` の通った Git と [go.mod](../go.mod) に対応する Go ツールチェーンが必要です（C コンパイラは不要です）。

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

ローカルのチェックアウトからビルドすることもできます。

**macOS / Linux（POSIX シェル）**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo ./cmd/margo
```

**Windows（PowerShell）**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo.exe ./cmd/margo
```

ビルドしたバイナリを `PATH` に配置するか、`./margo` / `.\margo.exe` で実行します。コマンド一覧は `margo --help` で確認できます。

## クイックスタート

1. **モデルプロバイダーを設定する。** プロバイダーとツール呼び出し対応のデフォルトモデルを登録し、疎通を確認します。Margo はコードの抜粋を含むレビュー情報を設定先へ送信するため、対象リポジトリで利用許可された接続先を選んでください。詳しくは[プロバイダーの設定とデータの流れ](guide.ja.md#connect-a-model)を参照してください。

   ```sh
   margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
   margo doctor --quick
   ```

   出力に対象プロトコルの `system=true tools=true` が表示されることを確認してください（モデル検証に失敗しても `margo doctor --quick` は終了コード `0` を返す場合があり、watch 設定時に GitHub アクセス検証が失敗すると `1` で終了する場合があります）。OS の資格情報ストアに保存する場合は、`--key-env` の代わりに標準入力から `--key-stdin` へパイプで渡します（例：`printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat`）。キーリングのないヘッドレス環境では `--key-env` を使い、既存プロバイダーの上書きには `--replace`、OpenRouter や独自ゲートウェイには `--url` を指定します。

2. **ローカルの変更をレビューする。** 任意の Git リポジトリで実行できます（結果はローカルに出力され、GitHub 認証は不要です）。

   ```sh
   margo review --json                 # 作業ツリーと HEAD の差分
   margo review --base main --json     # 作業ツリーと merge-base(main, HEAD) の差分
   ```

3. **GitHub PR をレビューして下書きを公開する。** `margo github login --web` または `margo github import` で GitHub に接続します（どちらも `gh` と利用可能な OS キーリングが必要です）。キーリングのない環境では `GH_TOKEN`/`GITHUB_TOKEN`（`github.user` は未設定のまま）または `gh auth login` を使ってください。`margo pr` は必要に応じてローカルサービスを起動し、まずローカル下書きとして保存します。

   ```sh
   margo github status --json          # identity_error が空で verified_login が一致することを確認
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>               # 対話確認あり。スクリプト/エージェントは --yes --json を使用
   ```

   `margo github status --json` は `identity_error` が空でない場合も終了コード `0` で終了します（デーモンに接続できない場合はオフラインのローカル認証情報にフォールバックします）。投稿前に指摘、レビュー範囲、設計方針の評価を確認してください。公開せずにローカルへ残す場合はそのままにし、不要な下書きは `margo discard <draft-id>` で破棄できます。

4. **バックグラウンドで PR を自動監視する（オプション）。** リポジトリを監視対象に追加します。

   ```sh
   margo repos set owner/repo --watch include
   ```

   手順 3 の `margo pr` などでローカルサービスがすでに起動している場合、設定は自動で再読み込みされるため `margo serve status` で状態を確認できます。未起動の場合は、別ターミナルまたはサービスマネージャーでフォアグラウンドプロセスの `margo serve` を起動し、別のターミナルから状態を確認してください。

   ```sh
   margo serve                         # フォアグラウンドで常駐
   # 別のターミナルで実行:
   margo serve status
   ```

## デスクトップレビュー画面（オプション）

ローカル API 4 では、バックグラウンドサービス `margo serve` と `margo-tray` を同じビルドに同時に更新する必要があります。**PR レビュー** で対応が必要な項目を確認し、GitHub への投稿内容をプレビューできます。**リポジトリ** では実際の監視状況の確認、スキャンの実行、リポジトリごとのレビュー設定の上書きができます。**使用量** では推移を確認できます。CLI と自動化は単独でも利用できます。

サイドバーの **設定** から **全体設定** を開きます。**モデルとプロバイダー** でプロバイダーとプールを管理し、**全体設定 → モデルとプロバイダー → モデル別設定** で各モデルの上限を設定します。**リポジトリ → 監視を追加** では所有者名で自動検出を有効にするか、単一のリポジトリを追加します。対象を選ぶと個別に設定できます。フォークは既定で自動検出から除外されます。

**レビュールール** で順序を調整し、**レビュールール → PR 作成者** で作成者の既定値を設定し、**レビュールール → ルールの試算** で確認します。モデルと推論の強度は、実行時の指定、一致ルール、リポジトリ、所有者、PR 作成者、全体の既定値の順で優先されます。**アシスタント** はサイドバーから開きます。提案は **変更を適用** を押すと反映されます。

**公開方法** のスイッチは既定値だけを変更します。所有者、リポジトリ、ルールで明示した設定はそのまま有効です。既定の自動公開をオフにし、自動公開を許可する例外もすべて解除するには **今すぐ全停止** を選びます。自動公開の範囲を広げるには GitHub アカウントの検証と利用者の確認が必要です。

Linux ではグラフィカルセッションと GTK 3 が必要です。トレイアイコンの表示には AppIndicator ライブラリ（Debian/Ubuntu では `libayatana-appindicator3-1` など）をインストールしてください。以下のビルドコマンドは Margo ソースチェックアウトのルートで実行してください（CLI を `go install` で導入した場合は、先に `git clone https://github.com/klarkxy/margo.git && cd margo` を実行します）。

**Windows（PowerShell）**

```powershell
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS / Linux（POSIX シェル）**

```sh
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

両方の実行ファイルを同じ場所に置き、`margo gui` でウィンドウを開きます。**進行中** でレビュー中の PR を選び、**進捗** でタスクの行を開くと、レビューの観点、関連ファイル、報告済みの使用量、利用可能なワーカーのストリームを確認できます。ウィンドウを閉じるとトレイに格納されます。終了時はトレイメニューでサービスの停止または継続を選べます。端末からは `margo serve stop` で停止できます。

## 次に読む

- [エージェントやスクリプト向けの CLI](guide.ja.md#cli-for-agents-and-scripts) — ローカル差分のレビュー、PR のキュー登録、下書き公開、JSON の利用。
- [CLI エージェント向けスキル](../skills/margo-cli/SKILL.md) — CLI の導入、設定、バックグラウンド運用の手順（英語）。
- [ユーザーガイド](guide.ja.md) — プロバイダーの設定、レビューと公開、自動化、トラブルシューティング。
- [詳細リファレンス](reference.ja.md) · [ドキュメント一覧](README.md)

[Apache License 2.0](../LICENSE)
