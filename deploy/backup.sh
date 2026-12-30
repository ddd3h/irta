#!/bin/sh
# irtaのバックアップを取り、指定があれば別のサーバーへコピーする。irta-backup.service から毎晩動く。
# 手で動かすとき: sudo systemctl start irta-backup.service
set -eu
umask 027

dir=${IRTA_BACKUP_DIR:-/var/backups/irta}
bin=${IRTA_BIN:-/opt/irta/current/irta}

"$bin" backup -to "$dir" -keep "${IRTA_BACKUP_KEEP:-30}"

if [ -n "${IRTA_BACKUP_REMOTE:-}" ]; then
    # DBのコピーが指すファイルが必ず先に届くよう、files、snapshots の順に送る。
    # --ignore-existing により、手元のファイルが後で壊れても、送り済みのコピーは上書きしない。
    # 送り先の古い世代は消さない。片付けは送り先の側で行う。
    ssh='ssh -o BatchMode=yes -o ConnectTimeout=15'
    rsync -rt --ignore-existing --timeout=300 -e "$ssh" "$dir/files" "$IRTA_BACKUP_REMOTE/"
    rsync -rt --ignore-existing --timeout=300 -e "$ssh" --exclude='*.partial' "$dir/snapshots" "$IRTA_BACKUP_REMOTE/"
    echo "別のサーバーへコピーしました。"
fi
