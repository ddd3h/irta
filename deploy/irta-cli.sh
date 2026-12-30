#!/bin/sh
# /usr/local/bin/irta として置く。設定と秘密の値を読み、専用ユーザーでirtaのコマンドを実行する。
# 例: sudo irta user list
set -eu
if [ "$(id -u)" -ne 0 ]; then
    echo "sudo を付けて実行してください: sudo irta $*" >&2
    exit 1
fi
cd /
# shellcheck disable=SC2016
exec sudo -u irta sh -c 'umask 027; set -a; . /etc/irta/environment; set +a; exec /opt/irta/current/irta "$@"' irta "$@"
