package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddd3h/irta/internal/archive"
	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/config"
	"github.com/ddd3h/irta/internal/devdata"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/oidctest"
	"github.com/ddd3h/irta/internal/store"
)

const testPassword = "test-password-123"

var testHash string

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	auth.Cost = 4
	testHash, _ = auth.HashPassword(context.Background(), testPassword)
	os.Exit(m.Run())
}

type site struct {
	*testing.T
	cfg *config.Config
	lib *library.Library
	srv *Server
	ts  *httptest.Server
	dir string
}

func newSite(t *testing.T, tweak ...func(*config.Config)) *site {
	t.Helper()
	cfg := config.Default()
	cfg.Storage.DataDir, cfg.Storage.MaxUploadMB, cfg.Storage.MinFreeMB = t.TempDir(), 2, 0
	cfg.Site.Organization = "Example Inc."
	s := &site{T: t, cfg: &cfg, dir: cfg.Storage.DataDir}
	mux := http.NewServeMux()
	s.ts = httptest.NewServer(mux)
	cfg.Site.BaseURL = s.ts.URL
	for _, f := range tweak {
		f(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	fs, err := files.Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), archive.DatabasePath(s.dir))
	if err != nil {
		t.Fatal(err)
	}
	s.lib = library.New(db, fs, cfg.Site.Location)
	if s.srv, err = New(&cfg, s.lib, "test"); err != nil {
		t.Fatal(err)
	}
	h, err := s.srv.Handler()
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/", h)
	t.Cleanup(func() { s.ts.Close(); db.Close(); fs.Close() })
	return s
}

func (s *site) user(name, role string) *store.User {
	s.Helper()
	u := &store.User{Username: name, DisplayName: name + "さん", Role: role, State: "active", PasswordHash: testHash}
	if err := s.lib.DB.Write(context.Background(), func(tx *sql.Tx) error { return store.CreateUser(context.Background(), tx, u) }); err != nil {
		s.Fatal(err)
	}
	return u
}

func (s *site) modify(u *store.User, f func(*store.User)) {
	s.Helper()
	if err := s.lib.DB.Write(s.Context(), func(tx *sql.Tx) error {
		return store.ModifyUser(s.Context(), tx, u.ID, func(x *store.User) error { f(x); return nil })
	}); err != nil {
		s.Fatal(err)
	}
}

// client はブラウザ1つ分。転送は自動で追わない。
type client struct {
	s  *site
	c  *http.Client
	ip string // リバースプロキシが伝える接続元。空なら付けない
}

func (s *site) browser() *client {
	jar, _ := cookiejar.New(nil)
	return &client{s: s, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// login はログイン済みのブラウザを返す。bcryptの計算を省くため、セッションを直接作る。
// ログイン画面そのものは TestLoginLimitsAndSessions で確かめる。
func (s *site) login(name string) *client {
	s.Helper()
	u, err := s.lib.DB.UserByName(s.Context(), name)
	if err != nil {
		s.Fatal(err)
	}
	token := auth.NewToken()
	if err := s.lib.DB.CreateSession(s.Context(), store.Session{TokenHash: auth.HashToken(token), UserID: u.ID, CreatedAt: time.Now()},
		s.srv.sessionIdle(), s.srv.sessionMax()); err != nil {
		s.Fatal(err)
	}
	c := s.browser()
	c.c.Jar.SetCookies(mustURL(s.ts.URL), []*http.Cookie{{Name: "irta", Value: token, Path: "/"}})
	return c
}

type reply struct {
	status int
	body   string
	h      http.Header
}

func (c *client) do(req *http.Request) reply {
	c.s.Helper()
	if c.ip != "" {
		req.Header.Set("X-Real-IP", c.ip)
	}
	res, err := c.c.Do(req)
	if err != nil {
		c.s.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		c.s.Fatal(err)
	}
	return reply{res.StatusCode, string(b), res.Header}
}

func (c *client) get(path string, headers ...string) reply {
	c.s.Helper()
	req, _ := http.NewRequest("GET", c.s.ts.URL+path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return c.do(req)
}

func (c *client) post(path string, v url.Values) reply {
	c.s.Helper()
	req, _ := http.NewRequest("POST", c.s.ts.URL+path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return c.do(req)
}

func (c *client) upload(path string, v url.Values, pdf []byte) reply {
	c.s.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for k, l := range v {
		for _, x := range l {
			w.WriteField(k, x)
		}
	}
	if pdf != nil {
		f, _ := w.CreateFormFile("pdf", "../../論文.pdf")
		f.Write(pdf)
	}
	w.Close()
	req, _ := http.NewRequest("POST", c.s.ts.URL+path, &b)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return c.do(req)
}

func form(title string, extra ...string) url.Values {
	v := url.Values{"title": {title}, "author_name": {"山田 太郎", "鈴木 花子"}, "author_affiliation": {"基盤", "研究"}, "author_username": {"", ""},
		"category": {"2"}, "lang": {"ja"}, "visibility": {"internal"}, "rev": {"0"}}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return v
}

var revPattern = regexp.MustCompile(`name="rev" value="(\d+)"`)

// submit は画面の操作どおりに、投稿・確認・公開を行い、文書のパスを返す。
func (c *client) submit(v url.Values, pdf []byte) string {
	c.s.Helper()
	r := c.upload("/submit", v, pdf)
	if r.status != http.StatusSeeOther {
		c.s.Fatalf("投稿: %d %s", r.status, excerptErrors(r.body))
	}
	return c.publish(r.h.Get("Location"))
}

func (c *client) publish(draft string) string {
	c.s.Helper()
	page := c.get(draft)
	m := revPattern.FindStringSubmatch(page.body)
	if m == nil {
		c.s.Fatalf("公開ボタンがない: %d %s", page.status, excerptErrors(page.body))
	}
	r := c.post(draft+"/publish", url.Values{"rev": {m[1]}})
	if r.status != http.StatusSeeOther {
		c.s.Fatalf("公開: %d %s", r.status, excerptErrors(r.body))
	}
	path, _, _ := strings.Cut(r.h.Get("Location"), "?")
	return path
}

func excerptErrors(body string) string {
	_, rest, _ := strings.Cut(body, "<main")
	if len(rest) > 1500 {
		rest = rest[:1500]
	}
	return rest
}

func want(t *testing.T, what string, r reply, status int, contains ...string) {
	t.Helper()
	if r.status != status {
		t.Errorf("%s: HTTP %d (want %d) %s", what, r.status, status, excerptErrors(r.body))
	}
	for _, c := range contains {
		if !strings.Contains(r.body, c) {
			t.Errorf("%s: %q がない", what, c)
		}
	}
}

func TestSubmitReviseAndDownload(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	pdf := devdata.PDF("本文", "", 300<<10)
	path := c.submit(form("分散キャッシュの検証", "abstract", "概要の文章", "tags", "キャッシュ、性能, キャッシュ"), pdf)
	if !strings.HasSuffix(path, ".00001v1") {
		t.Fatal(path)
	}
	base := strings.TrimSuffix(path, "v1")
	id := strings.TrimPrefix(base, "/abs/")
	want(t, "詳細", c.get(path), 200, "分散キャッシュの検証", "山田 太郎", "鈴木 花子", "概要の文章", "@techreport{irta:"+id+"v1")

	r := c.get("/pdf/" + id)
	if r.status != 200 || r.body != string(pdf) || r.h.Get("Content-Type") != "application/pdf" || !strings.Contains(r.h.Get("Content-Disposition"), id+"v1.pdf") {
		t.Errorf("PDF: %d %v", r.status, r.h)
	}
	if r := c.get("/pdf/"+id, "Range", "bytes=0-4"); r.status != 206 || r.body != "%PDF-" {
		t.Errorf("範囲指定: %d %q", r.status, r.body)
	}
	if r := c.get("/pdf/"+id, "If-None-Match", r.h.Get("ETag")); r.status != 304 {
		t.Errorf("ETag: %d", r.status)
	}

	// PDFを変えない改訂
	r = c.post(base+"/revise", nil)
	edit := r.h.Get("Location")
	page := c.get(edit)
	want(t, "改訂の編集", page, 200, "改訂コメント", "分散キャッシュの検証")
	v := form("分散キャッシュの検証（改）", "revision_note", "題名を直した", "rev", revPattern.FindStringSubmatch(page.body)[1])
	if r := c.upload(edit, v, nil); r.status != 303 {
		t.Fatalf("改訂の保存: %d %s", r.status, excerptErrors(r.body))
	}
	draft := strings.TrimSuffix(edit, "/edit")
	want(t, "PDFなしの確認画面", c.get(draft), 200, "公開するには、次の項目が必要です")
	c.post(draft+"/carry-over", nil)
	if got := c.publish(draft); got != base+"v2" {
		t.Errorf("改訂後: %s", got)
	}
	want(t, "最新版", c.get(base), 200, "分散キャッシュの検証（改）", "題名を直した")
	want(t, "過去の版", c.get(base+"v1"), 200, "これは過去の版です", "分散キャッシュの検証")
	if r := c.get("/pdf/" + id + "v2"); r.body != string(pdf) {
		t.Error("引き継いだPDFが違う")
	}
	want(t, "ない版", c.get(base+"v3"), 404)
	want(t, "一覧", c.get("/"), 200, "最近の改訂")
}

func TestEverythingNeedsLogin(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	path := s.login("yamada").submit(form("社外秘の題名"), devdata.PDF("x", "", 0))
	id := strings.TrimPrefix(path, "/abs/")
	anon := s.browser()
	for _, p := range []string{"/", "/search?q=x", "/list/new", "/browse/authors", path, "/pdf/" + id, "/pdf/" + id + "?download=1", "/bibtex/" + id,
		"/drafts", "/drafts/1", "/drafts/1/pdf", "/submit", "/account", "/admin", "/admin/users", "/ui/author-row", "/nothing", "/abs/2099.00001"} {
		r := anon.get(p)
		if r.status != 303 || !strings.HasPrefix(r.h.Get("Location"), "/login") || strings.Contains(r.body, "社外秘") {
			t.Errorf("%s: %d %s", p, r.status, r.h.Get("Location"))
		}
	}
	for _, p := range []string{"/submit", path + "/withdraw", "/drafts/1/publish", "/admin/users"} {
		if r := anon.post(p, nil); r.status != 303 {
			t.Errorf("POST %s: %d", p, r.status)
		}
	}
	want(t, "ログイン画面", anon.get("/login"), 200)
	if r := anon.get("/healthz"); r.status != 200 || r.body != "ok\n" {
		t.Errorf("healthz: %d %q", r.status, r.body)
	}
	if r := anon.get("/static/"); r.status != 404 {
		t.Errorf("静的ファイルの一覧: %d", r.status)
	}
}

func TestDraftAndRestrictedOverHTTP(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("reader", "member")
	s.user("other", "member")
	s.user("boss", "admin")
	owner, other, reader, boss := s.login("owner"), s.login("other"), s.login("reader"), s.login("boss")
	draft := owner.upload("/submit", form("書きかけの報告", "visibility", "restricted", "access", "reader"), devdata.PDF("x", "", 0)).h.Get("Location")
	for name, c := range map[string]*client{"other": other, "boss": boss} {
		want(t, name+"の下書き", c.get(draft), 404)
		want(t, name+"の下書きPDF", c.get(draft+"/pdf"), 404)
		want(t, name+"の下書き公開", c.post(draft+"/publish", url.Values{"rev": {"3"}}), 404)
	}
	want(t, "許可された人の下書き", reader.get(draft), 200, "閲覧だけできます")
	want(t, "許可された人の編集", reader.get(draft+"/edit"), 403)

	path := owner.publish(draft)
	id := strings.TrimPrefix(path, "/abs/")
	for _, p := range []string{path, "/pdf/" + id, "/bibtex/" + id, path + "/access", path + "/withdraw"} {
		want(t, "権限のない人 "+p, other.get(p), 404)
	}
	if r := other.get("/search?q=" + id); r.status != 200 || strings.Contains(r.body, "書きかけの報告") {
		t.Errorf("検索から漏れた: %d", r.status)
	}
	want(t, "許可された人", reader.get("/pdf/"+id), 200)
	want(t, "許可された人の取り下げ", reader.post(path+"/withdraw", url.Values{"reason": {"x"}}), 403)
	want(t, "存在しない引用と同じ文言", other.upload("/submit", form("探り", "citations", id), nil), 422, "が見つかりません")
	want(t, "監査ログ", boss.get("/admin/audit?target="+id), 200, "PDFの閲覧")
}

func TestWithdrawOverHTTP(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("other", "member")
	s.user("boss", "admin")
	owner, other, boss := s.login("owner"), s.login("other"), s.login("boss")
	path := owner.submit(form("取り下げる報告"), devdata.PDF("x", "", 0))
	id := strings.TrimPrefix(path, "/abs/")
	want(t, "他人の取り下げ", other.post(path+"/withdraw", url.Values{"reason": {"x"}}), 403)
	want(t, "理由なし", owner.post(path+"/withdraw", url.Values{"reason": {"  "}}), 422, "理由を")
	want(t, "取り下げ", owner.post(path+"/withdraw", url.Values{"reason": {"測定の誤り"}}), 303)
	want(t, "詳細は残る", other.get(path), 200, "取り下げる報告", "測定の誤り", "取り下げられました")
	want(t, "PDFは止まる", other.get("/pdf/"+id), 410)
	want(t, "投稿者もPDFは止まる", owner.get("/pdf/"+id), 410)
	want(t, "管理者は確認できる", boss.get("/pdf/"+id), 200)
	want(t, "取り下げ中の改訂", owner.post(path+"/revise", nil), 409)
	want(t, "一般の人の復帰", owner.post(path+"/reinstate", nil), 404)
	want(t, "管理者の復帰", boss.post(path+"/reinstate", nil), 303)
	want(t, "復帰後のPDF", other.get("/pdf/"+id), 200)
}

func TestUploadLimits(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	leftovers := func() int {
		e, _ := os.ReadDir(filepath.Join(s.dir, "tmp"))
		return len(e)
	}
	big := devdata.PDF("大きい", "", 3<<20)
	want(t, "大きすぎるPDF", c.upload("/submit", form("大きいPDF", "abstract", "消えては困る文章"), big), 413, "2MB以内", "消えては困る文章")
	want(t, "PDFではない", c.upload("/submit", form("偽物"), []byte("<script>alert(1)</script>")), 422, "PDFファイルではない")
	// multipart全体の上限も超える大きさ
	r := c.upload("/submit", form("巨大"), bytes.Repeat([]byte("%PDF-"), 4<<20))
	want(t, "巨大な要求", r, 413)

	real := s.lib.Files.Free
	s.lib.Files.Free = func() (uint64, error) { return 1 << 20, nil }
	want(t, "空き容量不足", c.upload("/submit", form("容量不足", "abstract", "残る文章"), devdata.PDF("x", "", 0)), 507, "空き容量", "残る文章")
	s.lib.Files.Free = real

	if n := leftovers(); n != 0 {
		t.Errorf("一時ファイルが%d個残った", n)
	}

	// 途中で切断された送信
	req, _ := http.NewRequest("POST", s.ts.URL+"/submit", io.MultiReader(strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"pdf\"; filename=\"a.pdf\"\r\n\r\n%PDF-1.7\n"), brokenReader{}))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.ContentLength = 1 << 20
	if res, err := c.c.Do(req); err == nil {
		res.Body.Close()
	}
	time.Sleep(100 * time.Millisecond)
	if n := leftovers(); n != 0 {
		t.Errorf("切断後に一時ファイルが%d個残った", n)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, fmt.Errorf("切断") }

func TestUploadSlots(t *testing.T) {
	t.Parallel()
	s := newSite(t, func(c *config.Config) { c.Storage.MaxConcurrentUploads = 1 })
	s.user("yamada", "member")
	c := s.login("yamada")
	s.srv.uploads <- struct{}{} // 枠を埋めておく
	done := make(chan reply, 1)
	go func() { done <- c.upload("/submit", form("順番待ち"), devdata.PDF("x", "", 0)) }()
	select {
	case r := <-done:
		t.Fatalf("待たずに処理した: %d", r.status)
	case <-time.After(200 * time.Millisecond):
	}
	<-s.srv.uploads
	if r := <-done; r.status != 303 {
		t.Errorf("枠が空いた後: %d", r.status)
	}
}

func TestConcurrentSubmissionsOverHTTP(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			p := c.submit(form(fmt.Sprint("同時", i)), devdata.PDF("x", "", 100<<10))
			mu.Lock()
			seen[p] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(seen) != 12 {
		t.Errorf("IDが重複した: %v", seen)
	}
}

func TestCrossSiteAndEscaping(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	send := func(k, v string) int {
		req, _ := http.NewRequest("POST", s.ts.URL+"/logout", nil)
		if k != "" {
			req.Header.Set(k, v)
		}
		return c.do(req).status
	}
	if got := send("Sec-Fetch-Site", "cross-site"); got != 403 {
		t.Errorf("別サイトからのPOST: %d", got)
	}
	if got := send("Origin", "https://evil.example"); got != 403 {
		t.Errorf("別オリジンからのPOST: %d", got)
	}
	if got := send("", ""); got != 403 {
		t.Errorf("送信元不明のPOST: %d", got)
	}
	if got := c.get("/").status; got != 200 {
		t.Errorf("ログアウトさせられた: %d", got)
	}

	const xss = `<script>alert(1)</script>"'><img src=x onerror=alert(1)>`
	v := form(xss, "abstract", xss, "tags", `"><script>alert(2)</script>`, "title_en", xss, "references", "javascript:alert(1) "+xss+" https://example.com/a?b=1&c=2。")
	v["author_name"] = []string{xss}
	v["author_affiliation"] = []string{xss}
	path := c.submit(v, devdata.PDF("x", "", 0))
	for _, p := range []string{path, "/", "/search?q=" + url.QueryEscape(xss), "/browse/authors", "/browse/tags"} {
		r := c.get(p)
		if strings.Contains(r.body, "<script>alert") || strings.Contains(r.body, "<img src=x") || strings.Contains(r.body, `href="javascript:`) {
			t.Errorf("%s: エスケープされていない", p)
		}
		if csp := r.h.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: CSP %q", p, csp)
		}
	}
	want(t, "参考文献のリンク", c.get(path), 200, `href="https://example.com/a?b=1&amp;c=2"`)
	want(t, "危険なリポジトリURL", c.upload("/submit", form("x", "repos", "javascript:alert(1)\nhttps://user:token@example.com/x"), nil), 422, "リポジトリのURL")
}

func TestPathTricks(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	for _, p := range []string{"/pdf/..%2f..%2fdatabase%2fpapers.db", "/pdf/2026.00001v1%2f..%2f..", "/pdf/%2e%2e", "/static/..%2fserver.go", "/static/%2e%2e/templates/_layout.html", "/pdf/2026.00001%00"} {
		if r := c.get(p); r.status == 200 {
			t.Errorf("%s: 200 %.60s", p, r.body)
		}
	}
}

func TestSafeNext(t *testing.T) {
	t.Parallel()
	for in, out := range map[string]string{
		"/abs/2026.00001": "/abs/2026.00001", "/search?q=%E6%A4%9C": "/search?q=%E6%A4%9C", "": "/", "https://evil.example": "/", "//evil.example": "/",
		`/\evil.example`: "/", "/\tevil": "/", "javascript:alert(1)": "/", "/login?next=/": "/", "/auth/webmail": "/", "/%5cevil": "/%5cevil",
	} {
		if got := safeNext(in); got != out {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, out)
		}
	}
}

func TestLoginLimitsAndSessions(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	u := s.user("yamada", "member")
	c := s.browser()
	for i := range 5 {
		if r := c.post("/login", url.Values{"username": {"yamada"}, "password": {"wrong"}}); r.status != 401 {
			t.Fatalf("%d回目: %d", i, r.status)
		}
	}
	want(t, "6回目は正しくても待たせる", c.post("/login", url.Values{"username": {"yamada"}, "password": {testPassword}}), 429)
	s.srv.limiter = auth.NewLimiter(time.Minute)
	a, b := s.browser(), s.login("yamada")
	want(t, "ログイン", a.post("/login", url.Values{"username": {"yamada"}, "password": {testPassword}, "next": {"/drafts"}}), 303)

	for _, ck := range a.c.Jar.Cookies(mustURL(s.ts.URL)) {
		if sum := sha256.Sum256([]byte(ck.Value)); ck.Name == "irta" {
			var n int
			raw, _ := sql.Open("sqlite", archive.DatabasePath(s.dir))
			raw.QueryRow("SELECT count(*) FROM sessions WHERE token_hash = ?", hex.EncodeToString(sum[:])).Scan(&n)
			var plain int
			raw.QueryRow("SELECT count(*) FROM sessions WHERE token_hash = ?", ck.Value).Scan(&plain)
			raw.Close()
			if n != 1 || plain != 0 {
				t.Errorf("セッションの保存形式: hash=%d plain=%d", n, plain)
			}
		}
	}

	np := url.Values{"current": {testPassword}, "new": {"another-password-9"}, "confirm": {"another-password-9"}}
	want(t, "今のパスワードが違う", a.post("/account/password", url.Values{"current": {"x"}, "new": np["new"], "confirm": np["confirm"]}), 422)
	want(t, "変更", a.post("/account/password", np), 303)
	want(t, "変更した端末", a.get("/"), 200)
	want(t, "ほかの端末は切れる", b.get("/"), 303)

	s.modify(u, func(x *store.User) { x.State = "disabled" })
	want(t, "停止された利用者", a.get("/"), 303)
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }

func TestSessionExpiry(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	for name, q := range map[string]string{
		"無操作": "UPDATE sessions SET last_seen_at = ?", "最長時間": "UPDATE sessions SET created_at = ?",
	} {
		c := s.login("yamada")
		raw, _ := sql.Open("sqlite", archive.DatabasePath(s.dir))
		if _, err := raw.Exec(q, store.FormatTime(time.Now().Add(-25*time.Hour))); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		want(t, name, c.get("/"), 303)
	}
}

func TestAdmin(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	s.user("boss", "admin")
	member, boss := s.login("yamada"), s.login("boss")
	for _, p := range []string{"/admin", "/admin/users", "/admin/terms/categories", "/admin/audit"} {
		want(t, "一般の人 "+p, member.get(p), 404)
		want(t, "管理者 "+p, boss.get(p), 200)
	}
	want(t, "一般の人の利用者追加", member.post("/admin/users", url.Values{"username": {"x"}, "display_name": {"x"}}), 404)
	r := boss.post("/admin/users", url.Values{"username": {"newbie"}, "display_name": {"新人"}})
	want(t, "追加", r, 200, "仮パスワード")
	pw := regexp.MustCompile(`id="new-password">([^<]+)<`).FindStringSubmatch(r.body)[1]
	n := s.browser()
	n.post("/login", url.Values{"username": {"newbie"}, "password": {pw}})
	if r := n.get("/"); r.status != 303 || !strings.HasPrefix(r.h.Get("Location"), "/account") {
		t.Errorf("仮パスワードのまま使えた: %d %s", r.status, r.h.Get("Location"))
	}
	want(t, "変更画面", n.get("/account"), 200)
	want(t, "変更", n.post("/account/password", url.Values{"current": {pw}, "new": {"my-own-password-1"}, "confirm": {"my-own-password-1"}}), 303)
	want(t, "変更後", n.get("/"), 200)

	want(t, "自分の管理者権限は外せない", boss.post("/admin/users/2", url.Values{"role": {"member"}, "state": {"active"}}), 422)
	want(t, "カテゴリの追加", boss.post("/admin/terms/categories", url.Values{"slug": {"proposal-x"}, "name": {"新しい種別"}, "sort": {"5"}, "active": {"1"}}), 303)
	want(t, "追加した種別", member.get("/submit"), 200, "新しい種別")
	want(t, "重複した種別", boss.post("/admin/terms/categories", url.Values{"slug": {"proposal-x"}, "name": {"x"}, "active": {"1"}}), 409)

	path := member.submit(form("状態を変える文書"), devdata.PDF("x", "", 0))
	want(t, "一般の人の承認", member.post(path+"/status", url.Values{"status": {"accepted"}, "version": {"1"}}), 404)
	want(t, "管理者の承認", boss.post(path+"/status", url.Values{"status": {"accepted"}, "version": {"1"}}), 303)
	want(t, "承認後", member.get(path), 200, "承認済み")
	want(t, "知らない状態", boss.post(path+"/status", url.Values{"status": {"draft"}, "version": {"1"}}), 400)
}

func TestCitationsAndAuthors(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	s.user("suzuki", "member")
	c, other := s.login("yamada"), s.login("suzuki")
	first := c.submit(form("引用される文書"), devdata.PDF("x", "", 0))
	id := strings.TrimPrefix(first, "/abs/")
	v := form("引用する文書", "citations", "irta:"+id+"\n"+s.ts.URL+first, "related", strings.TrimSuffix(id, "v1"))
	v["author_username"] = []string{"", "suzuki"}
	second := c.submit(v, devdata.PDF("x", "", 0))
	want(t, "引用", c.get(second), 200, "引用している社内文書", id)
	want(t, "被引用と関連", c.get(first), 200, "この文書を引用している文書", "引用する文書", "関連文書")
	want(t, "共著者は改訂できる", other.post(second+"/revise", nil), 303)
	want(t, "著者でない文書は改訂できない", other.post(first+"/revise", nil), 403)
	want(t, "著者別", c.get("/list/author/"+url.PathEscape("鈴木花子")), 200, "引用する文書")
	want(t, "誤った引用", c.upload("/submit", form("x", "citations", "2026.1\n2099.00001"), nil), 422, "2026.1", "2099.00001")
	want(t, "IDで検索すると移る", c.get("/search?q="+id), 303)
	r := c.get("/bibtex/" + id)
	want(t, "BibTeX", r, 200, "author      = {{山田 太郎} and {鈴木 花子}}", "number      = {"+id+"}")
}

func webmailSite(t *testing.T, tweak ...func(*config.Config)) (*site, *oidctest.Server) {
	p := oidctest.New(t)
	return newSite(t, append(tweak, func(c *config.Config) {
		c.Auth.Webmail = config.WebmailAuth{Enabled: true, URL: p.URL, AutoApprove: true, ClientID: oidctest.ClientID, ClientSecret: oidctest.Secret}
	})...), p
}

// webmailCallback は、共有メールで本人確認を終えたブラウザが戻ってくるURLを返す。
func (c *client) webmailCallback(p *oidctest.Server, next, sub, email, sid string) string {
	c.s.Helper()
	r := c.get("/auth/webmail?next=" + url.QueryEscape(next))
	if r.status != 303 {
		c.s.Fatalf("開始: %d", r.status)
	}
	return config.WebmailCallbackPath + "?" + p.Approve(r.h.Get("Location"), oidctest.Claims{"sub": sub, "name": "山田 太郎", "email": email, "sid": sid,
		"departments": []oidctest.Claims{{"id": "d1", "name": "研究部"}}}).Encode()
}

func TestWebmailLogin(t *testing.T) {
	t.Parallel()
	s, p := webmailSite(t)
	c := s.browser()
	want(t, "ログイン画面", c.get("/login"), 200, "共有メールでログイン")
	callback := c.webmailCallback(p, "/drafts", "u1", "taro.yamada@example.com", "s1")
	want(t, "別のブラウザでは使えない", s.browser().get(callback), 401)
	if r := c.get(callback); r.status != 303 || r.h.Get("Location") != "/drafts" {
		t.Fatalf("戻り: %d %s %s", r.status, r.h.Get("Location"), excerptErrors(r.body))
	}
	want(t, "ログイン後", c.get("/account"), 200, "taro.yamada", "共有メールのアカウントで", "研究部")
	want(t, "パスワードはない", c.post("/account/password", url.Values{"current": {""}, "new": {"abcdefghijklm"}, "confirm": {"abcdefghijklm"}}), 404)
	want(t, "専用パスワードでは入れない", s.browser().post("/login", url.Values{"username": {"taro.yamada"}, "password": {""}}), 401)
	want(t, "同じ確認は2度使えない", c.get(callback), 401)

	// 同じメールの名前でも、IDが違えば別の人として扱う。
	d := s.browser()
	if r := d.get(d.webmailCallback(p, "https://evil.example/", "u2", "taro.yamada@other.example", "s2")); r.status != 303 || r.h.Get("Location") != "/" {
		t.Errorf("別の人: %d %s", r.status, r.h.Get("Location"))
	}
	want(t, "別の人の名前", d.get("/account"), 200, "taro.yamada2")

	s.cfg.Auth.Webmail.AutoApprove = false
	e := s.browser()
	want(t, "承認待ち", e.get(e.webmailCallback(p, "/", "u3", "hanako@example.com", "s3")), 403, "管理者が承認すると")
	want(t, "承認待ちでは入れない", e.get("/"), 303)
}

func TestWebmailDown(t *testing.T) {
	t.Parallel()
	s := newSite(t, func(c *config.Config) {
		c.Auth.Webmail = config.WebmailAuth{Enabled: true, URL: "http://127.0.0.1:1", ClientID: "x", ClientSecret: "x"}
	})
	want(t, "共有メールが止まっている", s.browser().get("/auth/webmail"), 503, "共有メールで本人確認ができませんでした", "irta専用のパスワードでログイン")
}

func TestWebmailLogout(t *testing.T) {
	t.Parallel()
	// 接続元を社内に限っていても、共有メールのサーバーからの通知は受ける。
	s, p := webmailSite(t, func(c *config.Config) {
		c.Server.AllowedNetworks = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}
	})
	office := func(c *client) *client { c.ip = "203.0.113.5"; return c }
	enter := func(sub, sid string) *client {
		c := office(s.browser())
		want(t, "ログイン", c.get(c.webmailCallback(p, "/", sub, sub+"@example.com", sid)), 303)
		return c
	}
	notify := func(token string) int {
		// Node.jsのfetchと同じく、OriginもSec-Fetch-Siteも付けない。
		r, err := http.PostForm(s.ts.URL+config.WebmailLogoutPath, url.Values{"logout_token": {token}})
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	phone, laptop, other := enter("u1", "s1"), enter("u1", "s2"), enter("u2", "s3")
	in := func(name string, c *client, yes bool) {
		t.Helper()
		if got := c.get("/").status == 200; got != yes {
			t.Errorf("%s: ログイン中=%v", name, got)
		}
	}
	for name, token := range map[string]string{"空": "", "別のアプリあて": p.Logout(oidctest.Claims{"sub": "u1", "aud": "x"})} {
		if got := notify(token); got != 400 {
			t.Errorf("%sの通知: %d", name, got)
		}
	}
	in("偽の通知の後", phone, true)
	if got := notify(p.Logout(oidctest.Claims{"sub": "u1", "sid": "s1"})); got != 204 {
		t.Errorf("端末1台の通知: %d", got)
	}
	in("終わらせた端末", phone, false)
	in("ほかの端末", laptop, true)
	if got := notify(p.Logout(oidctest.Claims{"sub": "u2", "sid": "s2"})); got != 204 {
		t.Errorf("人と端末が合わない通知: %d", got)
	}
	in("人と端末が合わない通知の後", laptop, true)
	if got := notify(p.Logout(oidctest.Claims{"sub": "u1"})); got != 204 {
		t.Errorf("全端末の通知: %d", got)
	}
	in("全端末の通知の後", laptop, false)
	in("別の人", other, true)
	if got := notify(p.Logout(oidctest.Claims{"sub": "nobody"})); got != 204 {
		t.Errorf("irtaを使っていない人の通知: %d", got)
	}
	want(t, "GETでは受けない", other.get(config.WebmailLogoutPath), 404)
}

func TestLogsHoldNoSecrets(t *testing.T) {
	var buf syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	c.get("/search?q=himitsu-keyword")
	c.get("/auth/webmail/callback?code=himitsu-code&state=himitsu-state&error=himitsu-error")
	time.Sleep(20 * time.Millisecond)
	if out := buf.String(); strings.Contains(out, "himitsu") || strings.Contains(out, testPassword) || !strings.Contains(out, "path=/search") {
		t.Errorf("ログ: %s", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// 送信の途中で権限を外された管理者が、残りを送っても元に戻らない。
func TestStaleRequestCannotRestoreRole(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("root", "admin")
	m := s.user("mallory", "admin")
	c := s.login("mallory")
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", s.ts.URL+"/account", pr)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	done := make(chan struct{})
	go func() { defer close(done); c.do(req) }()
	io.WriteString(pw, "display_name=mallory")
	time.Sleep(100 * time.Millisecond) // ここまでに利用者の読み込みは済んでいる
	s.modify(m, func(x *store.User) { x.Role, x.State = "member", "disabled" })
	io.WriteString(pw, "2")
	pw.Close()
	<-done
	if got, _ := s.lib.DB.UserByID(t.Context(), m.ID); got.Role != "member" || got.State != "disabled" {
		t.Errorf("権限が戻った: %s %s", got.Role, got.State)
	}
}

func TestParallelLoginGuesses(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	var tried atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if s.browser().post("/login", url.Values{"username": {"yamada"}, "password": {"wrong"}}).status == 401 {
				tried.Add(1)
			}
		})
	}
	wg.Wait()
	if tried.Load() != 5 {
		t.Errorf("%d回まで照合した", tried.Load())
	}
}

func TestStatusAppliesOnlyToTheVersionSeen(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("boss", "admin")
	owner, boss := s.login("owner"), s.login("boss")
	v1 := owner.submit(form("最初の版"), devdata.PDF("x", "", 0))
	base := strings.TrimSuffix(v1, "v1")
	edit := owner.post(base+"/revise", nil).h.Get("Location")
	draft := strings.TrimSuffix(edit, "/edit")
	rev := revPattern.FindStringSubmatch(owner.get(edit).body)[1]
	want(t, "改訂の保存", owner.upload(edit, form("次の版", "rev", rev), devdata.PDF("y", "", 0)), 303)
	owner.publish(draft)
	want(t, "古い画面からの承認", boss.post(base+"/status", url.Values{"status": {"accepted"}, "version": {"1"}}), 409)
	if body := boss.get(base).body; !strings.Contains(body, `<dt>状態</dt><dd>未査読</dd>`) {
		t.Error("読んでいない版を承認した")
	}
	want(t, "今の版の承認", boss.post(base+"/status", url.Values{"status": {"accepted"}, "version": {"2"}}), 303)
}

func TestLinksWithReservedCharacters(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	v := form("記号の入ったタグ", "tags", "C#、A/B、なに?")
	v["author_name"] = []string{"R/D 班 #1"}
	path := c.submit(v, devdata.PDF("x", "", 0))
	href := regexp.MustCompile(`href="(/list/(?:tag|author)/[^"]+)"`)
	for _, page := range []string{path, "/", "/browse/tags", "/browse/authors"} {
		found := href.FindAllStringSubmatch(c.get(page).body, -1)
		if len(found) == 0 {
			t.Errorf("%s: リンクがない", page)
		}
		for _, m := range found {
			link, _, _ := strings.Cut(html.UnescapeString(m[1]), "#")
			if r := c.get(link); r.status != 200 || !strings.Contains(r.body, "記号の入ったタグ") {
				t.Errorf("%s の %s: %d", page, m[1], r.status)
			}
		}
	}
}

func TestRetiredTermsSurviveRevision(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	path := c.submit(form("古い分類の文書", "field", "3"), devdata.PDF("x", "", 0))
	raw, _ := sql.Open("sqlite", archive.DatabasePath(s.dir))
	defer raw.Close()
	if _, err := raw.Exec("UPDATE categories SET active = 0 WHERE id = 2; UPDATE fields SET active = 0 WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if b := c.get("/submit").body; strings.Contains(b, "技術報告") || strings.Contains(b, "分散システム") {
		t.Error("使わない分類が新規投稿に出ている")
	}
	edit := c.post(path+"/revise", nil).h.Get("Location")
	page := c.get(edit)
	want(t, "改訂の画面", page, 200, "技術報告", "分散システム")
	r := c.upload(edit, form("古い分類の文書2", "field", "3", "rev", revPattern.FindStringSubmatch(page.body)[1]), nil)
	want(t, "改訂の保存", r, 303)
	want(t, "引き継いだ分類", c.get(r.h.Get("Location")), 200, "技術報告", "分散システム")
	want(t, "ほかの文書には付けられない", c.upload("/submit", form("新しい文書"), devdata.PDF("x", "", 0)), 303)
	want(t, "種別が必要", c.get("/drafts/3"), 200, "公開するには、次の項目が必要です")
}

func TestAuditCoversRangeRequests(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("reader", "member")
	s.user("boss", "admin")
	path := s.login("owner").submit(form("限定の文書", "visibility", "restricted", "access", "reader"), devdata.PDF("x", "", 0))
	id := strings.TrimPrefix(path, "/abs/")
	reader := s.login("reader")
	for range 3 {
		want(t, "範囲指定", reader.get("/pdf/"+id, "Range", "bytes=1-"), 206)
	}
	if n := strings.Count(s.login("boss").get("/admin/audit?target="+id).body, "PDFの閲覧"); n != 1 {
		t.Errorf("閲覧の記録が%d件", n)
	}
}

func TestAdminCannotGrantSelfRevisionDraft(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("reader", "member")
	s.user("boss", "admin")
	owner, boss := s.login("owner"), s.login("boss")
	path := owner.submit(form("公開した文書"), devdata.PDF("x", "", 0))
	draft := strings.TrimSuffix(owner.post(path+"/revise", nil).h.Get("Location"), "/edit")
	want(t, "閲覧者の追加", boss.post(path+"/access", url.Values{"visibility": {"internal"}, "access": {"boss reader"}}), 303)
	want(t, "管理者", boss.get(draft), 404)
	want(t, "許可された人", s.login("reader").get(draft), 200)
}

func TestDoublePublishAndOldDraftURL(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	s.user("other", "member")
	c := s.login("yamada")
	draft := c.upload("/submit", form("二度押しする文書", "visibility", "restricted"), devdata.PDF("x", "", 0)).h.Get("Location")
	path := c.publish(draft)
	if r := c.post(draft+"/publish", url.Values{"rev": {"3"}}); r.status != 303 || r.h.Get("Location") != path {
		t.Errorf("二度目: %d %s", r.status, r.h.Get("Location"))
	}
	if r := c.get(draft); r.status != 303 || r.h.Get("Location") != path {
		t.Errorf("古い下書きのURL: %d %s", r.status, r.h.Get("Location"))
	}
	want(t, "権限のない人", s.login("other").get(draft), 404)
}

func TestDisabledColleagueDoesNotBlockEditing(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	gone, author := s.user("gone", "member"), s.user("author", "member")
	c := s.login("owner")
	v := form("退職者のいる文書", "access", "gone")
	v["author_username"] = []string{"", "author"}
	path := c.submit(v, devdata.PDF("x", "", 0))
	s.modify(gone, func(x *store.User) { x.State = "disabled" })
	s.modify(author, func(x *store.User) { x.State = "disabled" })
	want(t, "限定公開への変更", c.post(path+"/access", url.Values{"visibility": {"restricted"}, "access": {"gone"}}), 303)
	edit := c.post(path+"/revise", nil).h.Get("Location")
	v.Set("rev", revPattern.FindStringSubmatch(c.get(edit).body)[1])
	want(t, "改訂の保存", c.upload(edit, v, nil), 303)
	want(t, "新しく加えることはできない", c.upload("/submit", form("x", "access", "gone"), nil), 422, "gone")
}

func TestDeleteUser(t *testing.T) {
	t.Parallel()
	s, p := webmailSite(t)
	s.cfg.Auth.Webmail.AutoApprove = false
	s.user("root", "admin")
	gone, _ := s.user("gone", "admin"), s.user("author", "member")
	boss, c, author := s.login("root"), s.login("gone"), s.login("author")
	pdf := devdata.PDF("x", "", 0)
	page := fmt.Sprintf("/admin/users/%d/delete", gone.ID)

	alone := c.submit(form("1人で書いた文書"), pdf)
	shared := form("2人で書いた文書")
	shared["author_username"] = []string{"gone", "author"}
	joint := c.submit(shared, pdf)
	secret := author.submit(form("限定の文書", "visibility", "restricted", "access", "gone"), pdf)
	want(t, "限定の文書を読める", c.get(secret), 200)
	own := c.upload("/submit", form("自分だけの下書き"), pdf).h.Get("Location")
	shared.Set("title", "2人の下書き")
	together := c.upload("/submit", shared, pdf).h.Get("Location")
	want(t, "改訂の下書き", c.post(alone+"/revise", nil), 303)
	draftFiles := func() (n int) {
		s.lib.Files.Walk(func(name string) error {
			if strings.HasPrefix(name, "drafts/") {
				n++
			}
			return nil
		})
		return n
	}
	if n := draftFiles(); n != 2 {
		t.Fatalf("下書きのPDFが%d件", n)
	}

	want(t, "一般の人の削除", author.post(page, nil), 404)
	want(t, "自分の削除", c.post(page, nil), 400, "自分自身は削除できません")
	want(t, "確認の画面", boss.get(page), 200, "下書き（2件）", "公開済みの文書（2件）", fmt.Sprintf("gone#%d", gone.ID))
	want(t, "一覧", boss.get("/admin/users"), 200, page)
	want(t, "削除", boss.post(page, nil), 303)
	want(t, "2度目の削除", boss.post(page, nil), 404)
	want(t, "削除した人を有効に戻す", boss.post(strings.TrimSuffix(page, "/delete"), url.Values{"role": {"admin"}, "state": {"active"}}), 404)

	want(t, "開いていた画面", c.get("/"), 303)
	want(t, "ログイン", s.browser().post("/login", url.Values{"username": {"gone"}, "password": {testPassword}}), 401)
	want(t, "番号の付いた名前でのログイン", s.browser().post("/login", url.Values{"username": {fmt.Sprintf("gone#%d", gone.ID)}, "password": {testPassword}}), 401)
	if r := boss.get("/admin/users"); strings.Contains(r.body, "gone") {
		t.Error("一覧に残っている")
	}
	want(t, "監査ログ", boss.get("/admin/audit?target=gone"), 200, "利用者の削除")
	want(t, "公開済みの文書", author.get(alone), 200, "1人で書いた文書", "goneさん")
	want(t, "PDF", author.get(strings.Replace(alone, "/abs/", "/pdf/", 1)), 200)

	want(t, "自分だけの下書き", boss.get(own), 404)
	want(t, "共著者の下書き", author.get(together), 200, "2人の下書き")
	if n := draftFiles(); n != 1 {
		t.Errorf("下書きのPDFが%d件残った", n)
	}
	edit := author.get(together + "/edit")
	if strings.Contains(edit.body, "gone") {
		t.Error("下書きの著者欄に、削除した人のユーザー名が残った")
	}
	shared["author_username"] = []string{"", "author"}
	shared.Set("rev", revPattern.FindStringSubmatch(edit.body)[1])
	want(t, "共著者の下書きの保存", author.upload(together+"/edit", shared, nil), 303)
	want(t, "共著者の下書きの公開", author.get(author.publish(together)), 200, "2人の下書き")
	want(t, "共著者による改訂", author.post(joint+"/revise", nil), 303)
	want(t, "管理者による改訂", boss.post(alone+"/revise", nil), 303)
	if r := author.get(secret + "/access"); r.status != 200 || strings.Contains(r.body, "gone") {
		t.Errorf("読める人の一覧: %d", r.status)
	}

	want(t, "同じユーザー名の追加", boss.post("/admin/users", url.Values{"username": {"gone"}, "display_name": {"別の人"}}), 200, "仮パスワード")
	reused, err := s.lib.DB.UserByName(t.Context(), "gone")
	if err != nil {
		t.Fatal(err)
	}
	s.modify(reused, func(x *store.User) { x.MustChange = false })
	want(t, "前の人の文書は引き継がない", s.login("gone").post(alone+"/revise", nil), 403)
	want(t, "前の人の限定の文書も読めない", s.login("gone").get(secret), 404)

	// 共有メールの人は、削除した後にログインすると新しい利用者になる。
	taro := func() *store.User {
		b := s.browser()
		b.get(b.webmailCallback(p, "/", "u1", "taro@example.com", "s1"))
		u, err := s.lib.DB.UserByExternalID(t.Context(), "webmail:u1")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	first := taro()
	want(t, "共有メールの人の確認の画面", boss.get(fmt.Sprintf("/admin/users/%d/delete", first.ID)), 200, "承認待ちになります")
	want(t, "共有メールの人の削除", boss.post(fmt.Sprintf("/admin/users/%d/delete", first.ID), nil), 303)
	if again := taro(); again.ID == first.ID || again.Username != "taro" || again.State != "pending" {
		t.Errorf("入り直した人: %+v", again)
	}

	// 最後の管理者は、どの経路でも削除できない。
	root, err := s.lib.DB.UserByName(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.lib.DeleteUser(t.Context(), root, root.ID, ""); err == nil {
		t.Error("最後の管理者を削除した")
	}
	want(t, "断られた後も使える", boss.get("/admin/users"), 200)
}

func TestHiddenCitationCountIsForEditorsOnly(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("owner", "member")
	s.user("coauthor", "member")
	s.user("reader", "member")
	owner := s.login("owner")
	secret := owner.submit(form("限定の文書", "visibility", "restricted"), devdata.PDF("x", "", 0))
	v := form("引用する文書", "citations", strings.TrimPrefix(secret, "/abs/"))
	v["author_username"] = []string{"", "coauthor"}
	path := owner.submit(v, devdata.PDF("x", "", 0))
	want(t, "共著者", s.login("coauthor").get(path), 200, "閲覧権限のない文書を1件引用")
	if strings.Contains(s.login("reader").get(path).body, "閲覧権限のない文書") {
		t.Error("読むだけの人に、限定公開の文書の存在を知らせた")
	}
}

func TestTextOnlySaveNeedsNoUploadSlot(t *testing.T) {
	t.Parallel()
	s := newSite(t, func(c *config.Config) { c.Storage.MaxConcurrentUploads = 1 })
	s.user("yamada", "member")
	s.srv.uploads <- struct{}{}
	start := time.Now()
	want(t, "文章だけの保存", s.login("yamada").upload("/submit", form("文章だけ"), nil), 303)
	if time.Since(start) > 3*time.Second {
		t.Error("PDFのない保存が、アップロードの枠を待った")
	}
}

func TestPaging(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.user("yamada", "member")
	c := s.login("yamada")
	for i := range 27 {
		c.submit(form(fmt.Sprintf("連番の文書%02d", i), "tags", "C#"), devdata.PDF("x", "", 0))
	}
	first := c.get("/list/tag/C%23")
	m := regexp.MustCompile(`href="([^"]+)" rel="next"`).FindStringSubmatch(first.body)
	if m == nil {
		t.Fatal("次のページへのリンクがない")
	}
	second := c.get(html.UnescapeString(m[1]))
	want(t, "2ページ目", second, 200, "連番の文書00", "連番の文書01")
	if strings.Contains(second.body, "連番の文書02") || !strings.Contains(first.body, "連番の文書26") {
		t.Error("ページの切れ目が違う")
	}
	want(t, "範囲外のページ", c.get("/list/tag/C%23?page=99999999999999999999"), 200)
}

// 許していないネットワークからは、ログイン画面にも届かない。
func TestAllowedNetworks(t *testing.T) {
	s := newSite(t, func(c *config.Config) {
		c.Server.AllowedNetworks = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}
	})
	for _, c := range []struct {
		path, realIP string
		want         int
	}{
		{"/login", "203.0.113.5", 200}, {"/login", "198.51.100.1", 403}, {"/login", "", 403},
		{"/pdf/2026.00001", "198.51.100.1", 403}, {"/static/app.css", "198.51.100.1", 403}, {"/healthz", "", 200},
	} {
		req, err := http.NewRequest("GET", s.ts.URL+c.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.realIP != "" {
			req.Header.Set("X-Real-IP", c.realIP)
		}
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s 接続元%q: %d, want %d", c.path, c.realIP, res.StatusCode, c.want)
		}
	}
}
