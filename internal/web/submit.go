package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/ident"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
	"github.com/ddd3h/irta/internal/textnorm"
)

const (
	maxFormText  = 1 << 20 // PDF以外の入力の合計
	maxAuthors   = 200
	maxListItems = 500
)

// draftForm は編集画面の入力値。誤りがあっても、入力したままの内容を画面に戻す。
type draftForm struct {
	Rev                                   int64
	Title, TitleEn, Abstract, Lang        string
	Category                              int64
	FieldIDs                              map[int64]bool
	Tags, DOI, RevisionNote               string
	Authors                               []store.Author
	Citations, Related, References, Repos string
	Visibility, Access                    string
}

func formFromDraft(d *store.Draft, cites, related []store.PaperRef, access []string) draftForm {
	v := d.Version
	f := draftForm{
		Rev: v.Rev, Title: v.Title, TitleEn: v.TitleEn, Abstract: v.Abstract, Lang: v.Lang, Category: v.Category.ID,
		FieldIDs: map[int64]bool{}, Tags: strings.Join(v.Tags, "、"), DOI: v.DOI, RevisionNote: v.RevisionNote,
		Authors: v.Authors, References: strings.Join(v.References, "\n"), Repos: strings.Join(v.Repos, "\n"),
		Visibility: d.Paper.Visibility, Access: strings.Join(access, " "),
	}
	for _, t := range v.Fields {
		f.FieldIDs[t.ID] = true
	}
	ids := func(refs []store.PaperRef) string {
		var out []string
		for _, r := range refs {
			if r.Visible {
				out = append(out, r.ID())
			}
		}
		return strings.Join(out, "\n")
	}
	f.Citations, f.Related = ids(cites), ids(related)
	return f
}

func formFromValues(v url.Values) draftForm {
	line := func(k string) string { return textnorm.Line(v.Get(k)) }
	f := draftForm{
		Title: line("title"), TitleEn: line("title_en"), Abstract: textnorm.Text(v.Get("abstract")), Lang: line("lang"),
		FieldIDs: map[int64]bool{}, Tags: line("tags"), DOI: line("doi"), RevisionNote: textnorm.Text(v.Get("revision_note")),
		Citations: textnorm.Text(v.Get("citations")), Related: textnorm.Text(v.Get("related")),
		References: textnorm.Text(v.Get("references")), Repos: textnorm.Text(v.Get("repos")),
		Visibility: line("visibility"), Access: line("access"),
	}
	f.Rev, _ = strconv.ParseInt(v.Get("rev"), 10, 64)
	f.Category, _ = strconv.ParseInt(v.Get("category"), 10, 64)
	for _, s := range v["field"] {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			f.FieldIDs[id] = true
		}
	}
	at := func(k string, i int) string {
		if l := v[k]; i < len(l) {
			return textnorm.Line(l[i])
		}
		return ""
	}
	for i := range v["author_name"] {
		a := store.Author{Name: at("author_name", i), Affiliation: at("author_affiliation", i), Username: strings.ToLower(strings.TrimPrefix(at("author_username", i), "@"))}
		if a.Name != "" || a.Username != "" {
			f.Authors = append(f.Authors, a)
		}
	}
	return f
}

// check は入力を検証して保存できる形にする。直すべき点は errs に集め、直せる部分だけを in に入れる。
func (s *Server) check(ctx context.Context, u *store.User, d *store.Draft, f *draftForm) (in *store.DraftInput, errs []string, err error) {
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }
	in = &store.DraftInput{
		Title: f.Title, TitleEn: f.TitleEn, Abstract: f.Abstract, Lang: f.Lang, RevisionNote: f.RevisionNote,
		Visibility: f.Visibility,
	}
	for _, c := range []struct {
		name string
		text *string
		max  int
	}{{"タイトル", &in.Title, 500}, {"英語タイトル", &in.TitleEn, 500}, {"要旨", &in.Abstract, 20000}, {"改訂コメント", &in.RevisionNote, 2000}} {
		if r := []rune(*c.text); len(r) > c.max {
			bad("%sは%d文字以内にしてください", c.name, c.max)
			*c.text = string(r[:c.max])
		}
	}
	if in.Lang != "ja" && in.Lang != "en" && in.Lang != "other" {
		in.Lang = "ja"
	}

	if in.CategoryID, in.FieldIDs, err = s.checkTerms(ctx, u, d, f); err != nil {
		return nil, nil, err
	}

	if len(f.Authors) > maxAuthors {
		bad("著者は%d人以内にしてください", maxAuthors)
		f.Authors = f.Authors[:maxAuthors]
	}
	linked := map[int64]bool{}
	for _, a := range d.Version.Authors {
		linked[a.UserID] = true
	}
	for i := range f.Authors {
		a := &f.Authors[i]
		if a.Username != "" {
			au, err := s.db.UserByName(ctx, a.Username)
			if errors.Is(err, store.ErrNotFound) || (err == nil && au.State != "active" && !linked[au.ID]) {
				bad("著者のユーザー名「%s」が見つかりません", a.Username)
			} else if err != nil {
				return nil, nil, err
			} else {
				a.UserID = au.ID
				if a.Name == "" {
					a.Name = au.DisplayName
				}
				if a.Affiliation == "" {
					a.Affiliation = au.Affiliation
				}
			}
		}
		if len([]rune(a.Name)) > 200 || len([]rune(a.Affiliation)) > 200 {
			bad("著者名と所属は200文字以内にしてください")
			continue
		}
		if a.Name != "" {
			in.Authors = append(in.Authors, *a)
		}
	}

	seen := map[string]bool{}
	for _, t := range strings.FieldsFunc(f.Tags, func(r rune) bool { return strings.ContainsRune(",、，;；", r) }) {
		t = textnorm.Line(t)
		k := textnorm.Key(t)
		if k == "" || seen[k] {
			continue
		}
		if len([]rune(t)) > 50 || len(in.Tags) >= 30 {
			bad("タグは1つ50文字以内、30個以内にしてください")
			break
		}
		seen[k] = true
		in.Tags = append(in.Tags, t)
	}

	in.DOI = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(f.DOI, "https://doi.org/"), "http://doi.org/"), "doi:")
	if in.DOI != "" && (!strings.HasPrefix(in.DOI, "10.") || !strings.Contains(in.DOI, "/") || strings.ContainsAny(in.DOI, " <>\"") || len(in.DOI) > 300) {
		bad("DOIは 10.1234/abcd の形で入力してください")
		in.DOI = ""
	}

	for _, l := range splitLines(f.Repos) {
		pu, perr := url.Parse(l)
		if perr != nil || pu.Host == "" || (pu.Scheme != "https" && pu.Scheme != "http") || pu.User != nil || len(l) > 500 {
			bad("リポジトリのURL「%s」は https:// で始まる形にしてください（ユーザー名やトークンは含めないでください）", shortText(l))
			continue
		}
		in.Repos = append(in.Repos, l)
	}
	for _, l := range splitLines(f.References) {
		if len([]rune(l)) > 2000 {
			bad("参考文献は1件2000文字以内にしてください")
			continue
		}
		in.References = append(in.References, l)
	}

	hiddenCites, hiddenRelated, err := s.db.Links(ctx, u, d.Version.ID)
	if err != nil {
		return nil, nil, err
	}
	resolve := func(label, text string, add func(int64, int)) error {
		for _, l := range splitLines(text) {
			id, ok := ident.ParseLoose(l)
			if !ok {
				bad("%s「%s」は 2026.00001 または 2026.00001v1 の形で入力してください", label, shortText(l))
				continue
			}
			pid, err := s.db.ResolveID(ctx, u, id.Base(), id.Version)
			if errors.Is(err, store.ErrNotFound) {
				bad("%s「%s」が見つかりません", label, l)
				continue
			}
			if err != nil {
				return err
			}
			if pid == d.Paper.ID {
				bad("%sに、この文書自身は指定できません", label)
				continue
			}
			add(pid, id.Version)
		}
		return nil
	}
	dup := map[store.Link]bool{}
	if err := resolve("社内文書の引用", f.Citations, func(id int64, ver int) {
		if l := (store.Link{PaperID: id, Version: ver}); !dup[l] {
			dup[l] = true
			in.Citations = append(in.Citations, l)
		}
	}); err != nil {
		return nil, nil, err
	}
	in.Citations = append(in.Citations, hiddenCites...)
	dupRel := map[int64]bool{}
	if err := resolve("関連文書", f.Related, func(id int64, _ int) {
		if !dupRel[id] {
			dupRel[id] = true
			in.Related = append(in.Related, id)
		}
	}); err != nil {
		return nil, nil, err
	}
	in.Related = append(in.Related, hiddenRelated...)
	if len(in.Citations) > maxListItems || len(in.Related) > maxListItems || len(in.References) > maxListItems || len(in.Repos) > 50 {
		return nil, nil, badRequest("引用・関連文書・参考文献は各500件、リポジトリは50件までです。")
	}

	if d.Paper.PublicID == "" {
		var accessErrs []string
		if in.Visibility, in.AccessIDs, accessErrs, err = s.checkAccess(ctx, d.Paper.ID, f.Visibility, f.Access); err != nil {
			return nil, nil, err
		}
		errs = append(errs, accessErrs...)
	}
	return in, errs, nil
}

func (s *Server) checkTerms(ctx context.Context, u *store.User, d *store.Draft, f *draftForm) (category int64, fields []int64, err error) {
	cats, err := s.usableTerms(ctx, u, "categories", d)
	if err != nil {
		return 0, nil, err
	}
	for _, t := range cats {
		if t.ID == f.Category {
			category = t.ID
		}
	}
	fs, err := s.usableTerms(ctx, u, "fields", d)
	if err != nil {
		return 0, nil, err
	}
	for _, t := range fs {
		if f.FieldIDs[t.ID] {
			fields = append(fields, t.ID)
		}
	}
	return category, fields, nil
}

// usableTerms は入力画面で選べる種別や分野。使わなくなったものは、この下書きにすでに付いている場合だけ含める。
func (s *Server) usableTerms(ctx context.Context, u *store.User, kind string, d *store.Draft) ([]store.Term, error) {
	all, err := s.db.Taxonomy(ctx, u, kind, false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(t store.Term) bool {
		if t.Active || d == nil {
			return !t.Active
		}
		has := func(x store.Term) bool { return x.ID == t.ID }
		return !(kind == "categories" && has(d.Version.Category)) && !(kind == "fields" && slices.ContainsFunc(d.Version.Fields, has))
	}), nil
}

// checkAccess は公開範囲の入力を確かめる。値が不正なら、狭い方（関係者限定）に倒す。
func (s *Server) checkAccess(ctx context.Context, paperID int64, visibility, access string) (string, []int64, []string, error) {
	var errs []string
	already, err := s.db.AccessList(ctx, paperID)
	if err != nil {
		return "", nil, nil, err
	}
	if visibility != store.VisibilityInternal && visibility != store.VisibilityRestricted {
		visibility = store.VisibilityRestricted
		errs = append(errs, "公開範囲を選んでください")
	}
	var ids []int64
	for _, name := range strings.FieldsFunc(textnorm.Fold(access), func(r rune) bool { return strings.ContainsRune(" ,、", r) }) {
		name = strings.TrimPrefix(name, "@")
		u, err := s.db.UserByName(ctx, name)
		if errors.Is(err, store.ErrNotFound) || (err == nil && u.State != "active" && !slices.Contains(already, u.Username)) {
			errs = append(errs, fmt.Sprintf("閲覧を許可するユーザー名「%s」が見つかりません", shortText(name)))
			continue
		}
		if err != nil {
			return "", nil, nil, err
		}
		ids = append(ids, u.ID)
	}
	return visibility, ids, errs, nil
}

func shortText(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// submission は受信した投稿フォーム。
type submission struct {
	values   url.Values
	upload   *files.Upload
	fileName string
	fileErr  error
}

// receive は投稿フォームを先頭から順に読む。PDFは届いた分からディスクに書き、メモリには溜めない。
func (s *Server) receive(w http.ResponseWriter, r *http.Request) (_ *submission, err error) {
	rc, limit := http.NewResponseController(w), time.Now().Add(15*time.Minute)
	if err := errors.Join(rc.SetReadDeadline(limit), rc.SetWriteDeadline(limit.Add(time.Minute))); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, err
	}
	maxFile := int64(s.cfg.Storage.MaxUploadMB) << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxFile+(8<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, badRequest("フォームの形式が正しくありません。")
	}
	sub := &submission{values: url.Values{}}
	defer func() {
		if err != nil && sub.upload != nil {
			s.lib.Files.Remove(sub.upload.Path)
		}
	}()
	textLeft := int64(maxFormText)
	for parts := 0; ; parts++ {
		part, err := mr.NextPart()
		if err == io.EOF {
			return sub, nil
		}
		if err != nil {
			return nil, uploadError(err)
		}
		if parts > 3000 {
			return nil, badRequest("入力項目が多すぎます。")
		}
		if part.FormName() == "pdf" {
			if err := s.receiveFile(r.Context(), part, sub, maxFile); err != nil {
				return nil, err
			}
			continue
		}
		b, err := io.ReadAll(io.LimitReader(part, textLeft+1))
		if err != nil {
			return nil, uploadError(err)
		}
		if textLeft -= int64(len(b)); textLeft < 0 {
			return nil, badRequest("入力した文章が長すぎます。")
		}
		sub.values.Add(part.FormName(), string(b))
	}
}

// errUploadsBusy は、PDFの受付枠が空かなかったことを表す。
var errUploadsBusy = httpError{http.StatusServiceUnavailable, "ほかの人のアップロードを処理しています。少し待ってから、PDFをもう一度選んで保存してください。"}

// uploadSlot はPDFを受け取る枠を取る。同時に受け取る数を抑え、ディスクとメモリの負荷を一定にする。
func (s *Server) uploadSlot(ctx context.Context) error {
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case s.uploads <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return errUploadsBusy
	}
}

func (s *Server) receiveFile(ctx context.Context, part *multipart.Part, sub *submission, maxFile int64) error {
	if part.FileName() == "" || sub.upload != nil {
		_, err := io.Copy(io.Discard, part)
		return uploadError(err)
	}
	err := s.uploadSlot(ctx)
	if errors.Is(err, errUploadsBusy) {
		sub.fileErr = err
		_, err := io.Copy(io.Discard, part)
		return uploadError(err)
	}
	if err != nil {
		return err
	}
	defer func() { <-s.uploads }()
	up, err := s.lib.Receive(part, maxFile, uint64(s.cfg.Storage.MinFreeMB)<<20)
	switch {
	case err == nil:
		sub.upload = up
		sub.fileName = shortText(textnorm.Line(path.Base(strings.ReplaceAll(part.FileName(), `\`, "/"))))
	case errors.Is(err, files.ErrNotPDF), errors.Is(err, files.ErrTooLarge), errors.Is(err, files.ErrNoSpace):
		// PDFだけを断り、入力した文章は残す。続きの項目を読むため、残りは読み捨てる。
		sub.fileErr = err
		_, err := io.Copy(io.Discard, part)
		return uploadError(err)
	default:
		return uploadError(err)
	}
	return nil
}

// uploadError は、途中で切れた受信をサーバーの不具合として記録しないための変換。
func uploadError(err error) error {
	var mbe *http.MaxBytesError
	if err == nil || errors.As(err, &mbe) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || strings.Contains(err.Error(), "multipart:") {
		return badRequest("送信が途中で切れました。もう一度送信してください。")
	}
	return err
}

func (s *Server) renderForm(w http.ResponseWriter, r *http.Request, u *store.User, status int, d *store.Draft, f draftForm, errs []string) error {
	ctx := r.Context()
	cats, err := s.usableTerms(ctx, u, "categories", d)
	if err != nil {
		return err
	}
	fields, err := s.usableTerms(ctx, u, "fields", d)
	if err != nil {
		return err
	}
	users, err := s.db.Users(ctx, true)
	if err != nil {
		return err
	}
	action, title, hidden := "/submit", "新規投稿", 0
	if d != nil {
		action, title = fmt.Sprintf("/drafts/%d/edit", d.Version.ID), "下書きの編集"
		if d.Paper.PublicID != "" {
			title = d.Paper.PublicID + " の改訂"
		}
		hc, hr, err := s.db.Links(ctx, u, d.Version.ID)
		if err != nil {
			return err
		}
		hidden = len(hc) + len(hr)
	}
	s.render(w, r, u, status, "edit", title, map[string]any{
		"Action": action, "Draft": d, "Form": f, "Errors": errs, "Categories": cats, "Fields": fields, "Users": users,
		"Hidden": hidden, "MaxMB": s.cfg.Storage.MaxUploadMB,
	})
	return nil
}

func (s *Server) newDraft(w http.ResponseWriter, r *http.Request, u *store.User) error {
	return s.renderForm(w, r, u, http.StatusOK, nil, draftForm{
		Lang: "ja", Visibility: store.VisibilityInternal, FieldIDs: map[int64]bool{},
		Authors: []store.Author{{Name: u.DisplayName, Affiliation: u.Affiliation, Username: u.Username}},
	}, nil)
}

func (s *Server) authorRow(w http.ResponseWriter, _ *http.Request, _ *store.User) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return s.views.fragment(w, "author-row", store.Author{})
}

func (s *Server) createDraft(w http.ResponseWriter, r *http.Request, u *store.User) error {
	sub, err := s.receive(w, r)
	if err != nil {
		return err
	}
	id, err := s.lib.NewDraft(r.Context(), u)
	if err != nil {
		s.dropUpload(sub)
		return err
	}
	return s.storeSubmission(w, r, u, id, sub, true)
}

func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request, u *store.User) error {
	d, err := s.draftFromPath(r, u, true)
	if err != nil {
		return err
	}
	sub, err := s.receive(w, r)
	if err != nil {
		return err
	}
	return s.storeSubmission(w, r, u, d.Version.ID, sub, false)
}

func (s *Server) dropUpload(sub *submission) {
	if sub.upload != nil {
		s.lib.Files.Remove(sub.upload.Path)
	}
}

func (s *Server) storeSubmission(w http.ResponseWriter, r *http.Request, u *store.User, id int64, sub *submission, fresh bool) error {
	ctx := r.Context()
	d, err := s.db.Draft(ctx, u, id)
	if err != nil {
		s.dropUpload(sub)
		return err
	}
	f := formFromValues(sub.values)
	if fresh {
		f.Rev = d.Version.Rev
	}
	in, errs, err := s.check(ctx, u, d, &f)
	if err == nil {
		err = s.lib.Save(ctx, u, id, f.Rev, in)
	}
	if errors.Is(err, store.ErrConflict) {
		// 入力した文章を失わせず、どう直すかを本人に任せる。
		s.dropUpload(sub)
		f.Rev = d.Version.Rev
		msgs := []string{"編集している間に、ほかの人（または別のタブ）がこの下書きを更新しました。下の内容はまだ保存していません。このまま保存すると、相手の変更を上書きします。"}
		if sub.upload != nil {
			msgs = append(msgs, "PDFも保存していません。もう一度選んでください。")
		}
		return s.renderForm(w, r, u, http.StatusConflict, d, f, msgs)
	}
	if err != nil {
		s.dropUpload(sub)
		return err
	}
	if sub.upload != nil {
		if err := s.lib.AttachUpload(ctx, u, id, sub.upload, sub.fileName); err != nil {
			return err
		}
	}
	status := http.StatusUnprocessableEntity
	if sub.fileErr != nil {
		code, msg := statusOf(sub.fileErr)
		status = code
		if errors.Is(sub.fileErr, files.ErrTooLarge) {
			msg = fmt.Sprintf("PDFは%dMB以内にしてください。", s.cfg.Storage.MaxUploadMB)
		}
		errs = append(errs, "PDFを保存できませんでした: "+msg)
	}
	if len(errs) > 0 {
		if d, err = s.db.Draft(ctx, u, id); err != nil {
			return err
		}
		f.Rev = d.Version.Rev
		return s.renderForm(w, r, u, status, d, f, errs)
	}
	http.Redirect(w, r, fmt.Sprintf("/drafts/%d", id), http.StatusSeeOther)
	return nil
}

func (s *Server) draftFromPath(r *http.Request, u *store.User, edit bool) (*store.Draft, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, store.ErrNotFound
	}
	d, err := s.db.Draft(r.Context(), u, id)
	if err != nil {
		return nil, err
	}
	if edit && !d.CanEdit {
		return nil, library.ErrForbidden
	}
	return d, nil
}

func (s *Server) drafts(w http.ResponseWriter, r *http.Request, u *store.User) error {
	list, err := s.db.Drafts(r.Context(), u)
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "drafts", "下書き", map[string]any{"Drafts": list})
	return nil
}

func (s *Server) editDraft(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	d, err := s.draftFromPath(r, u, true)
	if err != nil {
		return err
	}
	cites, err := s.db.Citations(ctx, u, d.Version.ID)
	if err != nil {
		return err
	}
	related, err := s.db.OwnRelated(ctx, u, d.Version.ID)
	if err != nil {
		return err
	}
	access, err := s.db.AccessList(ctx, d.Paper.ID)
	if err != nil {
		return err
	}
	return s.renderForm(w, r, u, http.StatusOK, d, formFromDraft(d, cites, related, access), nil)
}

// toPublished は、下書きがすでに公開されていて閲覧もできるなら、そのページへ転送する。
// 公開ボタンの二度押しや、公開前に共有した下書きのURLを「見つかりません」にしないため。
func (s *Server) toPublished(w http.ResponseWriter, r *http.Request, u *store.User) bool {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return false
	}
	p, v, err := s.db.PaperOfVersion(r.Context(), id)
	if err != nil || v.No == 0 {
		return false
	}
	if _, err := s.db.Paper(r.Context(), u, p.PublicID); err != nil {
		return false
	}
	http.Redirect(w, r, fmt.Sprintf("/abs/%sv%d", p.PublicID, v.No), http.StatusSeeOther)
	return true
}

func (s *Server) draftPreview(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	d, err := s.draftFromPath(r, u, false)
	if errors.Is(err, store.ErrNotFound) && s.toPublished(w, r, u) {
		return nil
	}
	if err != nil {
		return err
	}
	cites, err := s.db.Citations(ctx, u, d.Version.ID)
	if err != nil {
		return err
	}
	related, err := s.db.OwnRelated(ctx, u, d.Version.ID)
	if err != nil {
		return err
	}
	access, err := s.db.AccessList(ctx, d.Paper.ID)
	if err != nil {
		return err
	}
	visibleCites, hidden := hiddenCount(cites)
	visibleRelated, _ := hiddenCount(related)
	if !d.CanEdit {
		hidden = 0
	}
	s.render(w, r, u, http.StatusOK, "draft", cmpOr(d.Version.Title, "（無題の下書き）"), map[string]any{
		"D": d, "V": d.Version, "P": d.Paper, "Missing": library.Missing(d), "Cites": visibleCites, "HiddenCites": hidden,
		"Related": visibleRelated, "Access": access,
	})
	return nil
}

func (s *Server) draftPDF(w http.ResponseWriter, r *http.Request, u *store.User) error {
	d, err := s.draftFromPath(r, u, false)
	if err != nil {
		return err
	}
	if d.Version.File.Path == "" {
		return store.ErrNotFound
	}
	return s.servePDF(w, r, d.Version, fmt.Sprintf("draft-%d.pdf", d.Version.ID))
}

func (s *Server) carryOver(w http.ResponseWriter, r *http.Request, u *store.User) error {
	d, err := s.draftFromPath(r, u, true)
	if err != nil {
		return err
	}
	if err := s.lib.CarryOver(r.Context(), u, d.Version.ID); err != nil {
		return err
	}
	http.Redirect(w, r, fmt.Sprintf("/drafts/%d", d.Version.ID), http.StatusSeeOther)
	return nil
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request, u *store.User) error {
	var id ident.ID
	d, err := s.draftFromPath(r, u, true)
	if err == nil {
		rev, _ := strconv.ParseInt(formValue(w, r, "rev"), 10, 64)
		id, err = s.lib.Publish(r.Context(), u, d.Version.ID, rev, s.clientIP(r))
	}
	if errors.Is(err, store.ErrNotFound) && s.toPublished(w, r, u) {
		return nil
	}
	if err != nil {
		return err
	}
	http.Redirect(w, r, "/abs/"+id.String()+"?done=published", http.StatusSeeOther)
	return nil
}

func (s *Server) deleteDraft(w http.ResponseWriter, r *http.Request, u *store.User) error {
	d, err := s.draftFromPath(r, u, true)
	if err != nil {
		return err
	}
	if err := s.lib.Discard(r.Context(), u, d.Version.ID, s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/drafts?done=deleted", http.StatusSeeOther)
	return nil
}

// formValue はPDFを含まない小さなフォームを読む。
func formValue(w http.ResponseWriter, r *http.Request, key string) string {
	if r.PostForm == nil {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		r.ParseForm()
	}
	return r.PostForm.Get(key)
}

func (s *Server) revise(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, _, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	id, err := s.lib.Revise(r.Context(), u, p.ID)
	if errors.Is(err, library.ErrDraftOpen) {
		// 自分が開ける作りかけがあれば、新しく作らずにそこへ案内する。
		if open, derr := s.db.OpenDraft(r.Context(), p.ID); derr == nil && open != 0 {
			if _, derr := s.db.Draft(r.Context(), u, open); derr == nil {
				id, err = open, nil
			}
		}
	}
	if err != nil {
		return err
	}
	http.Redirect(w, r, fmt.Sprintf("/drafts/%d/edit", id), http.StatusSeeOther)
	return nil
}

func (s *Server) editableFromPath(r *http.Request, u *store.User) (*store.Paper, error) {
	p, _, err := s.paperFromPath(r, u)
	if err != nil {
		return nil, err
	}
	ok, err := s.db.CanEdit(r.Context(), u, p)
	if err == nil && !ok {
		err = library.ErrForbidden
	}
	return p, err
}

func (s *Server) withdrawPage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, err := s.editableFromPath(r, u)
	if err != nil {
		return err
	}
	v, err := s.db.Version(r.Context(), p, 0)
	if err != nil {
		return err
	}
	s.render(w, r, u, http.StatusOK, "withdraw", "文書の取り下げ", map[string]any{"P": p, "V": v, "Error": ""})
	return nil
}

func (s *Server) withdraw(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, err := s.editableFromPath(r, u)
	if err != nil {
		return err
	}
	reason := textnorm.Text(formValue(w, r, "reason"))
	if n := len([]rune(reason)); n == 0 || n > 2000 {
		v, err := s.db.Version(r.Context(), p, 0)
		if err != nil {
			return err
		}
		s.render(w, r, u, http.StatusUnprocessableEntity, "withdraw", "文書の取り下げ", map[string]any{"P": p, "V": v, "Error": "取り下げの理由を2000文字以内で入力してください。"})
		return nil
	}
	if err := s.lib.Withdraw(r.Context(), u, p.ID, reason, s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/abs/"+p.PublicID+"?done=withdrawn", http.StatusSeeOther)
	return nil
}

func (s *Server) accessPage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, err := s.editableFromPath(r, u)
	if err != nil {
		return err
	}
	access, err := s.db.AccessList(r.Context(), p.ID)
	if err != nil {
		return err
	}
	return s.renderAccess(w, r, u, http.StatusOK, p, p.Visibility, strings.Join(access, " "), nil)
}

func (s *Server) renderAccess(w http.ResponseWriter, r *http.Request, u *store.User, status int, p *store.Paper, visibility, access string, errs []string) error {
	v, err := s.db.Version(r.Context(), p, 0)
	if err != nil {
		return err
	}
	users, err := s.db.Users(r.Context(), true)
	if err != nil {
		return err
	}
	s.render(w, r, u, status, "access", "公開範囲", map[string]any{"P": p, "V": v, "Visibility": visibility, "Access": access, "Errors": errs, "Users": users})
	return nil
}

func (s *Server) saveAccess(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, err := s.editableFromPath(r, u)
	if err != nil {
		return err
	}
	raw := textnorm.Line(formValue(w, r, "access"))
	vis, ids, errs, err := s.checkAccess(r.Context(), p.ID, formValue(w, r, "visibility"), raw)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		return s.renderAccess(w, r, u, http.StatusUnprocessableEntity, p, vis, raw, errs)
	}
	if err := s.lib.SetAccess(r.Context(), u, p.ID, vis, ids, s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/abs/"+p.PublicID+"?done=saved", http.StatusSeeOther)
	return nil
}

func (s *Server) setStatus(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, _, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	version, _ := strconv.Atoi(formValue(w, r, "version"))
	if err := s.lib.SetStatus(r.Context(), u, p.ID, version, formValue(w, r, "status"), s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/abs/"+p.PublicID+"?done=saved", http.StatusSeeOther)
	return nil
}

func (s *Server) reinstate(w http.ResponseWriter, r *http.Request, u *store.User) error {
	p, _, err := s.paperFromPath(r, u)
	if err != nil {
		return err
	}
	if err := s.lib.Reinstate(r.Context(), u, p.ID, s.clientIP(r)); err != nil {
		return err
	}
	http.Redirect(w, r, "/abs/"+p.PublicID+"?done=reinstated", http.StatusSeeOther)
	return nil
}
