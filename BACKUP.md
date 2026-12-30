# バックアップと復元

毎晩3時40分ごろに、DBとPDFのコピーを `/var/backups/irta` に作ります。サービスを止める必要はありません。

## まず覚えること

1. 初期状態の保存先は同じサーバーの中です。サーバーが壊れたときに備えて、別のサーバーへの退避も設定する
2. 復元先は空のディレクトリだけです。今のデータは、消さずに名前を変えて残しておく
3. 復元したら、起動する前に `sudo irta verify -full` を実行する

## 保存されるもの

```
/var/backups/irta/
  files/documents/…             公開済みのPDFと書誌情報（増えた分だけをコピーする）
  files/drafts/…                下書きのPDF
  snapshots/20260601T184000Z/
    papers.db                   その時点のDB
    manifest.json               そのDBに対応するファイルの一覧とSHA-256
```

- 公開済みのPDFは書き換わらないので、全世代で1つのコピーを共有する
- 残す世代は30個（`IRTA_BACKUP_KEEP` で変更）。古い世代を消しても、公開済みのPDFのコピーは消えない
- 以前のコピーも読み直してSHA-256を確かめる（1週間で一巡）。中身が違えば、元のコピーを `….differs-<日時>` という名前で残し、コピーし直す
- 設定と秘密の値（`/etc/irta`）は含まれない。パスワード管理の仕組みなど、別の場所に控えておく

## 手動でバックアップを取る

```sh
sudo systemctl start irta-backup.service
journalctl -u irta-backup.service -n 5
```

以前のコピーもすべて読み直すときは、次を実行します。

```sh
sudo irta backup -to /var/backups/irta -full
```

## 別のサーバーへ退避する

退避にはrsyncを使います。

1. 退避専用のSSH鍵を作る

   ```sh
   sudo install -d -o irta -g irta -m 0700 /var/lib/irta/.ssh
   sudo -u irta ssh-keygen -t ed25519 -N '' -f /var/lib/irta/.ssh/id_ed25519
   ```

2. 公開鍵を退避先に登録する。退避先では、書き込めるディレクトリをirta専用に限る
3. 一度手で接続し、退避先のホスト鍵を確かめて登録する

   ```sh
   sudo -u irta ssh backup@nas.example.com true
   ```

4. `/etc/irta/environment` に `IRTA_BACKUP_REMOTE=backup@nas.example.com:/srv/irta` と書く
5. 手動でバックアップを取り、退避先にファイルが届いたことを確かめる

送り済みのファイルは上書きも削除もしません。手元のコピーが後で壊れても、退避先には残ります。退避先の古い世代は、退避先の側で片付けてください。

## 復元する

```sh
sudo systemctl stop irta.service
sudo mv /var/lib/irta /var/lib/irta.old
sudo install -d -o irta -g irta -m 0750 /var/lib/irta
sudo irta restore -from /var/backups/irta -to /var/lib/irta
sudo irta verify -full
sudo systemctl start irta.service
```

- 特定の世代に戻すときは、`-snapshot 20260601T184000Z` を付ける
- 退避先から戻すときは、`files` と `snapshots` を手元にコピーしてから、`-from` でそこを指定する。`irta` ユーザーが読めるようにしておく
- 退避用のSSH鍵は `/var/lib/irta.old/.ssh` に残っているので、必要ならコピーする

### 最後のバックアップより後に公開した文書があるとき

そのIDはバックアップに記録がないため、復元後に別の文書へもう一度発行されるおそれがあります。通知やメールで最後のIDを調べ、起動する前に番号を進めます。

```sh
sudo irta advance-id -year 2026 -to 120    # 次は 2026.00121 以降になる
```

バックアップにコピーが残っている番号までは、復元のときに自動で進みます。

### 「戻せなかったファイル」と表示されたとき

一部のコピーがないか、壊れています。DBと残りのファイルは戻っているので、サービスは起動できます。その文書のPDFだけが開けません。退避先か `/var/lib/irta.old` に正しいファイルがあれば、同じ場所に置いてから `sudo irta verify -full` で確かめます。

## DBとファイルの食い違いを調べる

```sh
sudo irta verify          # ファイルの有無と大きさ
sudo irta verify -full    # SHA-256も計算し直す
```

ファイルの不足、中身の違い、DBに記録のないファイル、DBの破損を表示します。何かを直したり消したりはしません。
