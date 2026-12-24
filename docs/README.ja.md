# Margo

<p align="center">
  <img src="assets/margo.png" alt="花のついた市松模様の帽子をかぶった Margo のクレヨン画" width="300">
</p>

[English](../README.md) · [简体中文](README.zh-CN.md)

Margo は Git の差分と GitHub のプルリクエスト（PR）を対象とする、ローカルファーストのコードレビューエージェントです。デスクトップアプリでレビューを実行し、根拠のある指摘とレビュー範囲を確認して、公開する内容を決められます。[CLI](guide.ja.md#cli-for-agents-and-scripts) も正式にサポートされており、エージェントやスクリプトからの操作やローカルの変更のレビューに適しています。

## デスクトップアプリを起動する

ソースからのビルドには、`PATH` の通った Git と [go.mod](../go.mod) に対応する Go ツールチェーンが必要です。Linux ではグラフィカルセッションと GTK 3 が必要です。トレイアイコンの表示には AppIndicator ライブラリ（Debian/Ubuntu では `libayatana-appindicator3-1` など）もインストールしてください。

**Windows（PowerShell）**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS / Linux（POSIX シェル）**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

クローン済みの場合は、リポジトリ内で最後の 2 コマンドを実行します。トレイアプリがローカルサービスを起動するか、実行中のサービスに接続します。ウィンドウが表示されない場合は、トレイメニューの **Margo を開く** を選択します。

## 最初の PR をレビューする

1. **モデルに接続する。** **モデル**でプロバイダーと API キーを登録し、ツール呼び出しに対応するデフォルトモデルを選びます。Margo はコードの抜粋を含むレビュー情報を設定先へ送信します。対象のリポジトリで利用が許可されている接続先を選んでください。詳しくは[プロバイダーの設定とデータの流れ](guide.ja.md#connect-a-model)をご覧ください。
2. **GitHub に接続する。** **設定 → 公開**でログインするか、既存の `gh` のログインを取り込みます。自動投稿はオフのまま、まずは手動レビューを試します。
3. **PR を 1 件レビューする。** **レビュー**で **PR をレビュー** を選択し、GitHub の PR URL または `owner/repo#123` を入力します。**実行**で進捗を確認し、完了したら**レビュー**でローカルの下書きを開きます。
4. **公開する内容を決める。** 指摘、検証の要約、設計方針の評価を確認します。GitHub への投稿内容をプレビューし、必要に応じて指摘を除外してから確定します。下書きをローカルに残すこともできます。

## 次に読む

- [ユーザーガイド](guide.ja.md) — プロバイダーの設定、レビューと公開、自動化、トラブルシューティング。
- [エージェントやスクリプト向けの CLI](guide.ja.md#cli-for-agents-and-scripts) — CLI のビルド、ローカル差分のレビュー、PR のキュー登録、JSON の利用。
- [詳細リファレンス](reference.ja.md) · [ドキュメント一覧](README.md)

- [CLI エージェント向けスキル](../skills/margo-cli/SKILL.md) — CLI の導入、設定、バックグラウンド運用の手順（英語）。

[Apache License 2.0](../LICENSE)
