package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/store"
	"github.com/ddd3h/irta/internal/textnorm"
)

const ssoCookie = "irta_sso"

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) error {
	if _, _, err := s.currentUser(r); err == nil {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return nil
	}
	s.renderLogin(w, r, http.StatusOK, safeNext(r.URL.Query().Get("next")), "", "")
	return nil
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, next, username, msg string) {
	s.render(w, r, nil, status, "login", "ログイン", map[string]any{
		"Next": next, "Username": username, "Error": msg, "Local": s.cfg.Auth.LocalLogin, "Webmail": s.sso != nil,
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	if !s.cfg.Auth.LocalLogin {
		return store.ErrNotFound
	}
	ctx, ip := r.Context(), s.clientIP(r)
	name := strings.ToLower(textnorm.Line(formValue(w, r, "username")))
	next := safeNext(formValue(w, r, "next"))
	if len(name) > 64 {
		name = name[:64]
	}
	// 1人の利用者と1つの接続元の両方で数える。片方だけだと、もう片方を変えながら試せてしまう。
	// 利用者ごとの上限は接続元ごとより大きくし、1か所からの連続した失敗で本人を締め出せないようにする。
	from := auth.ClientKey(ip)
	attempt := []auth.Limit{{Key: "user-ip:" + name + "|" + from, Max: 5}, {Key: "user:" + name, Max: 100}, {Key: "ip:" + from, Max: 30}}
	if wait, ok := s.limiter.Take(attempt...); !ok {
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		s.renderLogin(w, r, http.StatusTooManyRequests, next, name, fmt.Sprintf("失敗が続いたため、ログインを一時的に止めています。%d分ほど待ってから試してください。", int(math.Ceil(wait.Minutes()))))
		return nil
	}
	u, err := s.db.UserByName(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	hash := ""
	if u != nil {
		hash = u.PasswordHash
	}
	match, err := auth.VerifyPassword(ctx, hash, formValue(w, r, "password"))
	if err != nil {
		s.limiter.Refund(attempt...)
		return err
	}
	if !match || u.State != "active" {
		var uid int64
		if u != nil {
			uid = u.ID
		}
		// 存在しない名前にはパスワードを打ち間違えて入れることがあるため、名前は記録しない。
		if err := s.db.AuditNow(ctx, uid, "login.fail", "", "", ip); err != nil {
			slog.Error("監査ログを書けません", "err", err)
		}
		s.renderLogin(w, r, http.StatusUnauthorized, next, name, "ユーザー名またはパスワードが違います。")
		return nil
	}
	s.limiter.Refund(attempt...)
	s.limiter.Reset(attempt[0].Key)
	return s.startSession(w, r, u, "password", "", next)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, method, ssoID, next string) error {
	ctx, ip := r.Context(), s.clientIP(r)
	token := auth.NewToken()
	ua := r.UserAgent()
	if len(ua) > 200 {
		ua = strings.ToValidUTF8(ua[:200], "")
	}
	if err := s.db.CreateSession(ctx, store.Session{TokenHash: auth.HashToken(token), UserID: u.ID, CreatedAt: time.Now(), IP: ip, UserAgent: ua, SSOID: ssoID},
		s.sessionIdle(), s.sessionMax()); err != nil {
		return err
	}
	if err := s.db.AuditNow(ctx, u.ID, "login", "", method, ip); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(), Value: token, Path: "/", HttpOnly: true, Secure: s.cfg.SecureCookies(),
		SameSite: http.SameSiteLaxMode, MaxAge: int(s.sessionMax().Seconds())})
	http.Redirect(w, r, next, http.StatusSeeOther)
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if _, h, err := s.currentUser(r); err == nil {
		if err := s.db.DeleteSession(r.Context(), h); err != nil {
			return err
		}
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(), Path: "/", HttpOnly: true, Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
	return nil
}

// webmailStart は共有メールへ本人確認を頼みに行く。使い捨ての値をこのブラウザのCookieに控え、戻ってきたときに突き合わせる。
func (s *Server) webmailStart(w http.ResponseWriter, r *http.Request) error {
	if s.sso == nil {
		return store.ErrNotFound
	}
	next := safeNext(r.URL.Query().Get("next"))
	to, f, err := s.sso.Begin(r.Context())
	if err != nil {
		s.webmailFailed(w, r, next, err)
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: strings.Join([]string{f.State, f.Nonce, f.Verifier, url.QueryEscape(next)}, "."), Path: "/auth/webmail",
		HttpOnly: true, Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 900})
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

func (s *Server) webmailCallback(w http.ResponseWriter, r *http.Request) error {
	if s.sso == nil {
		return store.ErrNotFound
	}
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Path: "/auth/webmail", HttpOnly: true, Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	next, f := "/", auth.Flow{}
	if c, err := r.Cookie(ssoCookie); err == nil {
		if v := strings.SplitN(c.Value, ".", 4); len(v) == 4 {
			f = auth.Flow{State: v[0], Nonce: v[1], Verifier: v[2]}
			if dec, err := url.QueryUnescape(v[3]); err == nil {
				next = safeNext(dec)
			}
		}
	}
	id, err := s.sso.Finish(r.Context(), r.URL.Query(), f)
	if err != nil {
		s.webmailFailed(w, r, next, err)
		return nil
	}
	u, err := s.webmailUser(r.Context(), id, s.clientIP(r))
	if err != nil {
		return err
	}
	switch u.State {
	case "active":
		return s.startSession(w, r, u, "webmail", id.SessionID, next)
	case "pending":
		s.renderLogin(w, r, http.StatusForbidden, next, "", "利用の申請を受け付けました。管理者が承認すると使えるようになります。")
	default:
		s.renderLogin(w, r, http.StatusForbidden, next, "", "このアカウントは停止されています。管理者に連絡してください。")
	}
	return nil
}

// webmailFailed は、やり直せば直る失敗と、管理者が直す必要のある失敗を分けて知らせる。
func (s *Server) webmailFailed(w http.ResponseWriter, r *http.Request, next string, err error) {
	slog.Warn("共有メールでのログインに失敗しました", "err", err, "ip", s.clientIP(r))
	if errors.Is(err, auth.ErrIdentity) {
		s.renderLogin(w, r, http.StatusUnauthorized, next, "", "共有メールからの本人確認を受け付けられませんでした。もう一度ログインしてください。")
		return
	}
	s.renderLogin(w, r, http.StatusServiceUnavailable, next, "", "共有メールで本人確認ができませんでした。時間をおいて試し、続くときは管理者に連絡してください。")
}

// webmailLogout は、共有メールで強制的に終わらせたログイン（アカウントのロック、パスワードの変更など）の通知を受け、
// irtaのログインも終わらせる。200番台を返さなければ、共有メールが時間をおいて送り直す。
func (s *Server) webmailLogout(w http.ResponseWriter, r *http.Request) error {
	if s.sso == nil {
		return store.ErrNotFound
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	sub, sid, err := s.sso.VerifyLogout(r.Context(), r.PostFormValue("logout_token"))
	if err != nil {
		slog.Warn("共有メールからのログアウトの通知を受け付けませんでした", "err", err, "ip", s.clientIP(r))
		status := http.StatusServiceUnavailable
		if errors.Is(err, auth.ErrIdentity) {
			status = http.StatusBadRequest
		}
		w.WriteHeader(status)
		return nil
	}
	if err := s.db.EndSSOSessions(r.Context(), webmailID(sub), sid, s.clientIP(r)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func webmailID(sub string) string { return "webmail:" + sub }

// webmailUser は共有メールの利用者に対応するirtaの利用者を返す。初めての人なら作る。
// 対応は共有メール側の変わらないIDだけで決め、名前やメールアドレスの一致では結び付けない。
func (s *Server) webmailUser(ctx context.Context, id *auth.Identity, ip string) (*store.User, error) {
	ext := webmailID(id.Subject)
	u, err := s.db.UserByExternalID(ctx, ext)
	if !errors.Is(err, store.ErrNotFound) {
		return u, err
	}
	u = &store.User{DisplayName: textnorm.Line(id.Name), Affiliation: textnorm.Line(strings.Join(id.Departments, "、")), Role: "member", State: "pending", ExternalID: ext}
	if len([]rune(u.Affiliation)) > 200 {
		u.Affiliation = "" // 所属の上限を超えるほど多いときは、本人に書いてもらう
	}
	if s.cfg.Auth.Webmail.AutoApprove {
		u.State = "active"
	}
	base := usernameFrom(id.Email)
	if u.DisplayName == "" {
		u.DisplayName = base
	}
	for i := 1; i <= 100; i++ {
		u.Username = base
		if i > 1 {
			u.Username = fmt.Sprintf("%s%d", base, i)
		}
		err = s.db.Write(ctx, func(tx *sql.Tx) error {
			if err := store.CreateUser(ctx, tx, u); err != nil {
				return err
			}
			return store.Audit(ctx, tx, u.ID, "user.create", u.Username, "共有メールから初めてログイン", ip)
		})
		if !errors.Is(err, store.ErrConflict) {
			break
		}
		// 同時に2つの画面からログインすると、もう一方が先に作っていることがある。
		if again, err := s.db.UserByExternalID(ctx, ext); err == nil {
			return again, nil
		}
	}
	return u, err
}

func usernameFrom(email string) string {
	local, _, _ := strings.Cut(strings.ToLower(email), "@")
	local = strings.Trim(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-", r) {
			return r
		}
		return '-'
	}, local), "._-")
	if len(local) > 28 {
		local = local[:28]
	}
	if !auth.ValidUsername(local) {
		return "user"
	}
	return local
}

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	s.renderAccount(w, r, u, http.StatusOK, "")
	return nil
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, u *store.User, status int, msg string) {
	s.render(w, r, u, status, "account", "アカウント", map[string]any{"Error": msg})
}

func (s *Server) saveAccount(w http.ResponseWriter, r *http.Request, u *store.User) error {
	name, aff := textnorm.Line(formValue(w, r, "display_name")), textnorm.Line(formValue(w, r, "affiliation"))
	if name == "" || len([]rune(name)) > 100 || len([]rune(aff)) > 200 {
		s.renderAccount(w, r, u, http.StatusUnprocessableEntity, "表示名（100文字以内）を入力してください。所属は200文字以内です。")
		return nil
	}
	ctx := r.Context()
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		return store.ModifyUser(ctx, tx, u.ID, func(x *store.User) error {
			x.DisplayName, x.Affiliation = name, aff
			return nil
		})
	}); err != nil {
		return err
	}
	http.Redirect(w, r, "/account?done=saved", http.StatusSeeOther)
	return nil
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u.PasswordHash == "" {
		return store.ErrNotFound // 共有メールでログインする人は、irtaにパスワードを持たない
	}
	ctx, attempt := r.Context(), auth.Limit{Key: fmt.Sprintf("change:%d", u.ID), Max: 5}
	if _, ok := s.limiter.Take(attempt); !ok {
		s.renderAccount(w, r, u, http.StatusTooManyRequests, "失敗が続いたため、しばらく変更できません。")
		return nil
	}
	match, err := auth.VerifyPassword(ctx, u.PasswordHash, formValue(w, r, "current"))
	if err != nil {
		s.limiter.Refund(attempt)
		return err
	}
	if match {
		s.limiter.Reset(attempt.Key)
	} else {
		s.renderAccount(w, r, u, http.StatusUnprocessableEntity, "現在のパスワードが違います。")
		return nil
	}
	pw := formValue(w, r, "new")
	if pw != formValue(w, r, "confirm") {
		s.renderAccount(w, r, u, http.StatusUnprocessableEntity, "確認用のパスワードが一致しません。")
		return nil
	}
	if pw == formValue(w, r, "current") {
		s.renderAccount(w, r, u, http.StatusUnprocessableEntity, "現在とは違うパスワードにしてください。")
		return nil
	}
	if err := auth.CheckPasswordRules(pw); err != nil {
		s.renderAccount(w, r, u, http.StatusUnprocessableEntity, err.Error()+"。")
		return nil
	}
	hash, err := auth.HashPassword(ctx, pw)
	if err != nil {
		return err
	}
	_, session, err := s.currentUser(r)
	if err != nil {
		return err
	}
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.ModifyUser(ctx, tx, u.ID, func(x *store.User) error {
			if x.PasswordHash != u.PasswordHash {
				return store.ErrConflict // 計算している間に、管理者が仮パスワードを発行した
			}
			x.PasswordHash, x.MustChange = hash, false
			return nil
		}); err != nil {
			return err
		}
		if err := store.DeleteUserSessions(ctx, tx, u.ID, session); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "user.password", u.Username, "", s.clientIP(r))
	}); err != nil {
		return err
	}
	http.Redirect(w, r, "/account?done=password", http.StatusSeeOther)
	return nil
}

func (s *Server) logoutOthers(w http.ResponseWriter, r *http.Request, u *store.User) error {
	_, session, err := s.currentUser(r)
	if err != nil {
		return err
	}
	if err := s.db.Write(r.Context(), func(tx *sql.Tx) error { return store.DeleteUserSessions(r.Context(), tx, u.ID, session) }); err != nil {
		return err
	}
	http.Redirect(w, r, "/account?done=others", http.StatusSeeOther)
	return nil
}
