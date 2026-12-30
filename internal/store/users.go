package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type User struct {
	ID           int64
	Username     string
	DisplayName  string
	Affiliation  string
	Role         string
	State        string
	PasswordHash string
	MustChange   bool
	ExternalID   string
	CreatedAt    time.Time
	LastLoginAt  time.Time
}

func (u *User) IsAdmin() bool { return u != nil && u.Role == "admin" }

const userCols = `u.id, u.username, u.display_name, u.affiliation, u.role, u.state, u.password_hash,
	u.must_change_password, coalesce(u.external_id, ''), u.created_at, u.last_login_at`

type scanner interface{ Scan(...any) error }

func scanUser(r scanner, extra ...any) (*User, error) {
	var u User
	var created, last sql.NullString
	err := r.Scan(append([]any{&u.ID, &u.Username, &u.DisplayName, &u.Affiliation, &u.Role, &u.State,
		&u.PasswordHash, &u.MustChange, &u.ExternalID, &created, &last}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.CreatedAt, u.LastLoginAt = parseTime(created), parseTime(last)
	return &u, nil
}

// 利用者を1人読む関数はどれも、削除した利用者を ErrNotFound にする。

func UserTx(ctx context.Context, q querier, id int64) (*User, error) {
	return scanUser(q.QueryRowContext(ctx, "SELECT "+userCols+" FROM users u WHERE u.deleted_at IS NULL AND u.id = ?", id))
}

func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) { return UserTx(ctx, s.r, id) }

func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return scanUser(s.r.QueryRowContext(ctx, "SELECT "+userCols+" FROM users u WHERE u.deleted_at IS NULL AND u.username = ?", name))
}

func (s *Store) UserByExternalID(ctx context.Context, id string) (*User, error) {
	return scanUser(s.r.QueryRowContext(ctx, "SELECT "+userCols+" FROM users u WHERE u.external_id = ?", id))
}

func (s *Store) Users(ctx context.Context, onlyActive bool) ([]*User, error) {
	q := "SELECT " + userCols + " FROM users u WHERE u.deleted_at IS NULL"
	if onlyActive {
		q += " AND u.state = 'active'"
	}
	rows, err := s.r.QueryContext(ctx, q+" ORDER BY u.state = 'pending' DESC, u.username")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateUser は利用者を追加する。ユーザー名が使われていれば ErrConflict。
func CreateUser(ctx context.Context, tx *sql.Tx, u *User) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO users
		(username, display_name, affiliation, role, state, password_hash, must_change_password, external_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, nullif(?, ''), ?)`,
		u.Username, u.DisplayName, u.Affiliation, u.Role, u.State, u.PasswordHash, u.MustChange, u.ExternalID, FormatTime(time.Now()))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrConflict
		}
		return err
	}
	u.ID, err = res.LastInsertId()
	return err
}

// ModifyUser は利用者を読み直し、change で変えた項目を保存する。読み直しから保存までは1つの
// トランザクションなので、同時に行われた権限の変更を、古い値で上書きすることがない。
// 有効な管理者がいなくなる変更は拒否する。
func ModifyUser(ctx context.Context, tx *sql.Tx, id int64, change func(*User) error) error {
	u, err := UserTx(ctx, tx, id)
	if err != nil {
		return err
	}
	wasAdmin := u.IsAdmin() && u.State == "active"
	if err := change(u); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET display_name = ?, affiliation = ?, role = ?, state = ?,
		password_hash = ?, must_change_password = ? WHERE id = ?`,
		u.DisplayName, u.Affiliation, u.Role, u.State, u.PasswordHash, u.MustChange, id); err != nil {
		return err
	}
	if !wasAdmin {
		return nil
	}
	var admins int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE role = 'admin' AND state = 'active'").Scan(&admins); err != nil {
		return err
	}
	if admins == 0 {
		return errors.New("有効な管理者が1人もいなくなるため、変更できません")
	}
	return nil
}

// onlyEditorOf は、利用者 ? のほかに編集できる人がいない下書きを選ぶ条件。編集できる人の範囲は draftEditable と同じ。
const onlyEditorOf = ` FROM versions v JOIN papers p ON p.id = v.paper_id WHERE v.version_no IS NULL AND NOT EXISTS (
	SELECT 1 FROM users u WHERE u.deleted_at IS NULL AND u.id <> ? AND (u.id IN (p.owner_id, v.submitter_id)
		OR EXISTS (SELECT 1 FROM version_authors a WHERE a.version_id IN (v.id, p.latest_version_id) AND a.user_id = u.id)))`

// Belongings は、利用者を削除すると残る公開済みの文書と、消える下書きの数を返す。
func (s *Store) Belongings(ctx context.Context, id int64) (papers, drafts int, err error) {
	err = s.r.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM papers WHERE public_id IS NOT NULL AND owner_id = ?), (SELECT count(*)"+onlyEditorOf+")", id, id).Scan(&papers, &drafts)
	return papers, drafts, err
}

// DeleteUser は利用者を削除し、消した下書きのPDFの場所を返す。ファイルは、確定した後に呼び出し側が消す。
//
// 行は残し、ログインに使う情報を消す。ユーザー名には番号を付け、同じ名前をまた使えるようにする。
// 「#」はユーザー名に使えない文字なので、番号を付けた名前がほかの利用者と重なることはない。
func DeleteUser(ctx context.Context, tx *sql.Tx, id int64) (files []string, err error) {
	// 有効な管理者が残るかどうかの確認を、ModifyUser に任せる。
	if err := ModifyUser(ctx, tx, id, func(u *User) error {
		u.Role, u.State, u.PasswordHash, u.MustChange, u.Affiliation = "member", "disabled", "", false, ""
		return nil
	}); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT v.id, p.id, coalesce(p.public_id, ''), v.file_path"+onlyEditorOf, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drafts []*Draft
	for rows.Next() {
		d := &Draft{Paper: &Paper{}, Version: &Version{}}
		if err := rows.Scan(&d.Version.ID, &d.Paper.ID, &d.Paper.PublicID, &d.Version.File.Path); err != nil {
			return nil, err
		}
		drafts = append(drafts, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range drafts {
		if err := DeleteDraft(ctx, tx, d); err != nil {
			return nil, err
		}
		if d.Version.File.Path != "" {
			files = append(files, d.Version.File.Path)
		}
	}
	for _, q := range []string{
		"DELETE FROM sessions WHERE user_id = ?",
		"DELETE FROM paper_access WHERE user_id = ?",
		"UPDATE users SET username = username || '#' || id, external_id = NULL, deleted_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return nil, err
		}
	}
	return files, nil
}

type Session struct {
	TokenHash  string
	UserID     int64
	CreatedAt  time.Time
	LastSeenAt time.Time
	IP         string
	UserAgent  string
	SSOID      string // 共有メール側でのログインのID。専用パスワードのログインでは空
}

// CreateSession はセッションを作り、ついでに期限の切れたものを片付ける。
func (s *Store) CreateSession(ctx context.Context, ss Session, idle, max time.Duration) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		now := ss.CreatedAt
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE last_seen_at < ? OR created_at < ?",
			FormatTime(now.Add(-idle)), FormatTime(now.Add(-max))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at, ip, user_agent, sso_sid)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, ss.TokenHash, ss.UserID, FormatTime(now), FormatTime(now), ss.IP, ss.UserAgent, ss.SSOID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE users SET last_login_at = ? WHERE id = ?", FormatTime(now), ss.UserID)
		return err
	})
}

// SessionUser は有効なセッションの持ち主を返す。無効化された利用者のセッションは使えない。
func (s *Store) SessionUser(ctx context.Context, tokenHash string, now time.Time, idle, max time.Duration) (*User, error) {
	var seen sql.NullString
	u, err := scanUser(s.r.QueryRowContext(ctx, "SELECT "+userCols+`, s.last_seen_at FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND u.state = 'active' AND s.last_seen_at >= ? AND s.created_at >= ?`,
		tokenHash, FormatTime(now.Add(-idle)), FormatTime(now.Add(-max))), &seen)
	if err != nil {
		return nil, err
	}
	// 閲覧のたびに書き込まないよう、最終利用時刻は5分に1回だけ更新する。
	if now.Sub(parseTime(seen)) > 5*time.Minute {
		if _, err := s.w.ExecContext(ctx, "UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?", FormatTime(now), tokenHash); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.w.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", tokenHash)
	return err
}

// DeleteUserSessions は利用者の全セッションを消す。except があればそれだけ残す。
func DeleteUserSessions(ctx context.Context, tx *sql.Tx, userID int64, except string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?", userID, except)
	return err
}

// EndSSOSessions は、共有メールで終わらせたログインに対応するセッションを消す。sid が空なら、その人のすべてを消す。
func (s *Store) EndSSOSessions(ctx context.Context, externalID, sid, ip string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE external_id = ?", externalID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // irtaをまだ使っていない人
		}
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ? AND (? = '' OR sso_sid = ?)", id, sid, sid)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return Audit(ctx, tx, id, "logout.webmail", "", "", ip)
	})
}

type AuditEntry struct {
	At       time.Time
	Username string
	Action   string
	Target   string
	Detail   string
	IP       string
}

func Audit(ctx context.Context, tx *sql.Tx, userID int64, action, target, detail, ip string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO audit_log (at, user_id, action, target, detail, ip) VALUES (?, ?, ?, ?, ?, ?)",
		FormatTime(time.Now()), nullID(userID), action, target, detail, ip)
	return err
}

// AuditNow は単独の書き込みとして監査ログを残す。
func (s *Store) AuditNow(ctx context.Context, userID int64, action, target, detail, ip string) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return Audit(ctx, tx, userID, action, target, detail, ip) })
}

// AuditOncePerHour は、同じ人の同じ操作を1時間に1回だけ記録する。PDFビューアの分割読み込みで記録が膨らむのを防ぐ。
func (s *Store) AuditOncePerHour(ctx context.Context, userID int64, action, target, ip string) error {
	var n int
	err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM audit_log WHERE target = ? AND user_id = ? AND action = ? AND at > ?",
		target, userID, action, FormatTime(time.Now().Add(-time.Hour))).Scan(&n)
	if err != nil || n > 0 {
		return err
	}
	return s.AuditNow(ctx, userID, action, target, "", ip)
}

func (s *Store) AuditLog(ctx context.Context, target string, limit, offset int) ([]AuditEntry, int, error) {
	var total int
	if err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM audit_log WHERE ? IN ('', target)", target).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.r.QueryContext(ctx, `SELECT a.at, coalesce(u.username, ''), a.action, a.target, a.detail, a.ip
		FROM audit_log a LEFT JOIN users u ON u.id = a.user_id WHERE ? IN ('', a.target)
		ORDER BY a.id DESC LIMIT ? OFFSET ?`, target, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at sql.NullString
		if err := rows.Scan(&at, &e.Username, &e.Action, &e.Target, &e.Detail, &e.IP); err != nil {
			return nil, 0, err
		}
		e.At = parseTime(at)
		out = append(out, e)
	}
	return out, total, rows.Err()
}
