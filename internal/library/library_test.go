package library_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddd3h/irta/internal/archive"
	"github.com/ddd3h/irta/internal/devdata"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
)

var ctx = context.Background()

type env struct {
	*testing.T
	dir string
	lib *library.Library
	now time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{T: t, dir: t.TempDir(), now: time.Date(2026, 6, 1, 3, 0, 0, 0, time.UTC)}
	e.open()
	t.Cleanup(func() { e.close() })
	return e
}

func (e *env) open() {
	e.Helper()
	fs, err := files.Open(e.dir)
	if err != nil {
		e.Fatal(err)
	}
	db, err := store.Open(ctx, archive.DatabasePath(e.dir))
	if err != nil {
		e.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Tokyo")
	e.lib = library.New(db, fs, loc)
	e.lib.Now = func() time.Time { return e.now }
}

func (e *env) close() { e.lib.DB.Close(); e.lib.Files.Close() }

func (e *env) user(name, role string) *store.User {
	e.Helper()
	u := &store.User{Username: name, DisplayName: name, Role: role, State: "active"}
	if err := e.lib.DB.Write(ctx, func(tx *sql.Tx) error { return store.CreateUser(ctx, tx, u) }); err != nil {
		e.Fatal(err)
	}
	return u
}

func input(title string, authors ...store.Author) *store.DraftInput {
	if authors == nil {
		authors = []store.Author{{Name: "山田 太郎"}}
	}
	return &store.DraftInput{Title: title, Lang: "ja", CategoryID: 2, Authors: authors, Visibility: store.VisibilityInternal}
}

// publish は文書を1つ公開し、公開した版を返す。
func (e *env) publish(u *store.User, in *store.DraftInput) (*store.Paper, *store.Version) {
	e.Helper()
	id, err := e.lib.NewDraft(ctx, u)
	if err != nil {
		e.Fatal(err)
	}
	if err := devdata.PublishWith(ctx, e.lib, u, id, in, devdata.PDF(in.Title, "", 0)); err != nil {
		e.Fatal(err)
	}
	p, v, err := e.lib.DB.PaperOfVersion(ctx, id)
	if err != nil {
		e.Fatal(err)
	}
	return p, v
}

func (e *env) revise(u *store.User, p *store.Paper, in *store.DraftInput) *store.Version {
	e.Helper()
	id, err := e.lib.Revise(ctx, u, p.ID)
	if err != nil {
		e.Fatal(err)
	}
	if err := devdata.PublishWith(ctx, e.lib, u, id, in, devdata.PDF(in.Title, "rev", 0)); err != nil {
		e.Fatal(err)
	}
	v, err := e.lib.DB.VersionByID(ctx, id)
	if err != nil {
		e.Fatal(err)
	}
	return v
}

func (e *env) problems() []string {
	e.Helper()
	var out []string
	if _, err := archive.Verify(ctx, e.lib.DB, e.lib.Files, true, func(p string) { out = append(out, p) }); err != nil {
		e.Fatal(err)
	}
	return out
}

func TestNumberingAndYearBoundary(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	// 日本時間では2026-12-31 23:59:59 と 2027-01-01 00:00:00。UTCではどちらも2026年。
	e.now = time.Date(2026, 12, 31, 14, 59, 59, 0, time.UTC)
	a, _ := e.publish(u, input("年内"))
	e.now = e.now.Add(time.Second)
	b, _ := e.publish(u, input("年明け"))
	c, _ := e.publish(u, input("年明け2"))
	if a.PublicID != "2026.00001" || b.PublicID != "2027.00001" || c.PublicID != "2027.00002" {
		t.Errorf("ids: %s %s %s", a.PublicID, b.PublicID, c.PublicID)
	}
	// 年をまたいで改訂しても、元のIDのまま版だけが進む。
	if v := e.revise(u, a, input("年内（改訂）")); v.No != 2 || !strings.HasSuffix(v.File.Path, "2026/00001/v2/2026.00001v2.pdf") {
		t.Errorf("revision: v%d %s", v.No, v.File.Path)
	}
}

func TestConcurrentPublishIsUnique(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	const n = 40
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			id, err := e.lib.NewDraft(ctx, u)
			if err == nil {
				err = devdata.PublishWith(ctx, e.lib, u, id, input(fmt.Sprint("文書", i)), devdata.PDF("x", "", 0))
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	items, total, err := e.lib.DB.List(ctx, u, store.Filter{Limit: 100})
	if err != nil || total != n {
		t.Fatalf("total %d, %v", total, err)
	}
	seen := map[string]bool{}
	for _, it := range items {
		seen[it.PublicID] = true
	}
	for i := 1; i <= n; i++ {
		if !seen[fmt.Sprintf("2026.%05d", i)] {
			t.Errorf("2026.%05d がない", i)
		}
	}
	if p := e.problems(); len(p) > 0 {
		t.Error(p)
	}
}

func TestDoublePublishAndStaleRevision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	id, _ := e.lib.NewDraft(ctx, u)
	if err := devdata.PublishWith(ctx, e.lib, u, id, input("一度だけ"), devdata.PDF("x", "", 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.Publish(ctx, u, id, 3, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("二重の公開: %v", err)
	}
	// 確認画面を開いた後に中身が変わっていたら、公開しない。
	id2, _ := e.lib.NewDraft(ctx, u)
	d, _ := e.lib.DB.Draft(ctx, u, id2)
	if err := e.lib.Save(ctx, u, id2, d.Version.Rev, input("変更後")); err != nil {
		t.Fatal(err)
	}
	if err := e.lib.Save(ctx, u, id2, d.Version.Rev, input("古い画面から")); !errors.Is(err, store.ErrConflict) {
		t.Errorf("古い画面からの保存: %v", err)
	}
	if _, err := e.lib.Publish(ctx, u, id2, d.Version.Rev, ""); !errors.Is(err, store.ErrConflict) {
		t.Errorf("古い画面からの公開: %v", err)
	}
}

func TestFailedPublishDoesNotBurnIDOrLeaveFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	id, _ := e.lib.NewDraft(ctx, u)
	d, _ := e.lib.DB.Draft(ctx, u, id)
	if err := e.lib.Save(ctx, u, id, d.Version.Rev, input("PDFなし")); err != nil {
		t.Fatal(err)
	}
	var inc library.Incomplete
	if _, err := e.lib.Publish(ctx, u, id, d.Version.Rev+1, ""); !errors.As(err, &inc) || len(inc) != 1 {
		t.Fatalf("PDFなしの公開: %v", err)
	}
	// ファイルを置いた後のDB更新を失敗させても、ファイルも番号も残らない。
	raw, err := sql.Open("sqlite", archive.DatabasePath(e.dir))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("CREATE TRIGGER boom BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT, 'boom'); END"); err != nil {
		t.Fatal(err)
	}
	if err := devdata.PublishWith(ctx, e.lib, u, id, input("失敗する公開"), devdata.PDF("x", "", 0)); err == nil {
		t.Fatal("失敗するはず")
	}
	if _, err := os.Stat(filepath.Join(e.dir, "documents/2026/00001")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("失敗した公開のファイルが残っている: %v", err)
	}
	raw.Exec("DROP TRIGGER boom")
	d, _ = e.lib.DB.Draft(ctx, u, id)
	got, err := e.lib.Publish(ctx, u, id, d.Version.Rev, "")
	if err != nil || got.String() != "2026.00001v1" {
		t.Errorf("やり直した公開: %v %v", got, err)
	}
	if p := e.problems(); len(p) > 0 {
		t.Error(p)
	}
}

func TestLeftoverDirectoriesAreNeverReused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	// 古いバックアップから戻したDBの隣に、発行済みの文書だけが残っている状況。
	old := filepath.Join(e.dir, "documents/2026/00001/v1")
	if err := os.MkdirAll(old, 0o750); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(old, "2026.00001v1.pdf"), []byte("old"), 0o640)
	p, _ := e.publish(u, input("新しい文書"))
	if p.PublicID != "2026.00002" {
		t.Errorf("発行済みかもしれない番号を使った: %s", p.PublicID)
	}
	if b, _ := os.ReadFile(filepath.Join(old, "2026.00001v1.pdf")); string(b) != "old" {
		t.Error("残っていたファイルを書き換えた")
	}
	if len(e.problems()) == 0 {
		t.Error("DBにないファイルを検出できていない")
	}
}

func TestPublishedRecordsAreImmutable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	in := input("原本")
	in.Tags, in.FieldIDs = []string{"タグ"}, []int64{1}
	p, v := e.publish(u, in)
	raw, err := sql.Open("sqlite", archive.DatabasePath(e.dir)+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range []string{
		"UPDATE versions SET title = '改ざん'", "UPDATE versions SET file_sha256 = 'x'", "UPDATE versions SET version_no = NULL", "DELETE FROM versions",
		"DELETE FROM papers", "UPDATE papers SET public_id = '2026.00009', seq = 9", "UPDATE id_counters SET last_seq = 0", "DELETE FROM id_counters",
		"UPDATE version_authors SET name = '別人'", "DELETE FROM version_authors", "DELETE FROM version_tags", "DELETE FROM version_fields",
		"INSERT INTO version_references (version_id, position, body) VALUES (1, 0, 'x')", "UPDATE audit_log SET action = 'x'", "DELETE FROM audit_log",
	} {
		if _, err := raw.Exec(q); err == nil {
			t.Errorf("通ってしまった: %s", q)
		}
	}
	if v2 := e.revise(u, p, input("改訂後")); v2.No != 2 {
		t.Errorf("v%d", v2.No)
	}
	// 過去の版は、書誌情報もファイルも元のまま残る。
	old, err := e.lib.DB.Version(ctx, p, 1)
	if err != nil || old.Title != "原本" || old.Tags[0] != "タグ" || old.File.SHA256 != v.File.SHA256 {
		t.Errorf("過去の版が変わった: %+v %v", old, err)
	}
	if _, sum, err := e.lib.Files.Sum(old.File.Path); err != nil || sum != v.File.SHA256 {
		t.Errorf("過去の版のファイル: %s %v", sum, err)
	}
}

func TestSearch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	a := input("分散処理環境におけるキャッシュ戦略", store.Author{Name: "山田　太郎"}, store.Author{Name: "Suzuki, Hanako"})
	a.Abstract, a.Tags, a.FieldIDs = "ＡＰＩの応答時間を検証した。100%の再現ではない。", []string{"性能評価"}, []int64{3}
	e.publish(u, a)
	e.now = e.now.AddDate(0, 1, 0)
	b := input("Cache invalidation notes", store.Author{Name: "佐藤 純"})
	b.CategoryID = 3
	e.publish(u, b)

	cases := []struct {
		name string
		f    store.Filter
		want int
	}{
		{"2文字の漢字", store.Filter{Terms: []string{"検証"}}, 1},
		{"語の途中", store.Filter{Terms: []string{"散処理"}}, 1},
		{"全角英字を半角で", store.Filter{Terms: []string{"api"}}, 1},
		{"すべての語を含む", store.Filter{Terms: []string{"キャッシュ", "性能"}}, 1},
		{"1語でも欠ければ外れる", store.Filter{Terms: []string{"キャッシュ", "存在しない"}}, 0},
		{"空白なしの著者名", store.Filter{Terms: []string{"山田太郎"}}, 1},
		{"著者欄", store.Filter{Author: []string{"suzuki"}}, 1},
		{"題名欄に著者名", store.Filter{Title: []string{"山田"}}, 0},
		{"文書ID", store.Filter{Terms: []string{"2026.00002"}}, 1},
		{"記号はそのまま探す", store.Filter{Terms: []string{"100%"}}, 1},
		{"ワイルドカードとして働かない", store.Filter{Terms: []string{"%"}, Title: []string{"_"}}, 0},
		{"SQLの記号", store.Filter{Terms: []string{"'; DROP TABLE papers; --"}}, 0},
		{"カテゴリ", store.Filter{Category: "research-note"}, 1},
		{"分野", store.Filter{Field: "distributed-systems"}, 1},
		{"分野の名前", store.Filter{Keyword: []string{"分散システム"}}, 1},
		{"著者別（空白の違いを無視）", store.Filter{AuthorKey: "山田太郎"}, 1},
		{"タグ別", store.Filter{TagKey: "性能評価"}, 1},
		{"期間", store.Filter{From: e.now.AddDate(0, 0, -1)}, 1},
		{"期間の終わり", store.Filter{To: e.now.AddDate(0, 0, -1)}, 1},
		{"年", store.Filter{Year: 2025}, 0},
		{"改訂あり", store.Filter{RevisedOnly: true}, 0},
	}
	for _, c := range cases {
		c.f.Limit = 10
		items, total, err := e.lib.DB.List(ctx, u, c.f)
		if err != nil || total != c.want || len(items) != c.want {
			t.Errorf("%s: %d件 (want %d) %v", c.name, total, c.want, err)
		}
	}
}

func TestVisibility(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, author, reader, other, admin := e.user("owner", "member"), e.user("author", "member"), e.user("reader", "member"), e.user("other", "member"), e.user("boss", "admin")
	public, _ := e.publish(owner, input("公開文書"))
	in := input("極秘計画", store.Author{Name: "著者", UserID: author.ID})
	in.Tags, in.Visibility, in.AccessIDs = []string{"秘密タグ"}, store.VisibilityRestricted, []int64{reader.ID}
	in.Citations = []store.Link{{PaperID: public.ID, Version: 1}}
	in.Related = []int64{public.ID}
	secret, _ := e.publish(owner, in)
	citing := input("極秘を引用する公開文書")
	citing.Citations = []store.Link{{PaperID: secret.ID}}
	_, citingV := e.publish(owner, citing)

	for _, u := range []*store.User{owner, author, reader, admin} {
		if _, err := e.lib.DB.Paper(ctx, u, secret.PublicID); err != nil {
			t.Errorf("%s は読めるはず: %v", u.Username, err)
		}
	}
	db := e.lib.DB
	if _, err := db.Paper(ctx, other, secret.PublicID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("限定公開が見えた: %v", err)
	}
	if _, err := db.ResolveID(ctx, other, secret.PublicID, 0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("引用欄から存在が分かる: %v", err)
	}
	for _, f := range []store.Filter{{Terms: []string{"極秘計画"}}, {IDPart: secret.PublicID}, {TagKey: "秘密タグ"}, {Year: 2026}} {
		f.Limit = 10
		items, _, _ := db.List(ctx, other, f)
		for _, it := range items {
			if it.PublicID == secret.PublicID {
				t.Errorf("一覧に出た: %+v", f)
			}
		}
	}
	if tags, _ := db.TagCounts(ctx, other); len(tags) != 0 {
		t.Errorf("タグ一覧から漏れた: %v", tags)
	}
	if st, _ := db.Stats(ctx, other, 2026); st.Papers != 2 {
		t.Errorf("件数から漏れた: %+v", st)
	}
	if refs, _ := db.CitedBy(ctx, other, public.ID); len(refs) != 0 {
		t.Errorf("被引用から漏れた: %v", refs)
	}
	if refs, _ := db.Related(ctx, other, public.LatestVersionID, public.ID); len(refs) != 0 {
		t.Errorf("関連文書から漏れた: %v", refs)
	}
	if refs, _ := db.CitedBy(ctx, reader, public.ID); len(refs) != 1 {
		t.Errorf("読める人には被引用が見えるはず: %v", refs)
	}
	refs, _ := db.Citations(ctx, other, citingV.ID)
	if len(refs) != 1 || refs[0].Visible || refs[0].Title != "" || refs[0].PublicID != "" {
		t.Errorf("引用から漏れた: %+v", refs)
	}
	if ok, _ := db.CanEdit(ctx, reader, secret); ok {
		t.Error("閲覧だけの人が編集できる")
	}
	if ok, _ := db.CanEdit(ctx, author, secret); !ok {
		t.Error("著者が編集できない")
	}
}

func TestDraftAccess(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, author, reader, other, admin := e.user("owner", "member"), e.user("author", "member"), e.user("reader", "member"), e.user("other", "member"), e.user("boss", "admin")
	id, _ := e.lib.NewDraft(ctx, owner)
	d, _ := e.lib.DB.Draft(ctx, owner, id)
	in := input("書きかけ", store.Author{Name: "著者", UserID: author.ID})
	in.AccessIDs = []int64{reader.ID}
	if err := e.lib.Save(ctx, owner, id, d.Version.Rev, in); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		u          *store.User
		read, edit bool
	}{{owner, true, true}, {author, true, true}, {reader, true, false}, {other, false, false}, {admin, false, false}} {
		d, err := e.lib.DB.Draft(ctx, c.u, id)
		if (err == nil) != c.read || (err == nil && d.CanEdit != c.edit) {
			t.Errorf("%s: read=%v %v", c.u.Username, err == nil, err)
		}
		list, _ := e.lib.DB.Drafts(ctx, c.u)
		if (len(list) == 1) != c.read {
			t.Errorf("%s の下書き一覧: %d件", c.u.Username, len(list))
		}
		if !c.edit {
			if err := e.lib.Save(ctx, c.u, id, 2, input("乗っ取り")); err == nil {
				t.Errorf("%s が保存できた", c.u.Username)
			}
			if _, err := e.lib.Publish(ctx, c.u, id, 2, ""); err == nil {
				t.Errorf("%s が公開できた", c.u.Username)
			}
			if err := e.lib.Discard(ctx, c.u, id, ""); err == nil {
				t.Errorf("%s が削除できた", c.u.Username)
			}
		}
	}
	if items, total, _ := e.lib.DB.List(ctx, admin, store.Filter{Limit: 10}); total != 0 {
		t.Errorf("下書きが一覧に出た: %v", items)
	}
}

func TestWithdrawKeepsRecordAndBlocksRevision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, other, admin := e.user("owner", "member"), e.user("other", "member"), e.user("boss", "admin")
	p, _ := e.publish(owner, input("誤りのある報告"))
	if err := e.lib.Withdraw(ctx, other, p.ID, "いたずら", ""); !errors.Is(err, library.ErrForbidden) {
		t.Errorf("他人が取り下げできた: %v", err)
	}
	if err := e.lib.Withdraw(ctx, owner, p.ID, "測定に誤りがあった", ""); err != nil {
		t.Fatal(err)
	}
	got, err := e.lib.DB.Paper(ctx, other, p.PublicID)
	if err != nil || !got.Withdrawn() || got.WithdrawnReason != "測定に誤りがあった" {
		t.Errorf("取り下げ後の記録: %+v %v", got, err)
	}
	if _, err := e.lib.Revise(ctx, owner, p.ID); !errors.Is(err, library.ErrWithdrawn) {
		t.Errorf("取り下げ中に改訂できた: %v", err)
	}
	if err := e.lib.Reinstate(ctx, owner, p.ID, ""); !errors.Is(err, library.ErrForbidden) {
		t.Errorf("管理者以外が公開へ戻せた: %v", err)
	}
	if err := e.lib.Reinstate(ctx, admin, p.ID, ""); err != nil {
		t.Error(err)
	}
	if next, _ := e.publish(owner, input("次")); next.PublicID != "2026.00002" {
		t.Errorf("取り下げた番号を再利用した: %s", next.PublicID)
	}
}

func TestRestartKeepsData(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	e.publish(u, input("再起動の前"))
	e.close()
	e.open()
	if p, _ := e.publish(u, input("再起動の後")); p.PublicID != "2026.00002" {
		t.Errorf("再起動後の番号: %s", p.PublicID)
	}
	if _, total, _ := e.lib.DB.List(ctx, u, store.Filter{Limit: 5}); total != 2 {
		t.Errorf("%d件", total)
	}
}

func TestBackupRestore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	p, _ := e.publish(u, input("控えを取る文書"))
	e.revise(u, p, input("控えを取る文書（改訂）"))
	draft, _ := e.lib.NewDraft(ctx, u)
	up, err := e.lib.Files.Receive(bytes.NewReader(devdata.PDF("下書き", "", 0)), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.lib.AttachUpload(ctx, u, draft, up, "下書き.pdf"); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	r, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 2, false)
	if err != nil || r.Copied != 3 || r.Files != 5 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, filepath.Join(e.dir, "backup"), 2, false); err == nil {
		t.Error("データディレクトリの中へのバックアップを許した")
	}
	e.publish(u, input("控えの後の文書"))

	to := filepath.Join(t.TempDir(), "restored")
	if r, err := archive.Restore(ctx, dest, "", to); err != nil || len(r.Bad) != 0 {
		t.Fatal(r, err)
	}
	if _, err := archive.Restore(ctx, dest, "", to); err == nil {
		t.Error("空でない場所への復元を許した")
	}
	back := &env{T: t, dir: to, now: e.now}
	back.open()
	defer back.close()
	if p := back.problems(); len(p) > 0 {
		t.Error(p)
	}
	if _, total, _ := back.lib.DB.List(ctx, u, store.Filter{Limit: 5}); total != 1 {
		t.Errorf("復元後 %d件", total)
	}

}

func TestDamagedBackupCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	e.publish(u, input("壊れる写し"))
	e.publish(u, input("無事な写し"))
	dest := t.TempDir()
	if _, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 5, false); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dest, "files/documents/2026/00001/v1/2026.00001v1.pdf")
	b, _ := os.ReadFile(victim)
	b[len(b)/2] ^= 1
	os.WriteFile(victim, b, 0o640)

	// 1つ壊れていても、DBと残りは戻し、壊れたものを名指しする。
	to := filepath.Join(t.TempDir(), "x")
	r, err := archive.Restore(ctx, dest, "", to)
	if err != nil || len(r.Bad) != 1 || !strings.Contains(r.Bad[0], "2026.00001v1.pdf") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(to, "documents/2026/00002/v1/2026.00002v1.pdf")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(archive.DatabasePath(to)); err != nil {
		t.Error(err)
	}

	// 次の確認で見つけて写し直す。壊れた方も消さずに残す。
	res, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 5, true)
	if err != nil || len(res.SetAside) != 1 || res.Copied != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := os.Stat(res.SetAside[0]); err != nil {
		t.Error(err)
	}
	if r, err := archive.Restore(ctx, dest, "", filepath.Join(t.TempDir(), "y")); err != nil || len(r.Bad) != 0 {
		t.Errorf("写し直した後の復元: %+v %v", r, err)
	}
}

// 古い世代を戻しても、その後に発行済みのIDを再利用せず、写しに残る文書も失わない。
func TestRestoreOldGenerationKeepsLaterIDs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	e.publish(u, input("A"))
	dest := t.TempDir()
	first, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	e.publish(u, input("B"))
	second, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(t.TempDir(), "old")
	r, err := archive.Restore(ctx, dest, first.Snapshot, to)
	if err != nil || r.LastSeq[2026] != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	back := &env{T: t, dir: to, now: e.now}
	back.open()
	defer back.close()
	if p, _ := back.publish(u, input("C")); p.PublicID != "2026.00003" {
		t.Errorf("発行済みのIDを再利用した: %s", p.PublicID)
	}
	if _, err := archive.Backup(ctx, back.lib.DB, back.lib.Files, dest, 5, false); err != nil {
		t.Fatal(err)
	}
	if r, err := archive.Restore(ctx, dest, second.Snapshot, filepath.Join(t.TempDir(), "b")); err != nil || len(r.Bad) != 0 {
		t.Errorf("Bが失われた: %+v %v", r, err)
	}
}

// 採番の手当てをすり抜けて同じIDの別文書ができても、以前の写しは上書きしない。
func TestBackupNeverOverwritesDifferentDocument(t *testing.T) {
	t.Parallel()
	dest := t.TempDir()
	for _, title := range []string{"先にあった文書", "同じIDの別の文書"} {
		e := newEnv(t)
		e.publish(e.user("yamada", "member"), input(title))
		res, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 5, false)
		if err != nil {
			t.Fatal(err)
		}
		if title == "同じIDの別の文書" && len(res.SetAside) != 2 { // PDFと書誌情報
			t.Errorf("以前の写しを残していない: %+v", res)
		}
	}
}

// 失敗した公開の後始末が、並行して成功した公開のファイルを消さない。
func TestConcurrentPublishOfSameDraft(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	for i := range 30 {
		id, err := e.lib.NewDraft(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		up, err := e.lib.Files.Receive(bytes.NewReader(devdata.PDF("x", "", 0)), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := e.lib.DB.Draft(ctx, u, id)
		if err := errors.Join(e.lib.Save(ctx, u, id, d.Version.Rev, input(fmt.Sprint("二度押し", i))), e.lib.AttachUpload(ctx, u, id, up, "x.pdf")); err != nil {
			t.Fatal(err)
		}
		d, _ = e.lib.DB.Draft(ctx, u, id)
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, err := e.lib.Publish(ctx, u, id, d.Version.Rev, ""); err == nil {
					ok.Add(1)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Fatalf("%d回公開された", ok.Load())
		}
	}
	if p := e.problems(); len(p) > 0 {
		t.Error(p)
	}
}

func TestBackupPrunesOnlyDatabases(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	e.publish(u, input("残る文書"))
	dest := t.TempDir()
	for range 3 {
		if _, err := archive.Backup(ctx, e.lib.DB, e.lib.Files, dest, 2, false); err != nil {
			t.Fatal(err)
		}
	}
	names, _ := archive.Snapshots(dest)
	if len(names) != 2 {
		t.Errorf("世代: %v", names)
	}
	if _, err := os.Stat(filepath.Join(dest, "files/documents/2026/00001/v1/2026.00001v1.pdf")); err != nil {
		t.Error(err)
	}
}

func TestVerifyFindsDamage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	e.publish(u, input("1"))
	e.publish(u, input("2"))
	if p := e.problems(); len(p) != 0 {
		t.Fatal(p)
	}
	one := filepath.Join(e.dir, "documents/2026/00001/v1/2026.00001v1.pdf")
	b, _ := os.ReadFile(one)
	b[20] ^= 1
	os.WriteFile(one, b, 0o640)
	os.Remove(filepath.Join(e.dir, "documents/2026/00002/v1/2026.00002v1.pdf"))
	os.WriteFile(filepath.Join(e.dir, "drafts/stray.pdf"), []byte("x"), 0o640)
	got := strings.Join(e.problems(), "\n")
	for _, want := range []string{"SHA-256が違う: 2026.00001v1", "ファイルがない: 2026.00002v1", "DBに記録がないファイル: drafts/stray.pdf"} {
		if !strings.Contains(got, want) {
			t.Errorf("検出できていない: %s\n%s", want, got)
		}
	}
}

func TestExportAndSidecar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("yamada", "member")
	first, _ := e.publish(u, input("引用される文書"))
	in := input("引用する文書")
	in.Citations = []store.Link{{PaperID: first.ID, Version: 1}}
	e.publish(u, in)
	var buf bytes.Buffer
	if n, err := e.lib.Export(ctx, &buf); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var rec library.Record
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.ID != "2026.00002v1" || rec.Citations[0] != "2026.00001v1" || rec.File.SHA256 == "" || rec.Status != "preprint" {
		t.Errorf("%+v", rec)
	}
	b, err := os.ReadFile(filepath.Join(e.dir, "documents/2026/00002/v1/2026.00002v1.json"))
	if err != nil || json.Unmarshal(b, &rec) != nil || rec.Title != "引用する文書" {
		t.Errorf("控え: %v %+v", err, rec)
	}
}
