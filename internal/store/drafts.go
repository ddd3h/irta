package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/textnorm"
)

// Link は社内文書への参照（版の指定は任意）。
type Link struct {
	PaperID int64
	Version int
}

// DraftInput は下書きに保存する内容。値の検証と正規化は呼び出し側で済ませておく。
type DraftInput struct {
	Title, TitleEn, Abstract, Lang string
	CategoryID                     int64
	DOI, RevisionNote              string
	Authors                        []Author
	FieldIDs                       []int64
	Tags                           []string
	References                     []string
	Repos                          []string
	Citations                      []Link
	Related                        []int64

	// 公開範囲は文書全体の設定なので、初回公開前の下書きでだけ使う。
	Visibility string
	AccessIDs  []int64
}

// Draft は下書き1件。CanEdit が false なら読むことだけができる。
type Draft struct {
	Paper   *Paper
	Version *Version
	CanEdit bool
}

// 下書きは管理者でも、投稿者・著者・許可された人でなければ見られない。
const draftEditable = `(p.owner_id = ? OR v.submitter_id = ?
	OR EXISTS (SELECT 1 FROM version_authors a WHERE a.version_id IN (v.id, p.latest_version_id) AND a.user_id = ?))`

// 公開後の閲覧者は管理者も変えられるので、管理者が自分を加えて改訂の下書きを読むことは防ぐ。
const draftReadable = `(` + draftEditable + ` OR EXISTS (SELECT 1 FROM paper_access ac JOIN users x ON x.id = ac.user_id
	WHERE ac.paper_id = p.id AND ac.user_id = ? AND (p.public_id IS NULL OR x.role <> 'admin')))`

// DraftTx は下書きを権限つきで読む。見る権限がなければ ErrNotFound。
func DraftTx(ctx context.Context, q querier, u *User, versionID int64) (*Draft, error) {
	var paperID int64
	var canEdit bool
	err := q.QueryRowContext(ctx, `SELECT p.id, `+draftEditable+` FROM versions v JOIN papers p ON p.id = v.paper_id
		WHERE v.id = ? AND v.version_no IS NULL AND `+draftReadable,
		u.ID, u.ID, u.ID, versionID, u.ID, u.ID, u.ID, u.ID).Scan(&paperID, &canEdit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p, err := PaperTx(ctx, q, paperID)
	if err != nil {
		return nil, err
	}
	v, err := VersionTx(ctx, q, versionID)
	if err != nil {
		return nil, err
	}
	return &Draft{Paper: p, Version: v, CanEdit: canEdit}, nil
}

func (s *Store) Draft(ctx context.Context, u *User, versionID int64) (*Draft, error) {
	return DraftTx(ctx, s.r, u, versionID)
}

// Drafts は、利用者が見られる下書きを更新の新しい順に返す。
func (s *Store) Drafts(ctx context.Context, u *User) ([]Draft, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+paperCols+`, v.id, v.title, v.updated_at, su.display_name, `+draftEditable+`
		FROM versions v JOIN papers p ON p.id = v.paper_id JOIN users ou ON ou.id = p.owner_id JOIN users su ON su.id = v.submitter_id
		WHERE v.version_no IS NULL AND `+draftReadable+` ORDER BY v.updated_at DESC, v.id DESC LIMIT 200`,
		u.ID, u.ID, u.ID, u.ID, u.ID, u.ID, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Draft
	for rows.Next() {
		d := Draft{Version: &Version{}}
		var updated sql.NullString
		p, err := scanPaper(rows, &d.Version.ID, &d.Version.Title, &updated, &d.Version.Submitter, &d.CanEdit)
		if err != nil {
			return nil, err
		}
		d.Paper, d.Version.UpdatedAt = p, parseTime(updated)
		out = append(out, d)
	}
	return out, rows.Err()
}

// OpenDraft は公開済み文書に作りかけの改訂があれば、そのIDを返す（なければ0）。
func (s *Store) OpenDraft(ctx context.Context, paperID int64) (int64, error) {
	var id int64
	err := s.r.QueryRowContext(ctx, "SELECT id FROM versions WHERE paper_id = ? AND version_no IS NULL", paperID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// CreatePaperDraft は新しい文書の下書きを作る。文書IDはまだ発行しない。
func CreatePaperDraft(ctx context.Context, tx *sql.Tx, u *User) (int64, error) {
	now := FormatTime(time.Now())
	res, err := tx.ExecContext(ctx, "INSERT INTO papers (owner_id, created_at) VALUES (?, ?)", u.ID, now)
	if err != nil {
		return 0, err
	}
	paperID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	res, err = tx.ExecContext(ctx, "INSERT INTO versions (paper_id, submitter_id, created_at, updated_at) VALUES (?, ?, ?, ?)", paperID, u.ID, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CreateRevisionDraft は最新版の書誌情報を写して、改訂の下書きを作る。PDFは写さない。
func CreateRevisionDraft(ctx context.Context, tx *sql.Tx, u *User, p *Paper) (int64, error) {
	now := FormatTime(time.Now())
	res, err := tx.ExecContext(ctx, `INSERT INTO versions (paper_id, title, title_en, abstract, lang, category_id, doi, submitter_id, created_at, updated_at)
		SELECT paper_id, title, title_en, abstract, lang, category_id, doi, ?, ?, ? FROM versions WHERE id = ?`, u.ID, now, now, p.LatestVersionID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, ErrConflict
		}
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for table, cols := range map[string]string{
		"version_authors": "position, name, name_key, affiliation, user_id", "version_fields": "field_id",
		"version_tags": "position, tag, tag_key", "version_citations": "position, cited_paper_id, cited_version",
		"version_related": "position, related_paper_id", "version_references": "position, body", "version_repos": "position, url",
	} {
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+" (version_id, "+cols+") SELECT ?, "+cols+" FROM "+table+" WHERE version_id = ?", id, p.LatestVersionID); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// SaveDraft は下書きの内容を置き換える。rev が古ければ、ほかの人の編集を上書きしないよう ErrConflict を返す。
func SaveDraft(ctx context.Context, tx *sql.Tx, d *Draft, rev int64, in *DraftInput) error {
	id := d.Version.ID
	res, err := tx.ExecContext(ctx, `UPDATE versions SET title = ?, title_en = ?, abstract = ?, lang = ?, category_id = ?, doi = ?,
		revision_note = ?, updated_at = ?, rev = rev + 1 WHERE id = ? AND rev = ? AND version_no IS NULL`,
		in.Title, in.TitleEn, in.Abstract, in.Lang, nullID(in.CategoryID), in.DOI, in.RevisionNote, FormatTime(time.Now()), id, rev)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrConflict
	}
	for _, t := range []string{"authors", "fields", "tags", "citations", "related", "references", "repos"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM version_"+t+" WHERE version_id = ?", id); err != nil {
			return err
		}
	}
	insert := func(q string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, q, args...)
		}
	}
	for i, a := range in.Authors {
		insert("INSERT INTO version_authors (version_id, position, name, name_key, affiliation, user_id) VALUES (?, ?, ?, ?, ?, ?)",
			id, i, a.Name, textnorm.Key(a.Name), a.Affiliation, nullID(a.UserID))
	}
	for _, f := range in.FieldIDs {
		insert("INSERT OR IGNORE INTO version_fields (version_id, field_id) VALUES (?, ?)", id, f)
	}
	for i, t := range in.Tags {
		insert("INSERT OR IGNORE INTO version_tags (version_id, position, tag, tag_key) VALUES (?, ?, ?, ?)", id, i, t, textnorm.Key(t))
	}
	for i, c := range in.Citations {
		var ver any
		if c.Version > 0 {
			ver = c.Version
		}
		insert("INSERT INTO version_citations (version_id, position, cited_paper_id, cited_version) VALUES (?, ?, ?, ?)", id, i, c.PaperID, ver)
	}
	for i, r := range in.Related {
		insert("INSERT INTO version_related (version_id, position, related_paper_id) VALUES (?, ?, ?)", id, i, r)
	}
	for i, r := range in.References {
		insert("INSERT INTO version_references (version_id, position, body) VALUES (?, ?, ?)", id, i, r)
	}
	for i, r := range in.Repos {
		insert("INSERT INTO version_repos (version_id, position, url) VALUES (?, ?, ?)", id, i, r)
	}
	if err != nil {
		return err
	}
	if d.Paper.PublicID == "" {
		return SetAccess(ctx, tx, d.Paper.ID, in.Visibility, in.AccessIDs)
	}
	return nil
}

// Links は版が持つ社内文書への参照を、閲覧者に見えるかどうかと合わせて返す。
// 編集者に見えない引用を、保存のときに黙って消さないために使う。
func (s *Store) Links(ctx context.Context, u *User, versionID int64) (hiddenCites []Link, hiddenRelated []int64, err error) {
	cond, args := visible(u)
	rows, err := s.r.QueryContext(ctx, `SELECT 0, ct.cited_paper_id, coalesce(ct.cited_version, 0) FROM version_citations ct
			JOIN papers p ON p.id = ct.cited_paper_id WHERE ct.version_id = ? AND NOT (`+cond+`)
		UNION ALL SELECT 1, r.related_paper_id, 0 FROM version_related r
			JOIN papers p ON p.id = r.related_paper_id WHERE r.version_id = ? AND NOT (`+cond+`)`,
		append(append([]any{versionID}, args...), append([]any{versionID}, args...)...)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var related bool
		var l Link
		if err := rows.Scan(&related, &l.PaperID, &l.Version); err != nil {
			return nil, nil, err
		}
		if related {
			hiddenRelated = append(hiddenRelated, l.PaperID)
		} else {
			hiddenCites = append(hiddenCites, l)
		}
	}
	return hiddenCites, hiddenRelated, rows.Err()
}

// SetDraftFile は下書きにPDFを結び付ける。
func SetDraftFile(ctx context.Context, tx *sql.Tx, versionID int64, f File) error {
	_, err := tx.ExecContext(ctx, `UPDATE versions SET file_path = ?, file_name = ?, file_size = ?, file_sha256 = ?, updated_at = ?, rev = rev + 1
		WHERE id = ? AND version_no IS NULL`, f.Path, f.Name, f.Size, f.SHA256, FormatTime(time.Now()), versionID)
	return err
}

// DeleteDraft は下書きを消す。一度も公開していない文書なら文書ごと消える。
func DeleteDraft(ctx context.Context, tx *sql.Tx, d *Draft) error {
	if d.Paper.PublicID == "" {
		_, err := tx.ExecContext(ctx, "DELETE FROM papers WHERE id = ?", d.Paper.ID)
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM versions WHERE id = ?", d.Version.ID)
	return err
}

// NextSeq はその年の次の通し番号を発行する。書き込みトランザクションの中なので重複しない。
func NextSeq(ctx context.Context, tx *sql.Tx, year int) (int, error) {
	var seq int
	err := tx.QueryRowContext(ctx, `INSERT INTO id_counters (year, last_seq) VALUES (?, 1)
		ON CONFLICT (year) DO UPDATE SET last_seq = last_seq + 1 RETURNING last_seq`, year).Scan(&seq)
	return seq, err
}

// AdvanceSeq は採番を seq まで進める（バックアップから戻した後に、発行済みの番号を飛ばすため）。
func AdvanceSeq(ctx context.Context, tx *sql.Tx, year, seq int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO id_counters (year, last_seq) VALUES (?, ?)
		ON CONFLICT (year) DO UPDATE SET last_seq = max(last_seq, excluded.last_seq)`, year, seq)
	return err
}

// Publication は下書きを公開版にするときに決まる値。
type Publication struct {
	Year, Seq int
	PublicID  string
	No        int
	At        time.Time
	FilePath  string
}

// Publish は下書きを公開版に変え、検索用の情報と通知の控えを同じトランザクションで作る。
func Publish(ctx context.Context, tx *sql.Tx, d *Draft, pub Publication) error {
	at := FormatTime(pub.At)
	event := "new"
	var err error
	if d.Paper.PublicID == "" {
		_, err = tx.ExecContext(ctx, `UPDATE papers SET year = ?, seq = ?, public_id = ?, published_at = ?, revised_at = ?,
			latest_version = ?, latest_version_id = ? WHERE id = ?`, pub.Year, pub.Seq, pub.PublicID, at, at, pub.No, d.Version.ID, d.Paper.ID)
	} else {
		event = "revised"
		_, err = tx.ExecContext(ctx, "UPDATE papers SET revised_at = ?, latest_version = ?, latest_version_id = ? WHERE id = ?",
			at, pub.No, d.Version.ID, d.Paper.ID)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE versions SET version_no = ?, status = 'preprint', published_at = ?, updated_at = ?, file_path = ? WHERE id = ?",
		pub.No, at, at, pub.FilePath, d.Version.ID); err != nil {
		return err
	}
	v := d.Version
	var authors, keywords []string
	for _, a := range v.Authors {
		authors = append(authors, textnorm.Key(a.Name))
	}
	for _, t := range v.Tags {
		keywords = append(keywords, textnorm.Fold(t))
	}
	for _, f := range v.Fields {
		keywords = append(keywords, textnorm.Fold(f.Name), textnorm.Fold(f.NameEn))
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO paper_search (paper_id, title, authors, abstract, keywords) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (paper_id) DO UPDATE SET title = excluded.title, authors = excluded.authors, abstract = excluded.abstract, keywords = excluded.keywords`,
		d.Paper.ID, textnorm.Fold(v.Title+"\n"+v.TitleEn), strings.Join(authors, "\n"), textnorm.Fold(v.Abstract), strings.Join(keywords, "\n")); err != nil {
		return err
	}
	return Enqueue(ctx, tx, event, d.Version.ID)
}

// Withdraw は文書を取り下げる。IDと書誌情報は残る。
func Withdraw(ctx context.Context, tx *sql.Tx, p *Paper, userID int64, reason string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE papers SET withdrawn_at = ?, withdrawn_by = ?, withdrawn_reason = ? WHERE id = ?",
		FormatTime(time.Now()), userID, reason, p.ID); err != nil {
		return err
	}
	return Enqueue(ctx, tx, "withdrawn", p.LatestVersionID)
}

func Restore(ctx context.Context, tx *sql.Tx, paperID int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE papers SET withdrawn_at = NULL, withdrawn_by = NULL, withdrawn_reason = '' WHERE id = ?", paperID)
	return err
}

// SetStatus は公開済みの版の状態（未査読・レビュー済み・承認済み）を変える。
func SetStatus(ctx context.Context, tx *sql.Tx, versionID int64, status string) error {
	_, err := tx.ExecContext(ctx, "UPDATE versions SET status = ? WHERE id = ? AND version_no IS NOT NULL", status, versionID)
	return err
}
