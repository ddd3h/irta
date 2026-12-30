<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="irta" height="64">
  </picture>
</h1>

社内の研究論文、技術報告、実験報告、設計提案などを投稿、検索、引用できる、社内版arXivのようなWebアプリケーションです。ほかのサービスが動いている1GBのVPSに同居できるように、Goの単一バイナリとSQLite、ローカルのファイルだけで動きます。

- 投稿するとすぐに公開され、`2026.00001v1` のような永続IDが付きます。査読や承認は必須ではありません。
- 公開した版は書き換えられません。直すときは改訂版（v2、v3…）を出し、過去の版も残ります。
- 日本語は2文字の語や語の途中でも検索できます。全角と半角、大文字と小文字は区別しません。
- 閲覧にはログインが必要です。共有メールのアカウントか、irta専用のパスワードを使います。
- 文書ごとに「社内全員」か「関係者限定」を選べます。限定した文書は、検索、件数、引用の一覧、通知のどれにも現れません。

![トップページ。検索欄、最新の投稿、分野とカテゴリの一覧が並ぶ](docs/images/home.png)

| 文書の詳細 | 検索 |
|---|---|
| ![文書の詳細。要旨、版の履歴、引用している文書が並ぶ](docs/images/paper.png) | ![検索。題名、著者、期間などで絞り込める](docs/images/search.png) |

| 投稿 | スマートフォン | |
|---|---|---|
| ![新規投稿の画面](docs/images/submit.png) | ![スマートフォンで見たトップページ](docs/images/mobile-home.png) | ![スマートフォンで見た文書の詳細](docs/images/mobile-paper.png) |

写っている文書と人名は、開発用の見本です。

## 手元で動かす

必要なものはGo 1.26以上だけです。

```sh
make dev      # 見本の文書を入れて http://localhost:18090 で起動する
```

`admin`、`yamada`、`suzuki`、`sato` のどれかと、パスワード `irta-dev-password` でログインできます。データは `dev-data/local/` に入り、Gitには含まれません。

| コマンド | すること |
|---|---|
| `make test` | 自動テスト（共有メール用の連携コードのテストにはNode.jsが必要） |
| `make race` | 並行処理の競合を検出しながらテストする |
| `make lint` | 書式と静的検査 |
| `make check-env` | 本番用に書いた `.env` を確かめる |
| `make release` | サーバーへ送る配布物を `dist/` に作る |
| `make loadtest` | 本番と同じメモリとCPUの制限をかけて、手元で計測する |

## 設定

設定は `.env` の1枚にまとめます。URL、使える人の範囲、接続を許すネットワーク、バックアップの退避先、通知先は、[.env.example](.env.example) の先頭に「使い始める前に決めること」として並べてあります。

```sh
cp .env.example .env && chmod 600 .env
make check-env      # 書き間違いを調べ、有効になる内容を表示する
```

`.env` には秘密の値も入ります。Gitには入らないようにしてあります。

## 文書

| 読みたいこと | ファイル |
|---|---|
| 全体の設計、画面とURL、メモリの計測結果 | [ARCHITECTURE.md](ARCHITECTURE.md) |
| 表の構成と、記録を守る仕組み | [DATABASE.md](DATABASE.md) |
| サーバーへの導入、更新、巻き戻し、撤去 | [DEPLOYMENT.md](DEPLOYMENT.md) |
| 認証、閲覧の制御、想定している脅威 | [SECURITY.md](SECURITY.md) |
| バックアップと復元 | [BACKUP.md](BACKUP.md) |
| まだ作っていない機能と、加えるときの場所 | [ROADMAP.md](ROADMAP.md) |
| このリポジトリで開発するときの決まり | [CLAUDE.md](CLAUDE.md) |
