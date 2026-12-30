package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	VisibilityInternal   = "internal"
	VisibilityRestricted = "restricted"

	StatusDraft    = "draft"
	StatusPreprint = "preprint"
	StatusReviewed = "reviewed"
	StatusAccepted = "accepted"
)

// Term はカテゴリと研究分野に共通の分類項目。
type Term struct {
	ID     int64
	Slug   string
	Name   string
	NameEn string
	Sort   int
	Active bool
	Count  int
}

type Author struct {
	Name        string
	Affiliation string
	UserID      int64
	Username    string
}

type File struct {
	Path   string // data_dir からの相対パス
	Name   string // 投稿時の元のファイル名（表示用）
	Size   int64
	SHA256 string
}

type Paper struct {
	ID              int64
	PublicID        string
	Year            int
	OwnerID         int64
	OwnerName       string
	Visibility      string
	Latest          int
	LatestVersionID int64
	PublishedAt     time.Time
	RevisedAt       time.Time
	WithdrawnAt     time.Time
	WithdrawnReason string
}

func (p *Paper) Withdrawn() bool  { return !p.WithdrawnAt.IsZero() }
func (p *Paper) Restricted() bool { return p.Visibility == VisibilityRestricted }

type Version struct {
	ID           int64
	PaperID      int64
	No           int // 0 は下書き
	Status       string
	Title        string
	TitleEn      string
	Abstract     string
	Lang         string
	Category     Term
	DOI          string
	RevisionNote string
	SubmitterID  int64
	Submitter    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	PublishedAt  time.Time
	Rev          int64
	File         File

	Authors    []Author
	Fields     []Term
	Tags       []string
	References []string
	Repos      []string
}

// PaperRef は引用・関連などで別の文書を指すときの最小限の情報。
type PaperRef struct {
	PaperID   int64
	PublicID  string
	Version   int
	Title     string
	Authors   string
	Withdrawn bool
	Visible   bool
}

func (r PaperRef) ID() string {
	if r.Version > 0 {
		return fmt.Sprintf("%sv%d", r.PublicID, r.Version)
	}
	return r.PublicID
}

// visible は、閲覧者が公開済みの文書 p を見てよい条件を返す。
// 文書の題名や存在を外に出すSQLは、一覧・検索・引用・集計のどれでも必ずこの条件を通す。
func visible(v *User) (string, []any) {
	if v.IsAdmin() {
		return "p.public_id IS NOT NULL", nil
	}
	return `p.public_id IS NOT NULL AND (p.visibility = 'internal' OR p.owner_id = ?
		OR EXISTS (SELECT 1 FROM paper_access ac WHERE ac.paper_id = p.id AND ac.user_id = ?)
		OR EXISTS (SELECT 1 FROM version_authors va WHERE va.version_id = p.latest_version_id AND va.user_id = ?))`,
		[]any{v.ID, v.ID, v.ID}
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const paperCols = `p.id, coalesce(p.public_id, ''), coalesce(p.year, 0), p.owner_id, ou.display_name, p.visibility,
	p.latest_version, coalesce(p.latest_version_id, 0), p.published_at, p.revised_at, p.withdrawn_at, p.withdrawn_reason`

func scanPaper(r scanner, extra ...any) (*Paper, error) {
	var p Paper
	var pub, rev, wd sql.NullString
	err := r.Scan(append([]any{&p.ID, &p.PublicID, &p.Year, &p.OwnerID, &p.OwnerName, &p.Visibility, &p.Latest,
		&p.LatestVersionID, &pub, &rev, &wd, &p.WithdrawnReason}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.PublishedAt, p.RevisedAt, p.WithdrawnAt = parseTime(pub), parseTime(rev), parseTime(wd)
	return &p, nil
}

// Paper は公開済みの文書を返す。見る権限がない文書は、存在しない場合と同じ ErrNotFound にする。
func (s *Store) Paper(ctx context.Context, v *User, publicID string) (*Paper, error) {
	cond, args := visible(v)
	return scanPaper(s.r.QueryRowContext(ctx, "SELECT "+paperCols+
		" FROM papers p JOIN users ou ON ou.id = p.owner_id WHERE p.public_id = ? AND "+cond, append([]any{publicID}, args...)...))
}

// PaperTx は権限を確かめずに文書を読む。権限を確かめた後の更新処理で使う。
func PaperTx(ctx context.Context, q querier, id int64) (*Paper, error) {
	return scanPaper(q.QueryRowContext(ctx, "SELECT "+paperCols+" FROM papers p JOIN users ou ON ou.id = p.owner_id WHERE p.id = ?", id))
}

// CanEdit は公開済みの文書を改訂・取り下げできるかを返す（投稿者・最新版の著者・管理者）。
func CanEdit(ctx context.Context, q querier, v *User, p *Paper) (bool, error) {
	if v.IsAdmin() || p.OwnerID == v.ID {
		return true, nil
	}
	var n int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM version_authors WHERE version_id = ? AND user_id = ?", p.LatestVersionID, v.ID).Scan(&n)
	return n > 0, err
}

func (s *Store) CanEdit(ctx context.Context, v *User, p *Paper) (bool, error) {
	return CanEdit(ctx, s.r, v, p)
}

const versionCols = `v.id, v.paper_id, coalesce(v.version_no, 0), v.status, v.title, v.title_en, v.abstract, v.lang,
	coalesce(c.id, 0), coalesce(c.slug, ''), coalesce(c.name, ''), coalesce(c.name_en, ''),
	v.doi, v.revision_note, v.submitter_id, su.display_name, v.created_at, v.updated_at, v.published_at, v.rev,
	v.file_path, v.file_name, v.file_size, v.file_sha256`

const versionFrom = ` FROM versions v JOIN users su ON su.id = v.submitter_id LEFT JOIN categories c ON c.id = v.category_id `

func scanVersion(r scanner) (*Version, error) {
	var v Version
	var created, updated, pub sql.NullString
	err := r.Scan(&v.ID, &v.PaperID, &v.No, &v.Status, &v.Title, &v.TitleEn, &v.Abstract, &v.Lang,
		&v.Category.ID, &v.Category.Slug, &v.Category.Name, &v.Category.NameEn,
		&v.DOI, &v.RevisionNote, &v.SubmitterID, &v.Submitter, &created, &updated, &pub, &v.Rev,
		&v.File.Path, &v.File.Name, &v.File.Size, &v.File.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.CreatedAt, v.UpdatedAt, v.PublishedAt = parseTime(created), parseTime(updated), parseTime(pub)
	return &v, nil
}

// VersionTx は版を1つ、著者やタグまで含めて読む。
func VersionTx(ctx context.Context, q querier, id int64) (*Version, error) {
	v, err := scanVersion(q.QueryRowContext(ctx, "SELECT "+versionCols+versionFrom+"WHERE v.id = ?", id))
	if err != nil {
		return nil, err
	}
	return v, loadDetails(ctx, q, v)
}

func (s *Store) VersionByID(ctx context.Context, id int64) (*Version, error) {
	return VersionTx(ctx, s.r, id)
}

// Version は公開済みの版を返す。no が0なら最新版。文書の閲覧権限は Paper で確かめておくこと。
func (s *Store) Version(ctx context.Context, p *Paper, no int) (*Version, error) {
	if no == 0 {
		return VersionTx(ctx, s.r, p.LatestVersionID)
	}
	v, err := scanVersion(s.r.QueryRowContext(ctx, "SELECT "+versionCols+versionFrom+"WHERE v.paper_id = ? AND v.version_no = ?", p.ID, no))
	if err != nil {
		return nil, err
	}
	return v, loadDetails(ctx, s.r, v)
}

// History は公開済みの版を新しい順に返す（著者などの詳細は読まない）。
func (s *Store) History(ctx context.Context, paperID int64) ([]*Version, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT "+versionCols+versionFrom+
		"WHERE v.paper_id = ? AND v.version_no IS NOT NULL ORDER BY v.version_no DESC", paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func loadDetails(ctx context.Context, q querier, v *Version) error {
	authors, err := authorsOf(ctx, q, []int64{v.ID})
	if err != nil {
		return err
	}
	v.Authors = authors[v.ID]
	fields, err := q.QueryContext(ctx, `SELECT f.id, f.slug, f.name, f.name_en FROM version_fields vf JOIN fields f ON f.id = vf.field_id
		WHERE vf.version_id = ? ORDER BY f.sort, f.id`, v.ID)
	if err != nil {
		return err
	}
	defer fields.Close()
	for fields.Next() {
		var t Term
		if err := fields.Scan(&t.ID, &t.Slug, &t.Name, &t.NameEn); err != nil {
			return err
		}
		v.Fields = append(v.Fields, t)
	}
	if err := fields.Err(); err != nil {
		return err
	}
	if v.Tags, err = stringsOf(ctx, q, "SELECT tag FROM version_tags WHERE version_id = ? ORDER BY position", v.ID); err != nil {
		return err
	}
	if v.References, err = stringsOf(ctx, q, "SELECT body FROM version_references WHERE version_id = ? ORDER BY position", v.ID); err != nil {
		return err
	}
	v.Repos, err = stringsOf(ctx, q, "SELECT url FROM version_repos WHERE version_id = ? ORDER BY position", v.ID)
	return err
}

func stringsOf(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func authorsOf(ctx context.Context, q querier, versionIDs []int64) (map[int64][]Author, error) {
	out := map[int64][]Author{}
	if len(versionIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(versionIDs))
	for i, id := range versionIDs {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT a.version_id, a.name, a.affiliation, coalesce(u.id, 0), coalesce(u.username, '')
		FROM version_authors a LEFT JOIN users u ON u.id = a.user_id AND u.deleted_at IS NULL
		WHERE a.version_id IN (`+placeholders(len(args))+`) ORDER BY a.version_id, a.position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var a Author
		if err := rows.Scan(&id, &a.Name, &a.Affiliation, &a.UserID, &a.Username); err != nil {
			return nil, err
		}
		out[id] = append(out[id], a)
	}
	return out, rows.Err()
}

const authorNames = `(SELECT group_concat(name, '、') FROM (SELECT name FROM version_authors WHERE version_id = p.latest_version_id ORDER BY position))`

func (s *Store) refs(ctx context.Context, query string, args ...any) ([]PaperRef, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaperRef
	for rows.Next() {
		var r PaperRef
		if err := rows.Scan(&r.PaperID, &r.PublicID, &r.Version, &r.Title, &r.Authors, &r.Withdrawn, &r.Visible); err != nil {
			return nil, err
		}
		if !r.Visible {
			r = PaperRef{} // 見る権限のない文書は、件数のほかは何も渡さない
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Citations はその版が引用している社内文書を返す。見る権限がないものは Visible=false の空の項目になる。
func (s *Store) Citations(ctx context.Context, v *User, versionID int64) ([]PaperRef, error) {
	cond, args := visible(v)
	return s.refs(ctx, `SELECT p.id, coalesce(p.public_id, ''), coalesce(ct.cited_version, 0),
		coalesce((SELECT title FROM versions x WHERE x.paper_id = p.id AND x.version_no = coalesce(ct.cited_version, p.latest_version)), ''),
		coalesce(`+authorNames+`, ''), p.withdrawn_at IS NOT NULL, (`+cond+`)
		FROM version_citations ct JOIN papers p ON p.id = ct.cited_paper_id WHERE ct.version_id = ? ORDER BY ct.position`,
		append(args, versionID)...)
}

// CitedBy は、最新版でこの文書を引用している文書を返す。見る権限がないものは含めない。
func (s *Store) CitedBy(ctx context.Context, v *User, paperID int64) ([]PaperRef, error) {
	cond, args := visible(v)
	return s.refs(ctx, `SELECT p.id, p.public_id, 0, lv.title, coalesce(`+authorNames+`, ''), p.withdrawn_at IS NOT NULL, 1
		FROM papers p JOIN versions lv ON lv.id = p.latest_version_id
		WHERE EXISTS (SELECT 1 FROM version_citations ct WHERE ct.version_id = p.latest_version_id AND ct.cited_paper_id = ?)
		AND `+cond+` ORDER BY p.published_at DESC, p.id DESC`, append([]any{paperID}, args...)...)
}

// Related は関連文書を両方向から集める（こちらが挙げたものと、相手の最新版がこちらを挙げたもの）。
func (s *Store) Related(ctx context.Context, v *User, versionID, paperID int64) ([]PaperRef, error) {
	cond, args := visible(v)
	return s.refs(ctx, `SELECT p.id, p.public_id, 0, lv.title, coalesce(`+authorNames+`, ''), p.withdrawn_at IS NOT NULL, 1
		FROM papers p JOIN versions lv ON lv.id = p.latest_version_id
		WHERE p.id <> ? AND (p.id IN (SELECT related_paper_id FROM version_related WHERE version_id = ?)
			OR EXISTS (SELECT 1 FROM version_related r WHERE r.version_id = p.latest_version_id AND r.related_paper_id = ?))
		AND `+cond+` ORDER BY p.published_at DESC, p.id DESC`, append([]any{paperID, versionID, paperID}, args...)...)
}

// OwnRelated は版が自分で挙げた関連文書だけを返す（編集画面用）。
func (s *Store) OwnRelated(ctx context.Context, v *User, versionID int64) ([]PaperRef, error) {
	cond, args := visible(v)
	return s.refs(ctx, `SELECT p.id, coalesce(p.public_id, ''), 0, '', '', 0, (`+cond+`)
		FROM version_related r JOIN papers p ON p.id = r.related_paper_id WHERE r.version_id = ? ORDER BY r.position`,
		append(args, versionID)...)
}

// ResolveID は公開IDから文書を探す。見る権限がない文書は見つからない扱い。版の指定があればその存在も確かめる。
func (s *Store) ResolveID(ctx context.Context, v *User, publicID string, version int) (int64, error) {
	p, err := s.Paper(ctx, v, publicID)
	if err != nil {
		return 0, err
	}
	if version > p.Latest {
		return 0, ErrNotFound
	}
	return p.ID, nil
}

// AccessList は限定公開の文書や下書きを読める人のユーザー名を返す。
func (s *Store) AccessList(ctx context.Context, paperID int64) ([]string, error) {
	return stringsOf(ctx, s.r, `SELECT u.username FROM paper_access a JOIN users u ON u.id = a.user_id WHERE a.paper_id = ? ORDER BY u.username`, paperID)
}

// SetAccess は公開範囲と、読める人の一覧を置き換える。
func SetAccess(ctx context.Context, tx *sql.Tx, paperID int64, visibility string, userIDs []int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE papers SET visibility = ? WHERE id = ?", visibility, paperID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM paper_access WHERE paper_id = ?", paperID); err != nil {
		return err
	}
	for _, id := range userIDs {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO paper_access (paper_id, user_id) VALUES (?, ?)", paperID, id); err != nil {
			return err
		}
	}
	return nil
}

// Item は一覧の1行。
type Item struct {
	Paper
	Version Version
}

func (it Item) FullID() string { return fmt.Sprintf("%sv%d", it.PublicID, it.Latest) }

// Filter は一覧と検索に共通の絞り込み条件。空の項目は無視する。
type Filter struct {
	Terms    []string // 題名・著者・要旨・キーワード・ID のどれかに含まれる語（すべて満たす）
	Title    []string
	Author   []string
	Abstract []string
	Keyword  []string
	IDPart   string

	Category  string
	Field     string
	AuthorKey string
	TagKey    string
	Year      int
	Status    string
	From, To  time.Time // 初回公開日。To は含まない

	RevisedOnly   bool
	HideWithdrawn bool
	Sort          string // "new"（既定）, "old", "revised"
	Limit, Offset int
}

func (f Filter) where(v *User) (string, []any) {
	cond, args := visible(v)
	conds := []string{cond}
	add := func(c string, a ...any) { conds = append(conds, c); args = append(args, a...) }
	for _, t := range f.Terms {
		add(`(instr(ps.title, ?) OR instr(ps.authors, ?) OR instr(ps.abstract, ?) OR instr(ps.keywords, ?) OR instr(p.public_id, ?))`,
			t, strings.ReplaceAll(t, " ", ""), t, t, t)
	}
	for col, terms := range map[string][]string{"title": f.Title, "abstract": f.Abstract, "keywords": f.Keyword, "authors": f.Author} {
		for _, t := range terms {
			add("instr(ps."+col+", ?)", t)
		}
	}
	if f.IDPart != "" {
		add("instr(p.public_id, ?)", f.IDPart)
	}
	if f.Category != "" {
		add("c.slug = ?", f.Category)
	}
	if f.Field != "" {
		add("EXISTS (SELECT 1 FROM version_fields vf JOIN fields f ON f.id = vf.field_id WHERE vf.version_id = v.id AND f.slug = ?)", f.Field)
	}
	if f.AuthorKey != "" {
		add("EXISTS (SELECT 1 FROM version_authors a WHERE a.version_id = v.id AND a.name_key = ?)", f.AuthorKey)
	}
	if f.TagKey != "" {
		add("EXISTS (SELECT 1 FROM version_tags t WHERE t.version_id = v.id AND t.tag_key = ?)", f.TagKey)
	}
	if f.Year != 0 {
		add("p.year = ?", f.Year)
	}
	switch f.Status {
	case "":
	case "withdrawn":
		add("p.withdrawn_at IS NOT NULL")
	default:
		add("v.status = ? AND p.withdrawn_at IS NULL", f.Status)
	}
	if !f.From.IsZero() {
		add("p.published_at >= ?", FormatTime(f.From))
	}
	if !f.To.IsZero() {
		add("p.published_at < ?", FormatTime(f.To))
	}
	if f.RevisedOnly {
		add("p.latest_version > 1")
	}
	if f.HideWithdrawn {
		add("p.withdrawn_at IS NULL")
	}
	return strings.Join(conds, " AND "), args
}

// List は条件に合う文書を最新版の情報で返す。要旨は一覧に必要な長さだけ読む。
func (s *Store) List(ctx context.Context, v *User, f Filter) ([]Item, int, error) {
	where, args := f.where(v)
	from := ` FROM papers p JOIN versions v ON v.id = p.latest_version_id JOIN categories c ON c.id = v.category_id
		JOIN users ou ON ou.id = p.owner_id JOIN paper_search ps ON ps.paper_id = p.id WHERE ` + where
	var total int
	if err := s.r.QueryRowContext(ctx, "SELECT count(*)"+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := map[string]string{
		"old":     "p.published_at, p.id",
		"revised": "p.revised_at DESC, p.id DESC",
	}[f.Sort]
	if order == "" {
		order = "p.published_at DESC, p.id DESC"
	}
	rows, err := s.r.QueryContext(ctx, "SELECT "+paperCols+`, v.id, v.status, v.title, v.title_en, substr(v.abstract, 1, 280), v.lang,
		c.slug, c.name, c.name_en, v.published_at`+from+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Item
	var ids []int64
	for rows.Next() {
		var it Item
		var pub sql.NullString
		x := &it.Version
		p, err := scanPaper(rows, &x.ID, &x.Status, &x.Title, &x.TitleEn, &x.Abstract, &x.Lang,
			&x.Category.Slug, &x.Category.Name, &x.Category.NameEn, &pub)
		if err != nil {
			return nil, 0, err
		}
		it.Paper, x.No, x.PublishedAt = *p, p.Latest, parseTime(pub)
		out = append(out, it)
		ids = append(ids, x.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	authors, err := authorsOf(ctx, s.r, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range out {
		out[i].Version.Authors = authors[out[i].Version.ID]
	}
	if err := s.loadListTags(ctx, out, ids); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (s *Store) loadListTags(ctx context.Context, items []Item, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	at := map[int64]*Version{}
	args := make([]any, 0, 2*len(ids))
	for i := range items {
		at[items[i].Version.ID] = &items[i].Version
		args = append(args, items[i].Version.ID)
	}
	in := placeholders(len(ids))
	rows, err := s.r.QueryContext(ctx, `SELECT version_id, 0, position, tag, '' FROM version_tags WHERE version_id IN (`+in+`)
		UNION ALL SELECT vf.version_id, 1, f.sort, f.name, f.slug FROM version_fields vf JOIN fields f ON f.id = vf.field_id
		WHERE vf.version_id IN (`+in+`) ORDER BY 1, 2, 3`, append(args, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var isField bool
		var pos int
		var name, slug string
		if err := rows.Scan(&id, &isField, &pos, &name, &slug); err != nil {
			return err
		}
		if isField {
			at[id].Fields = append(at[id].Fields, Term{Name: name, Slug: slug})
		} else {
			at[id].Tags = append(at[id].Tags, name)
		}
	}
	return rows.Err()
}

type Count struct {
	Label string
	Key   string
	N     int
}

func (s *Store) counts(ctx context.Context, v *User, sel, join, tail string) ([]Count, error) {
	cond, args := visible(v)
	rows, err := s.r.QueryContext(ctx, "SELECT "+sel+", count(DISTINCT p.id) FROM papers p "+join+" WHERE "+cond+" "+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Count
	for rows.Next() {
		var c Count
		if err := rows.Scan(&c.Label, &c.Key, &c.N); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) YearCounts(ctx context.Context, v *User) ([]Count, error) {
	return s.counts(ctx, v, "CAST(p.year AS TEXT), CAST(p.year AS TEXT)", "", "GROUP BY p.year ORDER BY p.year DESC")
}

func (s *Store) AuthorCounts(ctx context.Context, v *User) ([]Count, error) {
	return s.counts(ctx, v, "min(a.name), a.name_key", "JOIN version_authors a ON a.version_id = p.latest_version_id",
		"GROUP BY a.name_key ORDER BY a.name_key")
}

func (s *Store) TagCounts(ctx context.Context, v *User) ([]Count, error) {
	return s.counts(ctx, v, "min(t.tag), t.tag_key", "JOIN version_tags t ON t.version_id = p.latest_version_id",
		"GROUP BY t.tag_key ORDER BY count(DISTINCT p.id) DESC, t.tag_key")
}

type Stats struct {
	Papers   int
	Versions int
	Authors  int
	ThisYear int
}

func (s *Store) Stats(ctx context.Context, v *User, year int) (Stats, error) {
	cond, args := visible(v)
	var st Stats
	err := s.r.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(p.latest_version), 0), coalesce(sum(p.year = ?), 0)
		FROM papers p WHERE `+cond, append([]any{year}, args...)...).Scan(&st.Papers, &st.Versions, &st.ThisYear)
	if err != nil {
		return st, err
	}
	err = s.r.QueryRowContext(ctx, `SELECT count(DISTINCT a.name_key) FROM papers p
		JOIN version_authors a ON a.version_id = p.latest_version_id WHERE `+cond, args...).Scan(&st.Authors)
	return st, err
}

// Taxonomy は "categories" か "fields" を、閲覧者に見える文書の件数つきで返す。
func (s *Store) Taxonomy(ctx context.Context, v *User, kind string, onlyActive bool) ([]Term, error) {
	cond, args := visible(v)
	link := "SELECT v.category_id AS term_id, p.id FROM papers p JOIN versions v ON v.id = p.latest_version_id WHERE " + cond
	if kind == "fields" {
		link = "SELECT vf.field_id AS term_id, p.id FROM papers p JOIN version_fields vf ON vf.version_id = p.latest_version_id WHERE " + cond
	} else if kind != "categories" {
		return nil, fmt.Errorf("unknown taxonomy %q", kind)
	}
	q := `SELECT t.id, t.slug, t.name, t.name_en, t.sort, t.active, coalesce(n.c, 0) FROM ` + kind + ` t
		LEFT JOIN (SELECT term_id, count(*) AS c FROM (` + link + `) GROUP BY term_id) n ON n.term_id = t.id`
	if onlyActive {
		q += " WHERE t.active = 1"
	}
	rows, err := s.r.QueryContext(ctx, q+" ORDER BY t.sort, t.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Term
	for rows.Next() {
		var t Term
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.NameEn, &t.Sort, &t.Active, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SaveTerm は分類項目を追加または更新する。使われている項目を壊さないよう、削除はなく非表示だけがある。
func SaveTerm(ctx context.Context, tx *sql.Tx, kind string, t Term) error {
	if kind != "categories" && kind != "fields" {
		return fmt.Errorf("unknown taxonomy %q", kind)
	}
	var err error
	if t.ID == 0 {
		_, err = tx.ExecContext(ctx, "INSERT INTO "+kind+" (slug, name, name_en, sort, active) VALUES (?, ?, ?, ?, ?)", t.Slug, t.Name, t.NameEn, t.Sort, t.Active)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE "+kind+" SET name = ?, name_en = ?, sort = ?, active = ? WHERE id = ?", t.Name, t.NameEn, t.Sort, t.Active, t.ID)
	}
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrConflict
	}
	return err
}

// NameOrEn は英語の文書では英語名を、それ以外では日本語名を返す。
func (t Term) NameOrEn(lang string) string {
	if lang == "en" && t.NameEn != "" {
		return t.NameEn
	}
	return t.Name
}
