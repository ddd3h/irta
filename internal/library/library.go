// Package library は文書の公開・改訂・取り下げの手順をまとめる。
// DBの確定とファイルの配置を、どこで失敗しても食い違わない順番で行う。
package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/ident"
	"github.com/ddd3h/irta/internal/store"
)

var (
	ErrWithdrawn = errors.New("取り下げ中の文書は改訂できません。先に管理者が公開へ戻す必要があります")
	ErrForbidden = errors.New("この操作をする権限がありません")
	ErrBadStatus = errors.New("状態の値が正しくありません")
	ErrDraftOpen = errors.New("この文書には、作りかけの改訂がすでにあります")
)

// Incomplete は公開に足りない項目を表す。
type Incomplete []string

func (e Incomplete) Error() string {
	return "公開に必要な項目が足りません: " + strings.Join(e, "、")
}

type Library struct {
	DB    *store.Store
	Files *files.Store
	Loc   *time.Location
	Now   func() time.Time
	// Published は公開や取り下げの後に呼ばれる（通知の送信を起こす）。
	Published func()
}

func New(db *store.Store, fs *files.Store, loc *time.Location) *Library {
	return &Library{DB: db, Files: fs, Loc: loc, Now: time.Now, Published: func() {}}
}

// Missing は下書きを公開するために足りない項目を返す。必須は最小限にとどめる。
func Missing(d *store.Draft) []string {
	var m []string
	if d.Version.Title == "" {
		m = append(m, "タイトル")
	}
	if len(d.Version.Authors) == 0 {
		m = append(m, "著者")
	}
	if d.Version.Category.ID == 0 {
		m = append(m, "文書カテゴリ")
	}
	if d.Version.File.Path == "" {
		m = append(m, "PDFファイル")
	}
	return m
}

func editableDraft(ctx context.Context, tx *sql.Tx, u *store.User, versionID int64) (*store.Draft, error) {
	d, err := store.DraftTx(ctx, tx, u, versionID)
	if err != nil {
		return nil, err
	}
	if !d.CanEdit {
		return nil, ErrForbidden
	}
	return d, nil
}

// NewDraft は新しい文書の下書きを作る。
func (l *Library) NewDraft(ctx context.Context, u *store.User) (id int64, err error) {
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		id, err = store.CreatePaperDraft(ctx, tx, u)
		return err
	})
	return id, err
}

// Revise は公開済みの文書に改訂の下書きを作る。
func (l *Library) Revise(ctx context.Context, u *store.User, paperID int64) (id int64, err error) {
	err = l.DB.Write(ctx, func(tx *sql.Tx) error {
		p, err := l.editablePaper(ctx, tx, u, paperID)
		if err != nil {
			return err
		}
		if p.Withdrawn() {
			return ErrWithdrawn
		}
		id, err = store.CreateRevisionDraft(ctx, tx, u, p)
		if errors.Is(err, store.ErrConflict) {
			return ErrDraftOpen
		}
		return err
	})
	return id, err
}

func (l *Library) editablePaper(ctx context.Context, tx *sql.Tx, u *store.User, paperID int64) (*store.Paper, error) {
	p, err := store.PaperTx(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	ok, err := store.CanEdit(ctx, tx, u, p)
	if err != nil {
		return nil, err
	}
	if !ok || p.PublicID == "" {
		return nil, ErrForbidden
	}
	return p, nil
}

// Save は下書きの書誌情報を保存する。
func (l *Library) Save(ctx context.Context, u *store.User, versionID, rev int64, in *store.DraftInput) error {
	return l.DB.Write(ctx, func(tx *sql.Tx) error {
		d, err := editableDraft(ctx, tx, u, versionID)
		if err != nil {
			return err
		}
		return store.SaveDraft(ctx, tx, d, rev, in)
	})
}

// Receive は空き容量を確かめてからPDFを受け取る。
func (l *Library) Receive(r io.Reader, max int64, minFree uint64) (*files.Upload, error) {
	free, err := l.Files.Free()
	if err != nil {
		return nil, err
	}
	if free < minFree+uint64(max) {
		return nil, files.ErrNoSpace
	}
	return l.Files.Receive(r, max)
}

// AttachUpload は受け取ったPDFを下書きに付ける。以前のPDFは置き換わる。
func (l *Library) AttachUpload(ctx context.Context, u *store.User, versionID int64, up *files.Upload, name string) error {
	path, err := l.Files.KeepDraft(up)
	if err != nil {
		return err
	}
	return l.attach(ctx, u, versionID, store.File{Path: path, Name: name, Size: up.Size, SHA256: up.SHA256})
}

// CarryOver は前の版のPDFを、改訂の下書きでもそのまま使う（書誌情報だけを直す改訂のため）。
func (l *Library) CarryOver(ctx context.Context, u *store.User, versionID int64) error {
	d, err := l.DB.Draft(ctx, u, versionID)
	if err != nil {
		return err
	}
	if d.Paper.PublicID == "" {
		return ErrForbidden
	}
	prev, err := l.DB.VersionByID(ctx, d.Paper.LatestVersionID)
	if err != nil {
		return err
	}
	f := prev.File
	if f.Path, err = l.Files.LinkDraft(prev.File.Path); err != nil {
		return err
	}
	return l.attach(ctx, u, versionID, f)
}

func (l *Library) attach(ctx context.Context, u *store.User, versionID int64, f store.File) error {
	var old string
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		d, err := editableDraft(ctx, tx, u, versionID)
		if err != nil {
			return err
		}
		old = d.Version.File.Path
		return store.SetDraftFile(ctx, tx, versionID, f)
	})
	if err != nil {
		l.discard(f.Path)
		return err
	}
	if old != "" {
		l.discard(old)
	}
	return nil
}

func (l *Library) discard(path string) {
	if err := l.Files.Remove(path); err != nil {
		slog.Warn("使わなくなったファイルを消せません", "path", path, "err", err)
	}
}

// Discard は下書きを捨てる。
func (l *Library) Discard(ctx context.Context, u *store.User, versionID int64, ip string) error {
	var path string
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		d, err := editableDraft(ctx, tx, u, versionID)
		if err != nil {
			return err
		}
		path = d.Version.File.Path
		if err := store.DeleteDraft(ctx, tx, d); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "draft.delete", d.Paper.PublicID, "", ip)
	})
	if err == nil && path != "" {
		l.discard(path)
	}
	return err
}

// DeleteUser は利用者を削除する。その人しか編集できない下書きも消える。公開済みの文書と監査ログは残る。
func (l *Library) DeleteUser(ctx context.Context, admin *store.User, id int64, ip string) error {
	var files []string
	if err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		u, err := store.UserTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if files, err = store.DeleteUser(ctx, tx, id); err != nil {
			return err
		}
		return store.Audit(ctx, tx, admin.ID, "user.delete", u.Username, fmt.Sprintf("これより前の記録は %s#%d と表示", u.Username, id), ip)
	}); err != nil {
		return err
	}
	for _, f := range files {
		l.discard(f)
	}
	return nil
}

// Publish は下書きを公開する。
//
//  1. 書き込みトランザクションの中で番号を決める
//  2. PDFと控えを公開版の場所に置き、ディスクへ書き切る
//  3. DBを確定する
//  4. 下書きのファイルを消す
//
// 2の後で落ちた場合はDBにないファイルが残るだけで、番号の重複や文書の欠落は起きない。
func (l *Library) Publish(ctx context.Context, u *store.User, versionID, rev int64, ip string) (ident.ID, error) {
	// 途中でブラウザが切断しても、公開の手順は最後まで終わらせる。
	ctx = context.WithoutCancel(ctx)
	var id ident.ID
	var placed bool
	var draftFile string
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		d, err := editableDraft(ctx, tx, u, versionID)
		if err != nil {
			return err
		}
		if d.Version.Rev != rev {
			return store.ErrConflict
		}
		if m := Missing(d); len(m) > 0 {
			return Incomplete(m)
		}
		if d.Paper.Withdrawn() {
			return ErrWithdrawn
		}
		now := l.Now()
		if id, err = l.nextID(ctx, tx, d, now); err != nil {
			return err
		}
		draftFile = d.Version.File.Path
		cites, related, err := store.RawLinksTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		rec := newRecord(id, d.Version, files.DocumentPath(id), now, cites, related)
		path, err := l.Files.PlaceVersion(draftFile, id, rec.encode())
		if err != nil {
			return err
		}
		placed = true
		if err := store.Publish(ctx, tx, d, store.Publication{Year: id.Year, Seq: id.Seq, PublicID: id.Base(), No: id.Version, At: now, FilePath: path}); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "paper.publish", id.String(), "", ip)
	})
	if err != nil {
		if placed {
			l.undoPlace(ctx, versionID, id)
		}
		return ident.ID{}, err
	}
	l.discard(draftFile)
	l.Published()
	return id, nil
}

// undoPlace は、DBが本当に確定していないと確かめられたときだけファイルを取り除く。
// 同じ下書きの公開が並行していることがあるため、書き込みの順番を持ったまま確かめて消す。
func (l *Library) undoPlace(ctx context.Context, versionID int64, id ident.ID) {
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		v, err := store.VersionTx(ctx, tx, versionID)
		if err != nil {
			return err
		}
		if v.No != 0 {
			return nil // 並行していた公開が成功した。ファイルはその版のもの
		}
		return l.Files.UndoPlace(id)
	})
	if err != nil {
		slog.Error("公開に失敗した版のファイルを片付けられません。害はないので残します", "id", id.String(), "err", err)
	}
}

func (l *Library) nextID(ctx context.Context, tx *sql.Tx, d *store.Draft, now time.Time) (ident.ID, error) {
	if d.Paper.PublicID != "" {
		id, ok := ident.Parse(d.Paper.PublicID)
		if !ok {
			return id, fmt.Errorf("文書IDが壊れています: %q", d.Paper.PublicID)
		}
		return id.WithVersion(d.Paper.Latest + 1), nil
	}
	year := now.In(l.Loc).Year()
	for {
		seq, err := store.NextSeq(ctx, tx, year)
		if err != nil {
			return ident.ID{}, err
		}
		id := ident.ID{Year: year, Seq: seq, Version: 1}
		taken, err := l.Files.Taken(id)
		if err != nil {
			return ident.ID{}, err
		}
		if !taken {
			return id, nil
		}
		slog.Warn("DBにない文書のファイルがあるため、番号を飛ばします", "id", id.Base())
	}
}

// Withdraw は文書を取り下げる。
func (l *Library) Withdraw(ctx context.Context, u *store.User, paperID int64, reason, ip string) error {
	err := l.DB.Write(ctx, func(tx *sql.Tx) error {
		p, err := l.editablePaper(ctx, tx, u, paperID)
		if err != nil {
			return err
		}
		if p.Withdrawn() {
			return nil
		}
		if err := store.Withdraw(ctx, tx, p, u.ID, reason); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "paper.withdraw", p.PublicID, reason, ip)
	})
	if err == nil {
		l.Published()
	}
	return err
}

// Reinstate は取り下げを取り消す。管理者だけができる。
func (l *Library) Reinstate(ctx context.Context, u *store.User, paperID int64, ip string) error {
	if !u.IsAdmin() {
		return ErrForbidden
	}
	return l.DB.Write(ctx, func(tx *sql.Tx) error {
		p, err := l.editablePaper(ctx, tx, u, paperID)
		if err != nil {
			return err
		}
		if err := store.Restore(ctx, tx, p.ID); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "paper.reinstate", p.PublicID, "", ip)
	})
}

// SetStatus は最新版の状態を変える。管理者だけができる。
// version は管理者が見ていた版。その後に改訂されていれば、読んでいない版を承認しないよう ErrConflict を返す。
func (l *Library) SetStatus(ctx context.Context, u *store.User, paperID int64, version int, status, ip string) error {
	if !u.IsAdmin() {
		return ErrForbidden
	}
	switch status {
	case store.StatusPreprint, store.StatusReviewed, store.StatusAccepted:
	default:
		return ErrBadStatus
	}
	return l.DB.Write(ctx, func(tx *sql.Tx) error {
		p, err := l.editablePaper(ctx, tx, u, paperID)
		if err != nil {
			return err
		}
		if p.Latest != version {
			return store.ErrConflict
		}
		if err := store.SetStatus(ctx, tx, p.LatestVersionID, status); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "paper.status", fmt.Sprintf("%sv%d", p.PublicID, p.Latest), status, ip)
	})
}

// SetAccess は公開済みの文書の公開範囲を変える。
func (l *Library) SetAccess(ctx context.Context, u *store.User, paperID int64, visibility string, userIDs []int64, ip string) error {
	return l.DB.Write(ctx, func(tx *sql.Tx) error {
		p, err := l.editablePaper(ctx, tx, u, paperID)
		if err != nil {
			return err
		}
		if err := store.SetAccess(ctx, tx, p.ID, visibility, userIDs); err != nil {
			return err
		}
		return store.Audit(ctx, tx, u.ID, "paper.access", p.PublicID, fmt.Sprintf("%s, 許可 %d人", visibility, len(userIDs)), ip)
	})
}

// Export は公開済みの全版の書誌情報を、1行に1件のJSONで書き出す。
func (l *Library) Export(ctx context.Context, w io.Writer) (int, error) {
	ids, err := l.DB.PublishedVersionIDs(ctx)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i, vid := range ids {
		p, v, err := l.DB.PaperOfVersion(ctx, vid)
		if err != nil {
			return i, err
		}
		id, ok := ident.Parse(p.PublicID)
		if !ok {
			return i, fmt.Errorf("文書IDが壊れています: %q", p.PublicID)
		}
		cites, related, err := l.DB.RawLinks(ctx, vid)
		if err != nil {
			return i, err
		}
		r := newRecord(id.WithVersion(v.No), v, v.File.Path, v.PublishedAt, cites, related)
		r.Status, r.Visibility = v.Status, p.Visibility
		if p.Withdrawn() {
			r.WithdrawnAt, r.WithdrawnReason = &p.WithdrawnAt, p.WithdrawnReason
		}
		if err := enc.Encode(r); err != nil {
			return i, err
		}
	}
	return len(ids), nil
}
