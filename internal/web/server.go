// Package web はHTTPの受け口。画面の描画、ログイン、権限の確認、入力の検証を行う。
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/config"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
)

//go:embed static all:templates
var assets embed.FS

type Server struct {
	cfg     *config.Config
	lib     *library.Library
	db      *store.Store
	sso     *auth.OIDC
	limiter *auth.Limiter
	views   *views
	uploads chan struct{}
	logo    []byte
	version string
	// Notified は、送れなかった通知を管理画面から送り直すときに呼ぶ。
	Notified func()
}

func New(cfg *config.Config, lib *library.Library, version string) (*Server, error) {
	s := &Server{
		cfg: cfg, lib: lib, db: lib.DB, version: version,
		limiter:  auth.NewLimiter(15 * time.Minute),
		uploads:  make(chan struct{}, cfg.Storage.MaxConcurrentUploads),
		Notified: func() {},
	}
	if cfg.Auth.Webmail.Enabled {
		w := cfg.Auth.Webmail
		s.sso = auth.NewOIDC(w.URL, w.ClientID, w.ClientSecret, cfg.Site.BaseURL+config.WebmailCallbackPath)
	}
	if f := cfg.Site.LogoFile; f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("ロゴを読めません: %w", err)
		}
		if len(b) > 512<<10 {
			return nil, errors.New("ロゴは512KB以内にしてください")
		}
		s.logo = b
	}
	v, err := newViews(cfg, version)
	if err != nil {
		return nil, err
	}
	s.views = v
	return s, nil
}

// Handler は全ルートを組み立てる。/healthz と /static 以外はすべてログインが要る。
func (s *Server) Handler() (http.Handler, error) {
	mux := http.NewServeMux()

	static, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, err
	}
	mux.Handle("GET /static/", s.staticFiles(static))
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "User-agent: *\nDisallow: /\n") })
	mux.HandleFunc("GET /logo", s.serveLogo)

	public := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := h(w, r); err != nil {
				s.fail(w, r, nil, err)
			}
		})
	}
	public("GET /login", s.loginPage)
	public("POST /login", s.login)
	public("GET /auth/webmail", s.webmailStart)
	public("GET "+config.WebmailCallbackPath, s.webmailCallback)
	public("POST "+config.WebmailLogoutPath, s.webmailLogout)

	user := func(pattern string, h userHandler) { mux.HandleFunc(pattern, s.withUser(h)) }
	user("POST /logout", s.logout)
	user("GET /account", s.accountPage)
	user("POST /account", s.saveAccount)
	user("POST /account/password", s.changePassword)
	user("POST /account/logout-others", s.logoutOthers)

	user("GET /{$}", s.home)
	user("GET /search", s.search)
	user("GET /list/{kind}", s.list)
	user("GET /list/{kind}/{key}", s.list)
	user("GET /browse/{kind}", s.browse)
	user("GET /abs/{id}", s.abs)
	user("GET /pdf/{id}", s.pdf)
	user("GET /bibtex/{id}", s.bibtex)

	user("GET /submit", s.newDraft)
	user("POST /submit", s.createDraft)
	user("GET /drafts", s.drafts)
	user("GET /drafts/{id}", s.draftPreview)
	user("GET /drafts/{id}/edit", s.editDraft)
	user("POST /drafts/{id}/edit", s.saveDraft)
	user("GET /drafts/{id}/pdf", s.draftPDF)
	user("POST /drafts/{id}/carry-over", s.carryOver)
	user("POST /drafts/{id}/publish", s.publish)
	user("POST /drafts/{id}/delete", s.deleteDraft)
	user("GET /ui/author-row", s.authorRow)

	user("POST /abs/{id}/revise", s.revise)
	user("GET /abs/{id}/withdraw", s.withdrawPage)
	user("POST /abs/{id}/withdraw", s.withdraw)
	user("GET /abs/{id}/access", s.accessPage)
	user("POST /abs/{id}/access", s.saveAccess)

	admin := func(pattern string, h userHandler) {
		user(pattern, func(w http.ResponseWriter, r *http.Request, u *store.User) error {
			if !u.IsAdmin() {
				return store.ErrNotFound // 管理画面があること自体も知らせない
			}
			return h(w, r, u)
		})
	}
	admin("POST /abs/{id}/status", s.setStatus)
	admin("POST /abs/{id}/reinstate", s.reinstate)
	admin("GET /admin", s.adminHome)
	admin("GET /admin/users", s.adminUsers)
	admin("POST /admin/users", s.adminAddUser)
	admin("POST /admin/users/{id}", s.adminSaveUser)
	admin("POST /admin/users/{id}/password", s.adminResetPassword)
	admin("GET /admin/users/{id}/delete", s.adminDeleteUserPage)
	admin("POST /admin/users/{id}/delete", s.adminDeleteUser)
	admin("GET /admin/terms/{kind}", s.adminTerms)
	admin("POST /admin/terms/{kind}", s.adminSaveTerm)
	admin("GET /admin/audit", s.adminAudit)
	admin("POST /admin/notifications/{id}/retry", s.adminRetryNotification)

	mux.HandleFunc("/", s.withUser(func(http.ResponseWriter, *http.Request, *store.User) error { return store.ErrNotFound }))

	return s.outer(http.NewCrossOriginProtection().Handler(requireBrowserOrigin(mux))), nil
}

// requireBrowserOrigin は、送信元を示すヘッダーがまったくない更新要求を拒否する。
// 標準の CrossOriginProtection は、ヘッダーがなければブラウザ以外とみなして通すため、その隙間を埋める。
// 共有メールのサーバーが送るログアウトの通知だけは、署名で送信元を確かめるので対象にしない。
func requireBrowserOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		safe := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
		if !safe && r.URL.Path != config.WebmailLogoutPath && r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Origin") == "" {
			http.Error(w, "送信元を確認できない要求は受け付けません", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom を通すことで、PDFの配信にカーネルのsendfileが使われる。
func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, r)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type ctxKey int

const userIDKey ctxKey = 0

// outer は全要求に共通の処理（安全のためのヘッダー、ログ、異常終了の受け止め）。
func (s *Server) outer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		// no-transform は、途中のCloudflareなどがHTMLを書き換えるのを断る。
		h.Set("Cache-Control", "private, no-store, no-transform")

		var uid int64
		r = r.WithContext(context.WithValue(r.Context(), userIDKey, &uid))
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				slog.Error("処理中に異常が起きました", "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
				if sw.status == 0 {
					http.Error(sw, "サーバーで問題が起きました", http.StatusInternalServerError)
				}
			}
			if r.URL.Path == "/healthz" {
				return
			}
			// 検索語や認証の値が残らないよう、パスだけを記録してクエリは記録しない。
			slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "bytes", sw.bytes,
				"ms", time.Since(start).Milliseconds(), "user", uid, "ip", s.clientIP(r))
		}()
		// 動作確認と、共有メールからのログアウトの通知は、サーバーが送るものなので接続元の制限の対象にしない。
		if r.URL.Path != "/healthz" && r.URL.Path != config.WebmailLogoutPath && !s.cfg.Server.Allows(s.clientIP(r)) {
			http.Error(sw, "このネットワークからは利用できません。社内のネットワークかVPNから接続してください。", http.StatusForbidden)
			return
		}
		next.ServeHTTP(sw, r)
	})
}

// clientIP は接続元のアドレス。同じサーバーのリバースプロキシが付けた X-Real-IP だけを信用する。
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); s.cfg.Server.TrustProxy && ip != nil && ip.IsLoopback() {
		if real := net.ParseIP(r.Header.Get("X-Real-IP")); real != nil {
			return real.String()
		}
	}
	return host
}

type userHandler func(http.ResponseWriter, *http.Request, *store.User) error

func (s *Server) sessionIdle() time.Duration {
	return time.Duration(s.cfg.Auth.SessionIdleHours) * time.Hour
}
func (s *Server) sessionMax() time.Duration {
	return time.Duration(s.cfg.Auth.SessionMaxHours) * time.Hour
}

func (s *Server) cookieName() string {
	if s.cfg.SecureCookies() {
		return "__Host-irta" // この名前にはSecure・Path=/・ドメイン指定なしをブラウザが強制する
	}
	return "irta"
}

func (s *Server) currentUser(r *http.Request) (*store.User, string, error) {
	c, err := r.Cookie(s.cookieName())
	if err != nil || c.Value == "" {
		return nil, "", store.ErrNotFound
	}
	h := auth.HashToken(c.Value)
	u, err := s.db.SessionUser(r.Context(), h, time.Now(), s.sessionIdle(), s.sessionMax())
	return u, h, err
}

// withUser はログイン済みの利用者だけを通す。
func (s *Server) withUser(h userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, _, err := s.currentUser(r)
		if errors.Is(err, store.ErrNotFound) {
			s.askLogin(w, r)
			return
		}
		if err != nil {
			s.fail(w, r, nil, err)
			return
		}
		if p, ok := r.Context().Value(userIDKey).(*int64); ok {
			*p = u.ID
		}
		if u.MustChange && r.URL.Path != "/account" && r.URL.Path != "/account/password" && r.URL.Path != "/logout" {
			http.Redirect(w, r, "/account?done=must-change", http.StatusSeeOther)
			return
		}
		if err := h(w, r, u); err != nil {
			s.fail(w, r, u, err)
		}
	}
}

func (s *Server) askLogin(w http.ResponseWriter, r *http.Request) {
	target := "/login"
	if r.Method == http.MethodGet && r.URL.Path != "/" {
		target += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// safeNext はログイン後の戻り先を、このサイトの中のパスだけに限る。
func safeNext(raw string) string {
	if len(raw) > 2000 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n\t\x00") {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || strings.HasPrefix(u.Path, "/login") || strings.HasPrefix(u.Path, "/auth/") {
		return "/"
	}
	return u.RequestURI()
}

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string { return e.msg }

func badRequest(msg string) error { return httpError{http.StatusBadRequest, msg} }

func statusOf(err error) (int, string) {
	var he httpError
	var inc library.Incomplete
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &he):
		return he.status, he.msg
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "ページまたは文書が見つかりません。URLが正しいか、閲覧する権限があるかを確認してください。"
	case errors.Is(err, library.ErrForbidden):
		return http.StatusForbidden, "この操作をする権限がありません。"
	case errors.Is(err, store.ErrConflict):
		return http.StatusConflict, "ほかの人が先に更新しました。画面を開き直して、最新の内容を確認してください。"
	case errors.Is(err, library.ErrWithdrawn), errors.Is(err, library.ErrDraftOpen):
		return http.StatusConflict, err.Error()
	case errors.Is(err, library.ErrBadStatus):
		return http.StatusBadRequest, err.Error()
	case errors.As(err, &inc):
		return http.StatusUnprocessableEntity, err.Error()
	case errors.As(err, &mbe), errors.Is(err, files.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, "送信されたファイルが大きすぎます。"
	case errors.Is(err, files.ErrNotPDF):
		return http.StatusUnprocessableEntity, files.ErrNotPDF.Error()
	case errors.Is(err, files.ErrNoSpace):
		return http.StatusInsufficientStorage, "サーバーの空き容量が足りないため、PDFを受け取れません。管理者に連絡してください。"
	case errors.Is(err, auth.ErrBusy):
		return http.StatusServiceUnavailable, "ログインが混み合っています。少し待ってからもう一度試してください。"
	case store.IsFull(err):
		return http.StatusInsufficientStorage, "サーバーの空き容量が足りないため、保存できませんでした。管理者に連絡してください。"
	}
	return 0, ""
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, u *store.User, err error) {
	status, msg := statusOf(err)
	if status == 0 {
		if r.Context().Err() != nil {
			return // 相手が先に切断した
		}
		slog.Error("要求を処理できません", "method", r.Method, "path", r.URL.Path, "err", err)
		status, msg = http.StatusInternalServerError, "サーバーで問題が起きました。時間をおいて試し、続くようなら管理者に連絡してください。"
	}
	w.Header().Del("Content-Disposition")
	s.render(w, r, u, status, "error", http.StatusText(status), map[string]any{"Status": status, "Message": msg})
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, u *store.User, status int, view, title string, data map[string]any) {
	var buf bytes.Buffer
	if err := s.views.execute(&buf, view, page{
		Title: title, User: u, Path: r.URL.Path, Query: r.URL.Query().Get("q"), Done: doneMessages[r.URL.Query().Get("done")], Data: data,
	}); err != nil {
		slog.Error("画面を描画できません", "view", view, "err", err)
		http.Error(w, "サーバーで問題が起きました", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

// doneMessages は処理の後に出す短い知らせ。URLには符号だけを載せ、文章は載せない。
var doneMessages = map[string]string{
	"published":   "公開しました。",
	"saved":       "保存しました。",
	"withdrawn":   "取り下げました。",
	"reinstated":  "公開に戻しました。",
	"deleted":     "下書きを削除しました。",
	"user-gone":   "利用者を削除しました。",
	"password":    "パスワードを変更しました。ほかの端末はログアウトしました。",
	"others":      "ほかの端末をログアウトしました。",
	"must-change": "仮のパスワードです。続けるには、新しいパスワードを設定してください。",
	"retry":       "通知をもう一度送ります。",
}

func (s *Server) staticFiles(static fs.FS) http.Handler {
	h := http.StripPrefix("/static/", http.FileServerFS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") == s.views.assetVersion {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) serveLogo(w http.ResponseWriter, r *http.Request) {
	if s.logo == nil {
		http.NotFound(w, r)
		return
	}
	types := map[string]string{".svg": "image/svg+xml", ".png": "image/png", ".webp": "image/webp", ".jpg": "image/jpeg"}
	ct, ok := types[strings.ToLower(filepath.Ext(s.cfg.Site.LogoFile))]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(s.logo)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		slog.Error("ヘルスチェックに失敗しました", "err", err)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	io.WriteString(w, "ok\n")
}
