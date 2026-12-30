// Package store はSQLiteへの読み書きをまとめる。閲覧権限の条件もここで一元管理する。
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*.sql
var embedded embed.FS

var migrationFS fs.ReadFileFS = embedded // テストだけが差し替える

var (
	ErrNotFound = errors.New("見つかりません")
	ErrConflict = errors.New("ほかの人が先に更新しました")
)

// TimeFormat はDBに保存する日時の形式。辞書順と時刻順が一致する。
const TimeFormat = "2006-01-02T15:04:05Z"

func FormatTime(t time.Time) string { return t.UTC().Format(TimeFormat) }

func parseTime(s sql.NullString) time.Time {
	t, _ := time.Parse(TimeFormat, s.String)
	return t
}

// Store は書き込み用の接続1本と、読み取り用の接続少数を持つ。
// SQLiteの書き込みは同時に1つなので、順番待ちはGoの接続プールに任せる。
type Store struct {
	w    *sql.DB
	r    *sql.DB
	path string
}

func dsn(path string, extra ...string) string {
	q := url.Values{}
	for _, p := range append([]string{"busy_timeout(5000)", "foreign_keys(1)", "cache_size(-1024)"}, extra...) {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: q.Encode()}).String()
}

// Open はDBを開き、未適用のマイグレーションを当てる。
func Open(ctx context.Context, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	// SQLiteに任せると0644で作られるので、先に0600の空ファイルを用意する。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()

	w, err := sql.Open("sqlite", dsn(path, "journal_mode(WAL)", "synchronous(FULL)"))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn(path, "query_only(1)"))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	r.SetMaxIdleConns(1)
	s := &Store{w: w, r: r, path: path}
	if err := s.migrate(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return errors.Join(s.r.Close(), s.w.Close()) }

// Ping はヘルスチェック用に、実際に表を読めるかを確かめる。
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.r.QueryRowContext(ctx, "SELECT count(*) FROM categories").Scan(&n)
}

// Write は1つの書き込みトランザクションで fn を実行する。
func (s *Store) Write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type migration struct {
	version int
	name    string
	sql     string
	sum     string
}

func migrations() ([]migration, error) {
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []migration
	for _, n := range names {
		b, err := migrationFS.ReadFile(n)
		if err != nil {
			return nil, err
		}
		base := strings.TrimSuffix(filepath.Base(n), ".sql")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return nil, fmt.Errorf("マイグレーション名が正しくありません: %s", n)
		}
		sum := sha256.Sum256(b)
		out = append(out, migration{v, base, string(b), hex.EncodeToString(sum[:])})
	}
	return out, nil
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, sha256 TEXT NOT NULL, applied_at TEXT NOT NULL) STRICT`); err != nil {
		return err
	}
	all, err := migrations()
	if err != nil {
		return err
	}
	applied := map[int]string{}
	rows, err := s.w.QueryContext(ctx, "SELECT version, sha256 FROM schema_migrations")
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			rows.Close()
			return err
		}
		applied[v] = sum
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	var pending []migration
	for _, m := range all {
		sum, ok := applied[m.version]
		if !ok {
			pending = append(pending, m)
		} else if sum != m.sum {
			return fmt.Errorf("適用済みのマイグレーション %s の内容が変わっています", m.name)
		}
		delete(applied, m.version)
	}
	if len(applied) > 0 {
		return errors.New("DBがこのバイナリより新しい版で作られています。新しいirtaを使うか、バックアップから戻してください")
	}
	if len(pending) == 0 {
		return nil
	}
	if len(pending) < len(all) {
		// 既存データがあるときは、変更前のコピーをDBの隣に残す。
		snap := fmt.Sprintf("%s.before-%04d-%s", s.path, pending[0].version, time.Now().UTC().Format("20060102T150405Z"))
		if err := s.Snapshot(ctx, snap); err != nil {
			return fmt.Errorf("マイグレーション前のコピーを作れません: %w", err)
		}
	}
	for _, m := range pending {
		err := s.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations VALUES (?, ?, ?, ?)",
				m.version, m.name, m.sum, FormatTime(time.Now()))
			return err
		})
		if err != nil {
			return fmt.Errorf("マイグレーション %s に失敗しました: %w", m.name, err)
		}
	}
	return nil
}

// Snapshot は稼働中でも整合の取れたDBのコピーを dst に作る。dst は存在してはならない。
func (s *Store) Snapshot(ctx context.Context, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%s はすでにあります", dst)
	}
	// VACUUM INTO は空のファイルになら書けるので、権限を絞ったファイルを先に作る。
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	if _, err := s.w.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		os.Remove(dst)
		return err
	}
	f, err = os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// CheckIntegrity はSQLite自身の検査を実行し、見つかった問題を返す。
func (s *Store) CheckIntegrity(ctx context.Context) ([]string, error) {
	var out []string
	rows, err := s.r.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return nil, err
		}
		if msg != "ok" {
			out = append(out, msg)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fk, err := s.r.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	defer fk.Close()
	for fk.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var idx int
		if err := fk.Scan(&table, &rowid, &parent, &idx); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("外部キーの不整合: %s の行 %d が %s を参照できません", table, rowid.Int64, parent))
	}
	return out, fk.Err()
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// OpenReadOnly はバックアップのコピーなど、書き込みのないDBを変更せずに開く。
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	r, err := sql.Open("sqlite", dsn(path, "query_only(1)")+"&mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	r.SetMaxOpenConns(2)
	return &Store{w: r, r: r, path: path}, nil
}

// CheckRecords は採番と版の並びに矛盾がないかを調べる。
func (s *Store) CheckRecords(ctx context.Context) ([]string, error) {
	return stringsOf(ctx, s.r, `
		SELECT '採番の記録が発行済みの番号より小さい: ' || p.year || '年' FROM papers p LEFT JOIN id_counters c ON c.year = p.year
			WHERE p.public_id IS NOT NULL GROUP BY p.year HAVING max(p.seq) > coalesce(max(c.last_seq), 0)
		UNION ALL
		SELECT '版の並びが壊れている: ' || p.public_id FROM papers p JOIN versions v ON v.paper_id = p.id AND v.version_no IS NOT NULL
			GROUP BY p.id HAVING count(*) <> p.latest_version OR max(v.version_no) <> p.latest_version
				OR max(CASE WHEN v.id = p.latest_version_id THEN v.version_no END) IS NOT p.latest_version
		UNION ALL
		SELECT '検索用の情報がない: ' || p.public_id FROM papers p WHERE p.public_id IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM paper_search s WHERE s.paper_id = p.id)`)
}

// IsFull は、ディスクの空きがなくてDBに書けなかったエラーかどうかを返す。
func IsFull(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_FULL
}
