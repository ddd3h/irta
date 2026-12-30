# 導入と運用

Ubuntu 24.04のサーバーに、ほかのサービスと並べて入れる手順です。nginxとcertbotがすでに動いていることを前提にします。

## まず覚えること

1. ビルドは手元で行い、サーバーには配布物だけを送る
2. `deploy/manage.sh` が変更するのは `/opt/irta`、`/etc/irta`、`/var/lib/irta`、`/var/backups/irta`、irta用のsystemdの設定、`/usr/local/bin/irta`、OSユーザー `irta` だけ。nginxと共有メールの変更は手で行う
3. サーバーでirtaのコマンドを使うときは、必ず `sudo irta …` と打つ
4. 更新がうまくいかなければ `sudo deploy/manage.sh rollback` で1つ前の版に戻す

初めて入れるときは「初期セットアップ」を順に進めてください。ほかの節は、必要になったときに読めば足ります。

## 初期セットアップ

### 1. 事前に決めること

- irtaのURL（永続URLの元になるので、後から変えない）
- 使う人の範囲と、共有メールで初めてログインした人をすぐに使えるようにするか、承認制にするか
- バックアップの退避先

ポート8090が空いていることも確かめます。使われていれば、設定の `listen` と、nginxの設定の `proxy_pass` を変えます。

```sh
ss -ltn | grep 8090
```

### 2. 配布物を作って送る

手元で実行します。

```sh
make lint test release
scp dist/irta-<版>-linux-amd64.tar.gz サーバー:
```

### 3. インストール

サーバーで実行します。この時点では起動しません。

```sh
tar xzf irta-<版>-linux-amd64.tar.gz
cd irta-<版>-linux-amd64
sudo deploy/manage.sh install
sudoedit /etc/irta/config.toml      # base_url と organization を書く
```

### 4. 最初の管理者を作って起動する

```sh
sudo irta user add -admin ユーザー名 表示名     # 仮パスワードが表示される
sudo systemctl enable --now irta.service irta-backup.timer
sudo irta healthcheck
```

### 5. nginxと証明書

DNSで、irtaのホスト名をこのサーバーに向けておきます。

1. `deploy/nginx-irta.conf` を `/etc/nginx/sites-available/irta` にコピーし、ホスト名を書き換える
2. 証明書がまだないので、443番の `server { … }` をすべてコメントにしてから有効にする

   ```sh
   sudo ln -s /etc/nginx/sites-available/irta /etc/nginx/sites-enabled/irta
   sudo nginx -t && sudo systemctl reload nginx
   ```

3. 証明書を取る

   ```sh
   sudo certbot certonly --webroot -w /var/www/html -d irta.example.com
   ```

4. 443番のコメントを外し、もう一度 `sudo nginx -t && sudo systemctl reload nginx` を実行する

`nginx -t` が失敗したら、再読み込みはせずに設定を直します。`reload` は、ほかのサイトの接続を切りません。

証明書の取得は、本番のホスト名が決まってから初めて試すことになります。ほかの手順は、手元のUbuntu 24.04で確認しました。

### 6. 共有メールでログインできるようにする

共有メールのアプリの変更と再起動が必要です。

1. 共有鍵を作る

   ```sh
   openssl rand -hex 32
   ```

2. `integrations/shared-webmail-app/src/` の2つのファイルを、共有メールのリポジトリの同じ場所に加える
3. 共有メールの `.env` に、`IRTA_URL`（irtaのURL）と `IRTA_SSO_SECRET`（共有鍵）を書く
4. 共有メールの手順でビルドし、配備する
5. `/etc/irta/environment` の `IRTA_SSO_SECRET` に、同じ共有鍵を書く
6. `/etc/irta/config.toml` の `[auth.webmail]` で、`enabled = true` にし、`url` に共有メールのURLを書く
7. `sudo systemctl restart irta.service` を実行し、ログイン画面のボタンから入れることを確かめる

共有メールでログインした人を管理者にするには、一度ログインしてもらってから、管理画面か次のコマンドで変えます。

```sh
sudo irta user role ユーザー名 admin
```

### 7. Mattermostへの通知

1. Mattermostで、投稿先のチャンネルを決めてIncoming Webhookを作る
2. `/etc/irta/environment` の `IRTA_MATTERMOST_WEBHOOK_URL` にURLを書く
3. `/etc/irta/config.toml` の `[notify.mattermost]` で `enabled = true` にする
4. `sudo systemctl restart irta.service` を実行する

「社内全員」に公開した文書の題名、著者、概要が、そのチャンネルに投稿されます。社外の人がいるチャンネルは選ばないでください。送れなかった通知は管理画面に出て、そこから送り直せます。

### 8. バックアップの退避

[BACKUP.md](BACKUP.md) の「別のサーバーへ退避する」を見て設定します。

## 更新

```sh
tar xzf irta-<新しい版>-linux-amd64.tar.gz
cd irta-<新しい版>-linux-amd64
sudo deploy/manage.sh update
```

更新の前にバックアップを取り、版を切り替えて再起動します。起動を確認できなければ、自動で元の版に戻します。再起動の間、数秒だけ画面が開けません。

DBの形が変わる版では、起動時に自動で変換します。変換の前のコピーが `/var/lib/irta/database/papers.db.before-…` に残ります。

## 巻き戻し

```sh
sudo deploy/manage.sh rollback
```

もう一度実行すると、巻き戻す前の版に戻ります。

### 更新で戻せないとき

DBの形が変わった後は、古い版が「DBがこのバイナリより新しい版で作られています」と表示して起動しません。変換前のコピーに戻します。更新した後の投稿は、DBからは失われます。

```sh
sudo systemctl stop irta.service
sudo mv /var/lib/irta/database /var/lib/irta/database.failed
sudo install -d -o irta -g irta -m 0750 /var/lib/irta/database
sudo ls /var/lib/irta/database.failed                      # before- の付いたファイル名を調べる
sudo install -o irta -g irta -m 0600 /var/lib/irta/database.failed/papers.db.before-<番号>-<日時> /var/lib/irta/database/papers.db
sudo ln -sfnT releases/<元の版> /opt/irta/current
sudo systemctl start irta.service
sudo irta verify
```

更新した後に公開した文書があれば、PDFと書誌情報のJSONは残っていて、`irta verify` が「DBに記録がないファイル」として表示します。その番号は再利用されません。

## 日常の確認

| 知りたいこと | コマンド |
|---|---|
| 動いているか | `sudo irta healthcheck`、`systemctl status irta` |
| ログ | `journalctl -u irta -f` |
| メモリ | `systemctl show irta -p MemoryCurrent -p MemoryPeak` |
| 前回のバックアップ | `systemctl list-timers irta-backup.timer`、`journalctl -u irta-backup -n 5` |
| DBとファイルの食い違い | `sudo irta verify` |
| 利用者の一覧 | `sudo irta user list` |

外部の監視から見るときは `/healthz` を使います。DBを読めれば200と `ok` を返し、版の番号などは出しません。

### ログの保存期間

irtaのログはjournaldに入り、サーバー全体の設定（`/etc/systemd/journald.conf`）に従って古いものから消えます。nginxのログは `/var/log/nginx/irta.*.log` に入り、Ubuntuに最初からあるlogrotateの設定の対象になります。

監査ログはDBに入り、消えません。

## 困ったとき

| 症状 | 直し方 |
|---|---|
| 起動しない | `journalctl -u irta -n 20` を見る。設定の誤りは項目名つきで表示される |
| 「持ち主と違う利用者で実行しています」 | `/opt/irta/current/irta` を直接呼ばず、`sudo irta …` と打つ |
| 管理者がログインできない | `sudo irta user password ユーザー名` で仮パスワードを発行する |
| 共有メールから戻ると401になる | 両方の共有鍵が同じか、サーバーの時計が合っているかを確かめる。画面を開いたまま時間がたったときは、ログインからやり直す |
| PDFを送ると413になる | `max_upload_mb` と、nginxの `client_max_body_size` を合わせる |
| 「空き容量が足りない」と出る | ディスクの空きを増やす。限度は `min_free_mb` で決まる |
| 画面が遅い | `irta.service` の `CPUQuota` を上げる |

`irta.service` の値を変えるときは、`sudo systemctl edit irta.service` で上書きします。直接書き換えると、次の更新で元に戻ります。

## 撤去

```sh
sudo deploy/manage.sh uninstall
```

サービスと本体だけを外します。文書、バックアップ、設定、OSユーザー、nginxの設定は残るので、中身を確かめてから手で片付けてください。
