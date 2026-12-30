// Package archive はバックアップ、復元、DBとファイルの突き合わせを受け持つ。
//
// バックアップ先の構成:
//
//	files/documents/...            公開済みのPDFと控え（書き換わらないので、増えた分だけを写す）
//	files/drafts/...               下書きのPDF
//	snapshots/<日時>/papers.db     その時点のDB
//	snapshots/<日時>/manifest.json そのDBに対応するファイルの一覧とSHA-256
package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/store"
)

const manifestSchema = "irta-backup-1"

type Entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Schema    string    `json:"schema"`
	CreatedAt time.Time `json:"created_at"`
	Database  Entry     `json:"database"`
	Files     []Entry   `json:"files"`
	// 写している間に差し替えや削除があった下書き。公開済みの文書がここに入ることはない。
	SkippedDrafts []string `json:"skipped_drafts,omitempty"`
}

// DatabasePath はデータディレクトリの中のDBの場所。
func DatabasePath(dataDir string) string { return filepath.Join(dataDir, "database", "papers.db") }

type Result struct {
	Snapshot string
	Files    int
	Copied   int
	Removed  int
	Skipped  int
}

// Backup は稼働中のデータの整合が取れた写しを dest に作る。keep は残す世代数。
func Backup(ctx context.Context, db *store.Store, fsys *files.Store, dest string, keep int) (*Result, error) {
	dest, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(fsys.Dir(), dest); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return nil, errors.New("バックアップ先には、データディレクトリの外を指定してください")
	}
	if err := os.MkdirAll(filepath.Join(dest, "snapshots"), 0o750); err != nil {
		return nil, err
	}
	unlock, err := lock(filepath.Join(dest, ".lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()

	now := time.Now().UTC()
	name := now.Format("20060102T150405Z")
	final := filepath.Join(dest, "snapshots", name)
	partial := final + ".partial"
	if _, err := os.Lstat(final); err == nil {
		return nil, fmt.Errorf("同じ時刻のバックアップがあります: %s", name)
	}
	if err := os.RemoveAll(partial); err != nil {
		return nil, err
	}
	if err := os.Mkdir(partial, 0o750); err != nil {
		return nil, err
	}
	defer os.RemoveAll(partial)

	// 先にDBの写しを確定させ、そのDBが指すファイルを後から集める。
	// 公開済みのファイルは消えも変わりもしないので、必ず対応がそろう。
	dbCopy := filepath.Join(partial, "papers.db")
	if err := db.Snapshot(ctx, dbCopy); err != nil {
		return nil, fmt.Errorf("DBの写しを作れません: %w", err)
	}
	snap, err := store.OpenReadOnly(dbCopy)
	if err != nil {
		return nil, err
	}
	defer snap.Close()

	m := Manifest{Schema: manifestSchema, CreatedAt: now}
	res := &Result{Snapshot: name}
	root := filepath.Join(dest, "files")
	err = snap.FileRecords(ctx, func(f store.FileRecord) error {
		copied, err := copyIn(fsys, f.Path, root, f.Size, f.SHA256)
		if f.No == 0 && errors.Is(err, fs.ErrNotExist) {
			m.SkippedDrafts = append(m.SkippedDrafts, f.Path)
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		if copied {
			res.Copied++
		}
		m.Files = append(m.Files, Entry{f.Path, f.Size, f.SHA256})
		if f.No == 0 {
			return nil
		}
		side := strings.TrimSuffix(f.Path, ".pdf") + ".json"
		size, sum, err := fsys.Sum(side)
		if err != nil {
			return fmt.Errorf("%s: %w", side, err)
		}
		if _, err := copyIn(fsys, side, root, size, sum); err != nil {
			return fmt.Errorf("%s: %w", side, err)
		}
		m.Files = append(m.Files, Entry{side, size, sum})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if m.Database.Size, m.Database.SHA256, err = sumFile(dbCopy); err != nil {
		return nil, err
	}
	m.Database.Path = "papers.db"
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeSynced(filepath.Join(partial, "manifest.json"), b); err != nil {
		return nil, err
	}
	if err := os.Rename(partial, final); err != nil {
		return nil, err
	}
	if err := syncDir(filepath.Dir(final)); err != nil {
		return nil, err
	}
	res.Files, res.Skipped = len(m.Files), len(m.SkippedDrafts)
	res.Removed, err = prune(dest, keep)
	return res, err
}

func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("別のバックアップが実行中です")
	}
	return func() { f.Close() }, nil
}

// copyIn はデータディレクトリのファイルを root の下へ写す。写しながらハッシュを確かめ、
// 記録と違えば失敗にする。壊れたファイルで正しい写しを上書きすることはない。
func copyIn(fsys *files.Store, name, root string, size int64, sum string) (bool, error) {
	dst := filepath.Join(root, filepath.FromSlash(name))
	if st, err := os.Stat(dst); err == nil && st.Size() == size {
		return false, nil
	}
	src, err := fsys.Open(name)
	if err != nil {
		return false, err
	}
	defer src.Close()
	return true, copyChecked(src, dst, size, sum)
}

func copyChecked(src io.Reader, dst string, size int64, sum string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	tmp := dst + ".partial"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	h := sha256.New()
	n, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(out, h)}, struct{ io.Reader }{src}, make([]byte, 64<<10))
	if err := errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sum {
		return errors.New("記録されたSHA-256と一致しません。ファイルが壊れている可能性があります")
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dst))
}

func sumFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Sync(), f.Close())
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// Snapshots は使えるバックアップの名前を古い順に返す。
func Snapshots(dest string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dest, "snapshots"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasSuffix(e.Name(), ".partial") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func readManifest(dest, name string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dest, "snapshots", name, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Schema != manifestSchema {
		return nil, fmt.Errorf("%s: 知らない形式のバックアップです: %q", name, m.Schema)
	}
	return &m, nil
}

// prune は古い世代のDBを消し、どの世代からも使われない下書きを片付ける。公開済みの文書は消さない。
func prune(dest string, keep int) (int, error) {
	names, err := Snapshots(dest)
	if err != nil || keep < 1 || len(names) <= keep {
		return 0, err
	}
	old := names[:len(names)-keep]
	used := map[string]bool{}
	for _, n := range names[len(names)-keep:] {
		m, err := readManifest(dest, n)
		if err != nil {
			return 0, err
		}
		for _, f := range m.Files {
			used[f.Path] = true
		}
	}
	for _, n := range old {
		if err := os.RemoveAll(filepath.Join(dest, "snapshots", n)); err != nil {
			return 0, err
		}
	}
	drafts, err := os.ReadDir(filepath.Join(dest, "files", "drafts"))
	if errors.Is(err, fs.ErrNotExist) {
		return len(old), nil
	}
	if err != nil {
		return len(old), err
	}
	for _, d := range drafts {
		if !used["drafts/"+d.Name()] {
			if err := os.Remove(filepath.Join(dest, "files", "drafts", d.Name())); err != nil {
				return len(old), err
			}
		}
	}
	return len(old), nil
}

// Restore はバックアップを空のディレクトリに戻し、全ファイルのハッシュを確かめる。
func Restore(ctx context.Context, src, name, dataDir string) (*Manifest, error) {
	if name == "" {
		names, err := Snapshots(src)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, errors.New("バックアップが見つかりません")
		}
		name = names[len(names)-1]
	}
	if filepath.Base(name) != name {
		return nil, errors.New("バックアップの名前が正しくありません")
	}
	if entries, err := os.ReadDir(dataDir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("%s は空ではありません。いまのデータを消さないよう、空のディレクトリにだけ戻します", dataDir)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	m, err := readManifest(src, name)
	if err != nil {
		return nil, err
	}
	put := func(from, to string, e Entry) error {
		f, err := os.Open(from)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := copyChecked(f, to, e.Size, e.SHA256); err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		return nil
	}
	for _, e := range m.Files {
		if !filepath.IsLocal(filepath.FromSlash(e.Path)) {
			return nil, fmt.Errorf("一覧に不正なパスがあります: %q", e.Path)
		}
		if err := put(filepath.Join(src, "files", filepath.FromSlash(e.Path)), filepath.Join(dataDir, filepath.FromSlash(e.Path)), e); err != nil {
			return nil, err
		}
	}
	// DBは最後に置く。途中で失敗したら、DBがないので不完全だと分かる。
	db := DatabasePath(dataDir)
	if err := put(filepath.Join(src, "snapshots", name, "papers.db"), db, m.Database); err != nil {
		return nil, err
	}
	return m, os.Chmod(db, 0o600)
}

// Verify はDBの記録とディスク上のファイルを突き合わせ、問題を fn に渡す。
// full なら全ファイルのSHA-256も計算し直す。
func Verify(ctx context.Context, db *store.Store, fsys *files.Store, full bool, fn func(problem string)) (checked int, err error) {
	for _, check := range []func(context.Context) ([]string, error){db.CheckIntegrity, db.CheckRecords} {
		msgs, err := check(ctx)
		if err != nil {
			return 0, err
		}
		for _, m := range msgs {
			fn("DB: " + m)
		}
	}
	known := map[string]bool{}
	err = db.FileRecords(ctx, func(f store.FileRecord) error {
		checked++
		label := f.Path
		if f.PublicID != "" && f.No > 0 {
			label = fmt.Sprintf("%sv%d (%s)", f.PublicID, f.No, f.Path)
		}
		known[f.Path] = true
		if f.No > 0 {
			side := strings.TrimSuffix(f.Path, ".pdf") + ".json"
			known[side] = true
			if g, err := fsys.Open(side); err != nil {
				fn("書誌情報の控えがない: " + side)
			} else {
				g.Close()
			}
		}
		g, err := fsys.Open(f.Path)
		if err != nil {
			fn("ファイルがない: " + label)
			return nil
		}
		st, err := g.Stat()
		g.Close()
		if err != nil {
			return err
		}
		if st.Size() != f.Size {
			fn(fmt.Sprintf("大きさが違う: %s（記録 %d、実際 %d）", label, f.Size, st.Size()))
			return nil
		}
		if full {
			_, sum, err := fsys.Sum(f.Path)
			if err != nil {
				return err
			}
			if sum != f.SHA256 {
				fn("SHA-256が違う: " + label)
			}
		}
		return nil
	})
	if err != nil {
		return checked, err
	}
	return checked, fsys.Walk(func(name string) error {
		if !known[name] {
			fn("DBに記録がないファイル: " + name)
		}
		return nil
	})
}
