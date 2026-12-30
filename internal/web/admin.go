package web

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/store"
	"github.com/ddd3h/irta/internal/textnorm"
)

func (s *Server) adminHome(w http.ResponseWriter, r *http.Request, u *store.User) error {
	free, err := s.lib.Files.Free()
	if err != nil {
		return err
	}
	failed, err := s.db.FailedNotifications(r.Context())
	if err != nil {
		return err
	}
	users, err := s.db.Users(r.Context(), false)
	if err != nil {
		return err
	}
	pending := 0
	for _, x := range users {
		if x.State == "pending" {
			pending++
		}
	}
	withdrawn, _, err := s.db.List(r.Context(), u, store.Filter{Status: "withdrawn", Limit: 10})
	if err != nil {
		return err
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	s.render(w, r, u, http.StatusOK, "admin", "管理", map[string]any{
		"Free": int64(free), "MinFree": int64(s.cfg.Storage.MinFreeMB) << 20, "Low": free < uint64(s.cfg.Storage.MinFreeMB+s.cfg.Storage.MaxUploadMB)<<20,
		"Failed": failed, "Users": len(users), "Pending": pending, "Withdrawn": withdrawn, "Memory": int64(m.Sys - m.HeapReleased),
		"Notify": s.cfg.Notify.Mattermost.Enabled,
	})
	return nil
}

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request, u *store.User) error {
	return s.renderUsers(w, r, u, http.StatusOK, "", "", "")
}

func (s *Server) renderUsers(w http.ResponseWriter, r *http.Request, u *store.User, status int, msg, newUser, newPassword string) error {
	users, err := s.db.Users(r.Context(), false)
	if err != nil {
		return err
	}
	s.render(w, r, u, status, "admin_users", "利用者", map[string]any{
		"Users": users, "Error": msg, "NewUser": newUser, "NewPassword": newPassword, "Local": s.cfg.Auth.LocalLogin,
	})
	return nil
}

func (s *Server) adminAddUser(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	n := &store.User{
		Username: strings.ToLower(textnorm.Line(formValue(w, r, "username"))), DisplayName: textnorm.Line(formValue(w, r, "display_name")),
		Affiliation: textnorm.Line(formValue(w, r, "affiliation")), Role: "member", State: "active", MustChange: true,
	}
	if !auth.ValidUsername(n.Username) || n.DisplayName == "" || len([]rune(n.DisplayName)) > 100 {
		return s.renderUsers(w, r, u, http.StatusUnprocessableEntity, "ユーザー名は英小文字・数字・ . _ - の32文字以内、表示名は100文字以内で入力してください。", "", "")
	}
	pw := auth.NewToken()
	var err error
	if n.PasswordHash, err = auth.HashPassword(ctx, pw); err != nil {
		return err
	}
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.CreateUser(ctx, tx, n); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "user.create", n.Username, "", s.clientIP(r))
	})
	if errors.Is(err, store.ErrConflict) {
		return s.renderUsers(w, r, u, http.StatusConflict, "そのユーザー名はすでに使われています。", "", "")
	}
	if err != nil {
		return err
	}
	return s.renderUsers(w, r, u, http.StatusOK, "", n.Username, pw)
}

func (s *Server) targetUser(r *http.Request) (*store.User, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, store.ErrNotFound
	}
	return s.db.UserByID(r.Context(), id)
}

func (s *Server) adminSaveUser(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	t, err := s.targetUser(r)
	if err != nil {
		return err
	}
	role, state := formValue(w, r, "role"), formValue(w, r, "state")
	if (role != "admin" && role != "member") || (state != "active" && state != "disabled" && state != "pending") {
		return badRequest("役割または状態の値が正しくありません。")
	}
	if t.ID == u.ID && (role != "admin" || state != "active") {
		return s.renderUsers(w, r, u, http.StatusUnprocessableEntity, "自分自身の管理者権限を外したり、自分を停止したりすることはできません。", "", "")
	}
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.ModifyUser(ctx, tx, t.ID, func(x *store.User) error {
			x.Role, x.State = role, state
			return nil
		}); err != nil {
			return err
		}
		if state != "active" {
			if err := store.DeleteUserSessions(ctx, tx, t.ID, ""); err != nil {
				return err
			}
		}
		return store.Audit(ctx, tx, u.ID, "user.update", t.Username, role+", "+state, s.clientIP(r))
	}); err != nil {
		return err
	}
	http.Redirect(w, r, "/admin/users?done=saved", http.StatusSeeOther)
	return nil
}

func (s *Server) adminResetPassword(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	t, err := s.targetUser(r)
	if err != nil {
		return err
	}
	if t.PasswordHash == "" {
		return badRequest("この利用者は共有メールでログインするため、パスワードがありません。")
	}
	pw := auth.NewToken()
	hash, err := auth.HashPassword(ctx, pw)
	if err != nil {
		return err
	}
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.ModifyUser(ctx, tx, t.ID, func(x *store.User) error {
			x.PasswordHash, x.MustChange = hash, true
			return nil
		}); err != nil {
			return err
		}
		if err := store.DeleteUserSessions(ctx, tx, t.ID, ""); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "user.reset", t.Username, "", s.clientIP(r))
	}); err != nil {
		return err
	}
	return s.renderUsers(w, r, u, http.StatusOK, "", t.Username, pw)
}

// deletableUser は削除の対象を返す。自分は削除できない。
func (s *Server) deletableUser(r *http.Request, u *store.User) (*store.User, error) {
	t, err := s.targetUser(r)
	if err == nil && t.ID == u.ID {
		err = badRequest("自分自身は削除できません。ほかの管理者に頼んでください。")
	}
	return t, err
}

func (s *Server) adminDeleteUserPage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	t, err := s.deletableUser(r, u)
	if err != nil {
		return err
	}
	papers, drafts, err := s.db.Belongings(r.Context(), t.ID)
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "admin_user_delete", "利用者の削除", map[string]any{
		"T": t, "Papers": papers, "Drafts": drafts, "AutoApprove": s.cfg.Auth.Webmail.AutoApprove,
	})
	return nil
}

func (s *Server) adminDeleteUser(w http.ResponseWriter, r *http.Request, u *store.User) error {
	t, err := s.deletableUser(r, u)
	if err != nil {
		return err
	}
	if err := s.lib.DeleteUser(r.Context(), u, t.ID, s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/admin/users?done=user-gone", http.StatusSeeOther)
	return nil
}

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

var termTitles = map[string]string{"categories": "文書カテゴリの管理", "fields": "研究分野・技術分野の管理"}

func (s *Server) adminTerms(w http.ResponseWriter, r *http.Request, u *store.User) error {
	return s.renderTerms(w, r, u, http.StatusOK, "")
}

func (s *Server) renderTerms(w http.ResponseWriter, r *http.Request, u *store.User, status int, msg string) error {
	kind := r.PathValue("kind")
	title, ok := termTitles[kind]
	if !ok {
		return store.ErrNotFound
	}
	terms, err := s.db.Taxonomy(r.Context(), u, kind, false)
	if err != nil {
		return err
	}
	s.render(w, r, u, status, "admin_terms", title, map[string]any{"Kind": kind, "Terms": terms, "Error": msg})
	return nil
}

func (s *Server) adminSaveTerm(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx, kind := r.Context(), r.PathValue("kind")
	if termTitles[kind] == "" {
		return store.ErrNotFound
	}
	t := store.Term{
		Slug: textnorm.Line(formValue(w, r, "slug")), Name: textnorm.Line(formValue(w, r, "name")),
		NameEn: textnorm.Line(formValue(w, r, "name_en")), Active: formValue(w, r, "active") != "",
	}
	t.ID, _ = strconv.ParseInt(formValue(w, r, "id"), 10, 64)
	t.Sort, _ = strconv.Atoi(formValue(w, r, "sort"))
	if t.Name == "" || len([]rune(t.Name)) > 100 || len(t.NameEn) > 200 || (t.ID == 0 && (!slugPattern.MatchString(t.Slug) || len(t.Slug) > 60)) {
		return s.renderTerms(w, r, u, http.StatusUnprocessableEntity, "名前は必須です。URL用の名前は英小文字・数字・ハイフンで入力してください。")
	}
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.SaveTerm(ctx, tx, kind, t); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "term.save", kind+"/"+cmpOr(t.Slug, strconv.FormatInt(t.ID, 10)), t.Name, s.clientIP(r))
	})
	if errors.Is(err, store.ErrConflict) {
		return s.renderTerms(w, r, u, http.StatusConflict, "そのURL用の名前はすでに使われています。")
	}
	if err != nil {
		return err
	}
	http.Redirect(w, r, "/admin/terms/"+kind+"?done=saved", http.StatusSeeOther)
	return nil
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request, u *store.User) error {
	n := pageNumber(r)
	target := textnorm.Line(r.URL.Query().Get("target"))
	entries, total, err := s.db.AuditLog(r.Context(), target, pageSize, (n-1)*pageSize)
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "admin_audit", "操作の記録", map[string]any{"Entries": entries, "Pager": newPager(r, n, total), "Target": target})
	return nil
}

func (s *Server) adminRetryNotification(w http.ResponseWriter, r *http.Request, _ *store.User) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	if err := s.db.RequeueNotification(r.Context(), id); err != nil {
		return err
	}
	s.Notified()
	http.Redirect(w, r, "/admin?done=retry", http.StatusSeeOther)
	return nil
}
