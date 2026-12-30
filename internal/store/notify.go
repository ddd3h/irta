package store

import (
	"context"
	"database/sql"
	"time"
)

// Notification は送信待ちまたは送信済みの通知。
type Notification struct {
	ID        int64
	Event     string
	VersionID int64
	State     string
	Attempts  int
	LastError string
	CreatedAt time.Time
	FullID    string
	Title     string
}

func Enqueue(ctx context.Context, tx *sql.Tx, event string, versionID int64) error {
	now := FormatTime(time.Now())
	_, err := tx.ExecContext(ctx, "INSERT INTO notifications (event, version_id, created_at, updated_at) VALUES (?, ?, ?, ?)", event, versionID, now, now)
	return err
}

func (s *Store) notifications(ctx context.Context, tail string, args ...any) ([]Notification, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT n.id, n.event, n.version_id, n.state, n.attempts, n.last_error, n.created_at,
		p.public_id || 'v' || v.version_no, v.title
		FROM notifications n JOIN versions v ON v.id = n.version_id JOIN papers p ON p.id = v.paper_id `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		var at sql.NullString
		if err := rows.Scan(&n.ID, &n.Event, &n.VersionID, &n.State, &n.Attempts, &n.LastError, &at, &n.FullID, &n.Title); err != nil {
			return nil, err
		}
		n.CreatedAt = parseTime(at)
		out = append(out, n)
	}
	return out, rows.Err()
}

// PendingNotifications は since 以降に積まれた送信待ちの通知を古い順に返す。
func (s *Store) PendingNotifications(ctx context.Context, since time.Time) ([]Notification, error) {
	return s.notifications(ctx, "WHERE n.state = 'pending' AND n.created_at >= ? ORDER BY n.id LIMIT 50", FormatTime(since))
}

// FailedNotifications は管理画面に出す、送れなかった通知。
func (s *Store) FailedNotifications(ctx context.Context) ([]Notification, error) {
	return s.notifications(ctx, "WHERE n.state = 'failed' ORDER BY n.id DESC LIMIT 50")
}

func (s *Store) MarkNotification(ctx context.Context, id int64, state string, attempts int, lastError string) error {
	_, err := s.w.ExecContext(ctx, "UPDATE notifications SET state = ?, attempts = ?, last_error = ?, updated_at = ? WHERE id = ?",
		state, attempts, lastError, FormatTime(time.Now()), id)
	return err
}

// PaperOfVersion は通知の本文を作るために、文書を権限の確認なしで読む。
func (s *Store) PaperOfVersion(ctx context.Context, versionID int64) (*Paper, *Version, error) {
	v, err := s.VersionByID(ctx, versionID)
	if err != nil {
		return nil, nil, err
	}
	p, err := PaperTx(ctx, s.r, v.PaperID)
	return p, v, err
}

// FileRecord はDBが存在を期待しているファイル。
type FileRecord struct {
	VersionID int64
	PublicID  string
	No        int
	File
}

// FileRecords はファイルが付いた全部の版（下書きを含む）を順に渡す。
func (s *Store) FileRecords(ctx context.Context, fn func(FileRecord) error) error {
	rows, err := s.r.QueryContext(ctx, `SELECT v.id, coalesce(p.public_id, ''), coalesce(v.version_no, 0), v.file_path, v.file_name, v.file_size, v.file_sha256
		FROM versions v JOIN papers p ON p.id = v.paper_id WHERE v.file_path <> '' ORDER BY v.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var f FileRecord
		if err := rows.Scan(&f.VersionID, &f.PublicID, &f.No, &f.Path, &f.Name, &f.Size, &f.SHA256); err != nil {
			return err
		}
		if err := fn(f); err != nil {
			return err
		}
	}
	return rows.Err()
}

// PublishedVersionIDs は公開済みの版のIDを文書ID順に返す（書き出し用）。
func (s *Store) PublishedVersionIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT v.id FROM versions v JOIN papers p ON p.id = v.paper_id
		WHERE v.version_no IS NOT NULL ORDER BY p.year, p.seq, v.version_no`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RawLinks は書き出し用に、版が引用・関連付けしている文書のIDを返す。
func (s *Store) RawLinks(ctx context.Context, versionID int64) (cites, related []string, err error) {
	return RawLinksTx(ctx, s.r, versionID)
}

func RawLinksTx(ctx context.Context, q querier, versionID int64) (cites, related []string, err error) {
	cites, err = stringsOf(ctx, q, `SELECT p.public_id || coalesce('v' || ct.cited_version, '') FROM version_citations ct
		JOIN papers p ON p.id = ct.cited_paper_id WHERE ct.version_id = ? ORDER BY ct.position`, versionID)
	if err != nil {
		return nil, nil, err
	}
	related, err = stringsOf(ctx, q, `SELECT p.public_id FROM version_related r JOIN papers p ON p.id = r.related_paper_id
		WHERE r.version_id = ? ORDER BY r.position`, versionID)
	return cites, related, err
}

// RequeueNotification は失敗した通知を、もう一度送信待ちに戻す。
func (s *Store) RequeueNotification(ctx context.Context, id int64) error {
	now := FormatTime(time.Now())
	res, err := s.w.ExecContext(ctx, `UPDATE notifications SET state = 'pending', attempts = 0, last_error = '', created_at = ?, updated_at = ?
		WHERE id = ? AND state = 'failed'`, now, now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return ErrNotFound
	}
	return nil
}
