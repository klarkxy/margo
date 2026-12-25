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

   OS の資格情報ストアに保存する場合は `--key-env` の代わりに `--key-stdin` を使います。OpenRouter や独自ゲートウェイには `--url` を指定します。

2. **ローカルの変更をレビューする。** 任意の Git リポジトリで実行できます（結果はローカルに出力され、GitHub 認証は不要です）。

   ```sh
   margo review --json                 # 作業ツリーと HEAD の差分
   margo review --base main --json     # 作業ツリーと merge-base(main, HEAD) の差分
   ```

3. **GitHub PR をレビューして下書きを公開する。** `margo github login --web`、`margo github import`（`gh` が必要）、または `GH_TOKEN`/`GITHUB_TOKEN` で GitHub に接続します。`margo pr` は必要に応じてローカルサービスを起動し、まずローカル下書きとして保存します。

   ```sh
   margo github status --json
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>
   ```

   投稿前に指摘、レビュー範囲、設計方針の評価を確認してください。公開しない場合は `margo discard <draft-id>` で破棄できます。

4. **バックグラウンドで PR を自動監視する（オプション）。** リポジトリを監視対象に追加して `margo serve` を実行します。

   ```sh
   margo repos set owner/repo --watch include
   margo serve
   margo serve status
   ```

## デスクトップ監視ダッシュボード（オプション）

`margo-tray` はローカル HTTP API（`internal/api`）経由で `margo serve` に接続するオプションのトレイアプリです。サービスの状態、実行中・待機中のレビュー、実行履歴、トークン使用量、設定をひと目で確認できる監視ダッシュボードとして利用できます。Margo の実行や自動化にデスクトップアプリは必須ではありません。

Linux ではグラフィカルセッションと GTK 3 が必要です。トレイアイコンの表示には AppIndicator ライブラリ（Debian/Ubuntu では `libayatana-appindicator3-1` など）をインストールしてください。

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

トレイアプリは実行中の `margo serve` に接続するか、未起動であれば自動で起動します。ウィンドウが表示されない場合はトレイメニューの **Margo を開く** を選択してください。

## 次に読む

- [エージェントやスクリプト向けの CLI](guide.ja.md#cli-for-agents-and-scripts) — ローカル差分のレビュー、PR のキュー登録、下書き公開、JSON の利用。
- [CLI エージェント向けスキル](../skills/margo-cli/SKILL.md) — CLI の導入、設定、バックグラウンド運用の手順（英語）。
- [ユーザーガイド](guide.ja.md) — プロバイダーの設定、レビューと公開、自動化、トラブルシューティング。
- [詳細リファレンス](reference.ja.md) · [ドキュメント一覧](README.md)

[Apache License 2.0](../LICENSE)
