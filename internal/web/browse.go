package web

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/cite"
	"github.com/ddd3h/irta/internal/ident"
	"github.com/ddd3h/irta/internal/store"
	"github.com/ddd3h/irta/internal/textnorm"
)

const pageSize = 25

func authorKey(name string) string { return textnorm.Key(name) }

type pager struct {
	Page, Pages, Total int
	From, To           int
	Prev, Next         string
}

func pageNumber(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 || n > 100000 {
		return 1
	}
	return n
}

func newPager(r *http.Request, current, total int) pager {
	p := pager{Page: current, Total: total, Pages: max(1, int(math.Ceil(float64(total)/pageSize)))}
	p.From = min(total, (current-1)*pageSize+1)
	p.To = min(total, current*pageSize)
	link := func(n int) string {
		q := r.URL.Query()
		q.Del("done")
		q.Set("page", strconv.Itoa(n))
		return r.URL.EscapedPath() + "?" + q.Encode()
	}
	if current > 1 {
		p.Prev = link(current - 1)
	}
	if current < p.Pages {
		p.Next = link(current + 1)
	}
	return p
}

func (s *Server) home(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	latest, _, err := s.db.List(ctx, u, store.Filter{HideWithdrawn: true, Limit: 10})
	if err != nil {
		return err
	}
	revised, _, err := s.db.List(ctx, u, store.Filter{HideWithdrawn: true, RevisedOnly: true, Sort: "revised", Limit: 5})
	if err != nil {
		return err
	}
	fields, err := s.db.Taxonomy(ctx, u, "fields", true)
	if err != nil {
		return err
	}
	categories, err := s.db.Taxonomy(ctx, u, "categories", true)
	if err != nil {
		return err
	}
	stats, err := s.db.Stats(ctx, u, time.Now().In(s.cfg.Site.Location).Year())
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "home", "", map[string]any{
		"Latest": latest, "Revised": revised, "Fields": fields, "Categories": categories, "Stats": stats,
	})
	return nil
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	kind, key := r.PathValue("kind"), r.PathValue("key")
	n := pageNumber(r)
	f := store.Filter{Limit: pageSize, Offset: (n - 1) * pageSize}
	var title string
	needKey := true
	switch kind {
	case "new":
		title, needKey, f.HideWithdrawn = "新着文書", false, true
	case "revised":
		title, needKey, f.HideWithdrawn, f.RevisedOnly, f.Sort = "最近改訂された文書", false, true, true, "revised"
	case "category", "field":
		terms, err := s.db.Taxonomy(ctx, u, map[string]string{"category": "categories", "field": "fields"}[kind], false)
		if err != nil {
			return err
		}
		for _, t := range terms {
			if t.Slug == key {
				title = t.Name
			}
		}
		if title == "" {
			return store.ErrNotFound
		}
		if kind == "category" {
			f.Category = key
		} else {
			f.Field = key
		}
	case "author":
		title, f.AuthorKey = "著者: "+textnorm.Line(key), textnorm.Key(key)
	case "tag":
		title, f.TagKey = "タグ: "+textnorm.Line(key), textnorm.Key(key)
	case "year":
		y, err := strconv.Atoi(key)
		if err != nil || y < 1 || y > 9999 {
			return store.ErrNotFound
		}
		title, f.Year = fmt.Sprintf("%d年の文書", y), y
	default:
		return store.ErrNotFound
	}
	if needKey != (key != "") {
		return store.ErrNotFound
	}
	items, total, err := s.db.List(ctx, u, f)
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "list", title, map[string]any{"Items": items, "Pager": newPager(r, n, total), "ByRevision": kind == "revised"})
	return nil
}

func (s *Server) browse(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	kind := r.PathValue("kind")
	var counts []store.Count
	var err error
	var title, list string
	switch kind {
	case "categories", "fields":
		var terms []store.Term
		terms, err = s.db.Taxonomy(ctx, u, kind, false)
		for _, t := range terms {
			if t.Active || t.Count > 0 {
				counts = append(counts, store.Count{Label: t.Name, Key: t.Slug, N: t.Count})
			}
		}
		title, list = map[string]string{"categories": "文書カテゴリ", "fields": "研究分野・技術分野"}[kind], map[string]string{"categories": "category", "fields": "field"}[kind]
	case "authors":
		counts, err = s.db.AuthorCounts(ctx, u)
		title, list = "著者", "author"
	case "tags":
		counts, err = s.db.TagCounts(ctx, u)
		title, list = "タグ", "tag"
	case "years":
		counts, err = s.db.YearCounts(ctx, u)
		title, list = "年別", "year"
	default:
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "browse", title, map[string]any{"Counts": counts, "List": list})
	return nil
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	q := r.URL.Query()
	get := func(k string) string {
		v := textnorm.Line(q.Get(k))
		if rs := []rune(v); len(rs) > 200 {
			v = string(rs[:200])
		}
		return v
	}

	// 文書IDをそのまま入れたときは、その文書へ直接移る。
	if id, ok := ident.ParseLoose(get("q")); ok && r.Header.Get("HX-Request") == "" {
		if _, err := s.db.ResolveID(ctx, u, id.Base(), id.Version); err == nil {
			http.Redirect(w, r, "/abs/"+id.String(), http.StatusSeeOther)
			return nil
		}
	}

	form := map[string]string{}
	active := false
	for _, k := range []string{"q", "title", "author", "abstract", "keyword", "id", "category", "field", "from", "to", "status", "sort"} {
		form[k] = get(k)
		active = active || (form[k] != "" && k != "sort")
	}
	n := pageNumber(r)
	f := store.Filter{
		Terms: textnorm.Terms(form["q"]), Title: textnorm.Terms(form["title"]), Abstract: textnorm.Terms(form["abstract"]),
		Keyword: textnorm.Terms(form["keyword"]), Author: textnorm.Terms(form["author"]), IDPart: textnorm.Fold(form["id"]),
		Category: form["category"], Field: form["field"], Status: form["status"], Sort: form["sort"],
		Limit: pageSize, Offset: (n - 1) * pageSize,
	}
	loc := s.cfg.Site.Location
	if t, err := time.ParseInLocation("2006-01-02", form["from"], loc); err == nil {
		f.From = t
	}
	if t, err := time.ParseInLocation("2006-01-02", form["to"], loc); err == nil {
		f.To = t.AddDate(0, 0, 1)
	}
	categories, err := s.db.Taxonomy(ctx, u, "categories", false)
	if err != nil {
		return err
	}
	fields, err := s.db.Taxonomy(ctx, u, "fields", false)
	if err != nil {
		return err
	}
	var items []store.Item
	var total int
	if active {
		if items, total, err = s.db.List(ctx, u, f); err != nil {
			return err
		}
	}
	s.render(w, r, u, http.StatusOK, "search", "検索", map[string]any{
		"Form": form, "Active": active, "Items": items, "Pager": newPager(r, n, total), "Categories": categories, "Fields": fields,
	})
	return nil
}

// paperFromPath はURLの文書IDから、閲覧できる文書と版の指定を読む。
func (s *Server) paperFromPath(r *http.Request, u *store.User) (*store.Paper, ident.ID, error) {
	id, ok := ident.Parse(r.PathValue("id"))
	if !ok {
		return nil, id, store.ErrNotFound
	}
	p, err := s.db.Paper(r.Context(), u, id.Base())
	return p, id, err
}

func hiddenCount(refs []store.PaperRef) (visible []store.PaperRef, hidden int) {
	for _, x := range refs {
		if x.Visible {
			visible = append(visible, x)
		} else {
			hidden++
		}
	}
	return visible, hidden
}

func (s *Server) abs(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	p, id, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	v, err := s.db.Version(ctx, p, id.Version)
	if err != nil {
		return err
	}
	history, err := s.db.History(ctx, p.ID)
	if err != nil {
		return err
	}
	cites, err := s.db.Citations(ctx, u, v.ID)
	if err != nil {
		return err
	}
	citedBy, err := s.db.CitedBy(ctx, u, p.ID)
	if err != nil {
		return err
	}
	related, err := s.db.Related(ctx, u, v.ID, p.ID)
	if err != nil {
		return err
	}
	canEdit, err := s.db.CanEdit(ctx, u, p)
	if err != nil {
		return err
	}
	var draftID int64
	if canEdit {
		if draftID, err = s.db.OpenDraft(ctx, p.ID); err != nil {
			return err
		}
		if draftID != 0 {
			if _, err := s.db.Draft(ctx, u, draftID); errors.Is(err, store.ErrNotFound) {
				draftID = -1 // 作りかけはあるが、この人には見せられない
			} else if err != nil {
				return err
			}
		}
	}
	visibleCites, hidden := hiddenCount(cites)
	if !canEdit {
		hidden = 0 // 限定公開の文書があること自体を、読むだけの人には知らせない
	}
	src := s.source(p, v)
	s.render(w, r, u, http.StatusOK, "abs", v.Title, map[string]any{
		"P": p, "V": v, "FullID": src.FullID, "History": history, "Cites": visibleCites, "HiddenCites": hidden,
		"CitedBy": citedBy, "Related": related, "CanEdit": canEdit, "DraftID": draftID,
		"Citation": src.Text(), "BibTeX": src.BibTeX(), "Permalink": s.cfg.Site.BaseURL + "/abs/" + src.FullID,
	})
	return nil
}

func (s *Server) source(p *store.Paper, v *store.Version) cite.Source {
	return cite.Source{
		FullID: fmt.Sprintf("%sv%d", p.PublicID, v.No), Version: v, Organization: cmpOr(s.cfg.Site.Organization, s.cfg.Site.Name),
		SiteName: s.cfg.Site.Name, BaseURL: s.cfg.Site.BaseURL, Location: s.cfg.Site.Location,
	}
}

func (s *Server) bibtex(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, id, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	v, err := s.db.Version(r.Context(), p, id.Version)
	if err != nil {
		return err
	}
	src := s.source(p, v)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="`+src.FullID+`.bib"`)
	io.WriteString(w, src.BibTeX())
	return nil
}

func (s *Server) pdf(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	p, id, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	if p.Withdrawn() && !u.IsAdmin() {
		return httpError{http.StatusGone, "この文書は取り下げられたため、PDFは公開していません。取り下げの理由は文書詳細ページで確認できます。"}
	}
	v, err := s.db.Version(ctx, p, id.Version)
	if err != nil {
		return err
	}
	fullID := fmt.Sprintf("%sv%d", p.PublicID, v.No)
	if p.Restricted() || p.Withdrawn() {
		if err := s.db.AuditOncePerHour(ctx, u.ID, "pdf.view", fullID, s.clientIP(r)); err != nil {
			return err
		}
	}
	return s.servePDF(w, r, v, fullID+".pdf")
}

// servePDF はファイルを開いたまま流す。範囲指定（ビューアの分割読み込み）にも応える。
func (s *Server) servePDF(w http.ResponseWriter, r *http.Request, v *store.Version, name string) error {
	f, err := s.lib.Files.Open(v.File.Path)
	if err != nil {
		slog.Error("DBにあるPDFを開けません", "path", v.File.Path, "err", err)
		return httpError{http.StatusInternalServerError, "PDFファイルを開けません。管理者に連絡してください。"}
	}
	defer f.Close()
	// 遅い回線でのダウンロードを、通常の書き込み時間の上限で切らない。
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	disposition := "inline"
	if r.URL.Query().Get("download") != "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", "application/pdf")
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	h.Set("Content-Security-Policy", "frame-ancestors 'none'") // 本体の制限はブラウザ内蔵のPDFビューアを妨げる
	h.Set("ETag", `"`+v.File.SHA256+`"`)
	h.Set("Cache-Control", "private, no-cache") // 使う前に毎回、権限を確かめ直させる
	http.ServeContent(w, r, "", time.Time{}, f)
	return nil
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(textnorm.Text(s), "\n") {
		if l = textnorm.Line(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
