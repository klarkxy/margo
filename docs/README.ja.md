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

`margo-tray` はローカル HTTP API でサービスに接続します。**PR** で対応が必要な項目や進捗を確認し、公開前に GitHub への投稿内容を確認できます。**リポジトリ** で自動検出とルールのテスト、**使用量** で推移の確認、**設定** でアカウントとモデルの管理ができます。CLI と自動化は単独でも利用できます。

トレイとサービスには同じバージョンを使用してください。サービス設定の変更は全画面で一つの下書きにまとめます。自動公開の範囲が広がるときは保存時に確認します。**今すぐ全停止** は他の編集を残したまま自動公開を停止します。フォークは既定で自動検出から除外されます。`watch.include_forks` で有効にできます。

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

両方の実行ファイルを同じ場所に置き、`margo gui` でウィンドウを開きます。**進行中**（または **レビュー中** で絞り込み）から PR を選ぶと、レビュー観点と各ワーカーの出力を確認できます。ウィンドウを閉じるとトレイに格納されます。終了時はトレイメニューでサービスの停止または継続を選べます。端末からは `margo serve stop` で停止できます。

## 次に読む

- [エージェントやスクリプト向けの CLI](guide.ja.md#cli-for-agents-and-scripts) — ローカル差分のレビュー、PR のキュー登録、下書き公開、JSON の利用。
- [CLI エージェント向けスキル](../skills/margo-cli/SKILL.md) — CLI の導入、設定、バックグラウンド運用の手順（英語）。
- [ユーザーガイド](guide.ja.md) — プロバイダーの設定、レビューと公開、自動化、トラブルシューティング。
- [詳細リファレンス](reference.ja.md) · [ドキュメント一覧](README.md)

[Apache License 2.0](../LICENSE)
