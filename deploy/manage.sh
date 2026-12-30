#!/bin/bash
# irtaの導入・更新・巻き戻し・撤去。展開した配布物の中から、サーバー上でrootとして実行する。
#
#   sudo deploy/manage.sh install     初めて入れる（起動はしない）
#   sudo deploy/manage.sh update      新しい版に替える。起動に失敗したら元の版へ戻す
#   sudo deploy/manage.sh rollback    1つ前の版に戻す
#   sudo deploy/manage.sh uninstall   サービスと本体を外す（文書・設定・バックアップは残す）
#
# 触るのは irta 専用の場所だけ。nginx、ファイアウォール、ほかのサービスには手を付けない。
set -euo pipefail

root=/opt/irta
here=$(cd "$(dirname "$0")/.." && pwd)

die() { echo "エラー: $*" >&2; exit 1; }

# 新しい版を /opt/irta/releases/<版> に置く。
place() {
    [ -x "$here/irta" ] || die "$here に irta の本体がありません。展開した配布物の中から実行してください"
    version=$("$here/irta" version | awk '{print $2}')
    [[ $version =~ ^[A-Za-z0-9._-]+$ ]] || die "版の名前を読めません"
    release=$root/releases/$version
    if [ -e "$release" ]; then
        cmp -s "$here/irta" "$release/irta" || die "$version は、中身の違うものがすでに入っています"
        return
    fi
    install -d -m 0755 "$root" "$root/releases"
    rm -rf "$release.partial"
    install -d -m 0755 "$release.partial/deploy"
    install -m 0755 "$here/irta" "$release.partial/irta"
    install -m 0644 "$here"/deploy/* "$release.partial/deploy/"
    install -m 0644 "$here/.env.example" "$release.partial/"
    chmod 0755 "$release.partial"/deploy/*.sh
    mv "$release.partial" "$release"
}

# $root/$1 のリンクを $2 に向ける。途中の状態が見えないよう、作ってから置き換える。
point() {
    ln -sfnT "$2" "$root/$1.new"
    mv -T "$root/$1.new" "$root/$1"
}

units() {
    install -m 0644 "$root/current/deploy/irta.service" "$root/current/deploy/irta-backup.service" "$root/current/deploy/irta-backup.timer" /etc/systemd/system/
    install -m 0755 "$root/current/deploy/irta-cli.sh" /usr/local/bin/irta
    systemctl daemon-reload
}

healthy() {
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        if irta healthcheck >/dev/null 2>&1; then return 0; fi
        sleep 1
    done
    return 1
}

# $1 の版に替える。動いたときだけ、元の版を previous に残す。動かなければ元の版に戻し、1を返す。
switch_to() {
    local old
    old=$(readlink "$root/current")
    point current "$1"
    units
    if systemctl restart irta.service && healthy; then
        point previous "$old"
        return 0
    fi
    journalctl -u irta.service -n 8 --no-pager -o cat >&2 || true
    systemctl stop irta.service || true
    point current "$old"
    units
    systemctl reset-failed irta.service || true
    if systemctl restart irta.service && healthy; then
        return 1
    fi
    die "${1#releases/} は起動せず、元の ${old#releases/} も起動しません。DBの形が変わった可能性があります。DEPLOYMENT.md の「更新で戻せないとき」を見てください"
}

install_() {
    [ ! -e "$root/current" ] || die "すでに入っています。替えるときは update を使ってください"
    [ ! -e /usr/local/bin/irta ] || die "/usr/local/bin/irta がすでにあります"
    if ! getent passwd irta >/dev/null; then
        useradd --system --user-group --home-dir /var/lib/irta --no-create-home --shell /usr/sbin/nologin irta
    fi
    place
    install -d -o irta -g irta -m 0750 /var/lib/irta /var/backups/irta
    install -d -o root -g irta -m 0750 /etc/irta
    if [ ! -e /etc/irta/.env ]; then
        local env=$here/.env
        [ -e "$env" ] || env=$here/.env.example
        install -o root -g irta -m 0640 "$env" /etc/irta/.env
    fi
    point current "releases/$version"
    units
    cat <<MSG
irta $version を入れました。まだ起動していません。次の順に進めてください。

  1. sudoedit /etc/irta/.env で設定を書き、sudo irta check-config で確かめる
  2. sudo irta user add -admin ユーザー名 表示名     （最初の管理者。仮パスワードが出る）
  3. sudo systemctl enable --now irta.service irta-backup.timer
  4. sudo irta healthcheck
MSG
}

update() {
    [ -e "$root/current" ] || die "まだ入っていません。install を使ってください"
    place
    local old
    old=$(readlink "$root/current")
    [ "$old" != "releases/$version" ] || die "$version はすでに動いている版です"
    echo "更新の前にバックアップを取ります。"
    systemctl start irta-backup.service
    switch_to "releases/$version" || die "$version は起動しませんでした。元の ${old#releases/} に戻して動いています"
    echo "irta $version に替えました。元の版は ${old#releases/} です。"
}

rollback() {
    [ -e "$root/previous" ] || die "戻せる版がありません"
    local target
    target=$(readlink "$root/previous")
    switch_to "$target" || die "${target#releases/} は起動しませんでした。今の版のまま動いています"
    echo "${target#releases/} に戻しました。"
}

uninstall() {
    systemctl disable --now irta.service irta-backup.timer || true
    rm -f /etc/systemd/system/irta.service /etc/systemd/system/irta-backup.service /etc/systemd/system/irta-backup.timer /usr/local/bin/irta
    systemctl daemon-reload
    rm -rf "$root"
    cat <<'MSG'
サービスと本体を外しました。次のものは残っています。消すかどうかは、中身を確かめて決めてください。

  /var/lib/irta       文書とDB
  /var/backups/irta   バックアップ
  /etc/irta           設定（.env。秘密の値を含む）
  OSユーザー irta
  nginxの設定（自分で追加した場合）
MSG
}

[ "$(id -u)" -eq 0 ] || die "rootで実行してください（sudo を付ける）"
case ${1:-} in
    install) install_ ;;
    update | rollback | uninstall) "$1" ;;
    *) sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
