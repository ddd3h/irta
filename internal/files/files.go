// Package files は文書ファイルの受け取りと保管を受け持つ。
//
//	documents/2026/00001/v1/2026.00001v1.pdf   公開済み（書き換えない）
//	documents/2026/00001/v1/2026.00001v1.json  その版の書誌情報の控え
//	drafts/<乱数>.pdf                          下書き
//	tmp/                                       受信中の一時ファイル
//
// すべての操作は os.Root の中で行うので、保存先の外には出られない。
package files

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ddd3h/irta/internal/ident"
)

var (
	ErrTooLarge = errors.New("ファイルが大きすぎます")
	ErrNotPDF   = errors.New("PDFファイルではないか、途中で切れています")
	ErrNoSpace  = errors.New("サーバーの空き容量が足りません")
)

type Store struct {
	root *os.Root
	dir  string
	// Free は空き容量を返す。テストで差し替える。
	Free func() (uint64, error)
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{root: root, dir: dir}
	s.Free = s.statfs
	for _, d := range []string{"documents", "drafts", "tmp"} {
		if err := root.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) Close() error { return s.root.Close() }

func (s *Store) statfs() (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// CleanTemp は前回の異常終了で残った受信中のファイルを消す。起動時に1回だけ呼ぶ。
func (s *Store) CleanTemp() error {
	entries, err := fs.ReadDir(s.root.FS(), "tmp")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := s.root.RemoveAll("tmp/" + e.Name()); err != nil {
			return err
		}
	}
	return nil
}

func noSpace(err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return ErrNoSpace
	}
	return err
}

// Upload は受け取りが済み、まだどこにも結び付いていないファイル。
type Upload struct {
	Path   string
	Size   int64
	SHA256 string
}

// Receive は r を一時ファイルへ流し込みながら、大きさとPDFの形とハッシュを調べる。
// 全体をメモリに載せることはない。失敗したら一時ファイルは残さない。
func (s *Store) Receive(r io.Reader, max int64) (_ *Upload, err error) {
	name := "tmp/" + rand.Text() + ".pdf"
	f, err := s.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
	if err != nil {
		return nil, noSpace(err)
	}
	defer func() {
		if err != nil {
			f.Close()
			s.root.Remove(name)
			err = noSpace(err)
		}
	}()

	h := sha256.New()
	buf := make([]byte, 64<<10)
	var size int64
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			if size == 0 && !bytes.HasPrefix(buf[:n], []byte("%PDF-")) {
				return nil, ErrNotPDF
			}
			if size += int64(n); size > max {
				return nil, ErrTooLarge
			}
			h.Write(buf[:n])
			if _, err := f.Write(buf[:n]); err != nil {
				return nil, err
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	if size == 0 {
		return nil, ErrNotPDF
	}
	// 末尾の %%EOF がなければ、途中で切れたファイルとみなす。
	tail := buf[:min(size, 2048)]
	if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil {
		return nil, err
	}
	if !bytes.Contains(tail, []byte("%%EOF")) {
		return nil, ErrNotPDF
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return &Upload{Path: name, Size: size, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// KeepDraft は受け取ったファイルを下書き置き場へ移す。
func (s *Store) KeepDraft(u *Upload) (string, error) {
	dst := "drafts/" + rand.Text() + ".pdf"
	if err := s.root.Rename(u.Path, dst); err != nil {
		return "", noSpace(err)
	}
	return dst, s.syncDir("drafts")
}

// LinkDraft は公開済みのPDFを改訂の下書きでも使えるようにする。
// どちらの側も中身を書き換えないので、ハードリンクで済む。
func (s *Store) LinkDraft(src string) (string, error) {
	dst := "drafts/" + rand.Text() + ".pdf"
	if err := s.root.Link(src, dst); err != nil {
		return "", noSpace(err)
	}
	return dst, s.syncDir("drafts")
}

func versionDir(id ident.ID) string {
	return fmt.Sprintf("documents/%04d/%05d/v%d", id.Year, id.Seq, id.Version)
}

// DocumentPath は公開済みPDFの置き場所。
func DocumentPath(id ident.ID) string { return versionDir(id) + "/" + id.String() + ".pdf" }

// Taken は、その文書IDのディレクトリがすでにあるかを返す。
// DBにない番号でもファイルがあれば発行済みの可能性があるため、採番で飛ばす。
func (s *Store) Taken(id ident.ID) (bool, error) {
	_, err := s.root.Lstat(path.Dir(versionDir(id)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// PlaceVersion は下書きのPDFを公開版の場所に置き、書誌情報の控えを添える。
// 下書き側のファイルはそのまま残るので、DBの確定に失敗しても元に戻せる。
func (s *Store) PlaceVersion(src string, id ident.ID, sidecar []byte) (_ string, err error) {
	dir := versionDir(id)
	if _, err := s.root.Lstat(dir); err == nil {
		// DBにない版のディレクトリは、確定前に落ちた公開の残り。消さずに脇へよける。
		aside := fmt.Sprintf("%s.orphan-%s", dir, time.Now().UTC().Format("20060102T150405.000000000"))
		if err := s.root.Rename(dir, aside); err != nil {
			return "", err
		}
	}
	if err := s.root.MkdirAll(dir, 0o750); err != nil {
		return "", noSpace(err)
	}
	defer func() {
		if err != nil {
			s.root.RemoveAll(dir)
			err = noSpace(err)
		}
	}()
	pdf := DocumentPath(id)
	if err := s.root.Link(src, pdf); err != nil {
		return "", err
	}
	if err := s.writeSynced(strings.TrimSuffix(pdf, ".pdf")+".json", sidecar); err != nil {
		return "", err
	}
	for _, d := range []string{dir, path.Dir(dir), path.Dir(path.Dir(dir)), "documents"} {
		if err := s.syncDir(d); err != nil {
			return "", err
		}
	}
	return pdf, nil
}

// UndoPlace は、DBの確定に失敗した公開版のファイルを取り除く。
func (s *Store) UndoPlace(id ident.ID) error {
	dir := versionDir(id)
	err := s.root.RemoveAll(dir)
	s.root.Remove(path.Dir(dir)) // 空のときだけ消える
	return err
}

func (s *Store) writeSynced(name string, data []byte) error {
	f, err := s.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

func (s *Store) syncDir(name string) error {
	d, err := s.root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (s *Store) Open(name string) (*os.File, error) { return s.root.Open(name) }

// Remove は下書きか一時ファイルを消す。公開済みの文書は消せない。
func (s *Store) Remove(name string) error {
	if !strings.HasPrefix(name, "drafts/") && !strings.HasPrefix(name, "tmp/") {
		return fmt.Errorf("消せない場所です: %s", name)
	}
	err := s.root.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Sum は保存済みファイルの大きさとSHA-256を計算し直す。
func (s *Store) Sum(name string) (int64, string, error) {
	f, err := s.root.Open(name)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyBuffer(struct{ io.Writer }{h}, f, make([]byte, 64<<10))
	return n, hex.EncodeToString(h.Sum(nil)), err
}

// Walk は documents と drafts の下にある全ファイルを順に渡す。
func (s *Store) Walk(fn func(name string) error) error {
	for _, top := range []string{"documents", "drafts"} {
		err := fs.WalkDir(s.root.FS(), top, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			return fn(p)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Dir は保存先の絶対パス。
func (s *Store) Dir() string { return filepath.Clean(s.dir) }
