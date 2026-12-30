// Package archive はバックアップ、復元、DBとファイルの突き合わせを受け持つ。
//
// バックアップ先の構成:
//
//	files/documents/...            公開済みのPDFと控え（書き換わらないので、増えた分だけをコピーする）
//	files/drafts/...               下書きのPDF
//	snapshots/<日時>/papers.db     その時点のDB
//	snapshots/<日時>/manifest.json そのDBに対応するファイルの一覧とSHA-256
package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/ident"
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
	// コピーしている間に差し替えや削除があった下書き。公開済みの文書がここに入ることはない。
	SkippedDrafts []string `json:"skipped_drafts,omitempty"`
}

// DatabasePath はデータディレクトリの中のDBの場所。
func DatabasePath(dataDir string) string { return filepath.Join(dataDir, "database", "papers.db") }

type Result struct {
	Snapshot string
	Files    int
	Copied   int
	Checked  int
	Removed  int
	Skipped  int
	SetAside []string // 記録と中身が違ったため、名前を変えて残した以前のコピー
}

// Backup は稼働中のデータの整合が取れたコピーを dest に作る。keep は残す世代数。
//
// 公開済みのファイルは全世代で1つのコピーを共有するため、コピーが壊れると全世代に響く。
// そこで以前のコピーも読み直してハッシュを確かめる。毎回すべてを読むと重いので、1週間で一巡する。
// full なら、その回ですべて確かめる。
func Backup(ctx context.Context, db *store.Store, fsys *files.Store, dest string, keep int, full bool) (*Result, error) {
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

	// 世代の名前は秒単位。続けて実行されたときは、次の秒を待つ。
	var now time.Time
	var name, final string
	for {
		now = time.Now().UTC()
		name = now.Format("20060102T150405Z")
		final = filepath.Join(dest, "snapshots", name)
		if _, err := os.Lstat(final); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	partial := final + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return nil, err
	}
	if err := os.Mkdir(partial, 0o750); err != nil {
		return nil, err
	}
	defer os.RemoveAll(partial)

	// 先にDBのコピーを確定させ、そのDBが指すファイルを後から集める。
	// 公開済みのファイルは消えも変わりもしないので、必ず対応がそろう。
	dbCopy := filepath.Join(partial, "papers.db")
	if err := db.Snapshot(ctx, dbCopy); err != nil {
		return nil, fmt.Errorf("DBのコピーを作れません: %w", err)
	}
	snap, err := store.OpenReadOnly(dbCopy)
	if err != nil {
		return nil, err
	}
	defer snap.Close()

	m := Manifest{Schema: manifestSchema, CreatedAt: now}
	res := &Result{Snapshot: name}
	mir := &mirror{fsys: fsys, root: filepath.Join(dest, "files"), stamp: name, res: res, full: full, day: uint32(now.Unix()/86400) % 7, last: map[string]string{}}
	if names, err := Snapshots(dest); err != nil {
		return nil, err
	} else if len(names) > 0 {
		prev, err := readManifest(dest, names[len(names)-1])
		if err != nil {
			return nil, err
		}
		for _, f := range prev.Files {
			mir.last[f.Path] = f.SHA256
		}
	}
	err = snap.FileRecords(ctx, func(f store.FileRecord) error {
		copied, err := mir.copyIn(f.Path, f.Size, f.SHA256)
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
		if _, err := mir.copyIn(side, size, sum); err != nil {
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

// mirror はバックアップ先の files/ の下を、データディレクトリに合わせる。
type mirror struct {
	fsys  *files.Store
	root  string
	stamp string
	res   *Result
	full  bool
	day   uint32
	last  map[string]string // 前回の一覧にあるファイルのSHA-256
}

// copyIn はデータディレクトリのファイルをコピーする。コピーしながらハッシュを確かめ、記録と違えば失敗にする。
// 以前のコピーの中身が違うときは、壊れたのか別の文書なのかを機械では決められないため、名前を変えて残す。
func (m *mirror) copyIn(name string, size int64, sum string) (bool, error) {
	dst := filepath.Join(m.root, filepath.FromSlash(name))
	st, err := os.Stat(dst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err == nil {
		same := st.Size() == size
		if same && (m.full || m.last[name] != sum || crc32.ChecksumIEEE([]byte(name))%7 == m.day) {
			_, got, err := sumFile(dst)
			if err != nil {
				return false, err
			}
			same = got == sum
			m.res.Checked++
		}
		if same {
			return false, nil
		}
	}
	src, openErr := m.fsys.Open(name)
	if openErr != nil {
		return false, openErr
	}
	defer src.Close()
	if err == nil {
		aside := dst + ".differs-" + m.stamp
		if err := os.Rename(dst, aside); err != nil {
			return false, err
		}
		m.res.SetAside = append(m.res.SetAside, aside)
	}
	return true, copyChecked(src, dst, size, sum)
}

// errDamaged は、ファイルの中身が記録と違うことを表す。
var errDamaged = errors.New("記録されたSHA-256と一致しません。ファイルが壊れている可能性があります")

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
		return errDamaged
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

// Restored は復元の結果。
type Restored struct {
	Manifest *Manifest
	Bad      []string    // コピーがない、または壊れていて戻せなかったファイル
	LastSeq  map[int]int // コピーに残っている、年ごとの最後の通し番号
}

// Restore はバックアップを空のディレクトリに戻し、全ファイルのハッシュを確かめる。
// 一部のコピーが壊れていても、残りとDBは戻し、戻せなかったものを Bad で知らせる。
func Restore(ctx context.Context, src, name, dataDir string) (*Restored, error) {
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
	res := &Restored{Manifest: m}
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
		if err := put(filepath.Join(src, "files", filepath.FromSlash(e.Path)), filepath.Join(dataDir, filepath.FromSlash(e.Path)), e); errors.Is(err, errDamaged) || errors.Is(err, fs.ErrNotExist) {
			res.Bad = append(res.Bad, e.Path)
		} else if err != nil {
			return nil, err
		}
	}
	// DBは最後に置く。途中で失敗したら、DBがないので不完全だと分かる。
	db := DatabasePath(dataDir)
	if err := put(filepath.Join(src, "snapshots", name, "papers.db"), db, m.Database); err != nil {
		return nil, err
	}
	if err := os.Chmod(db, 0o600); err != nil {
		return nil, err
	}
	return res, advance(ctx, src, db, res)
}

// advance は、戻したDBの採番を、コピーに残っている最後の番号より先へ進める。
// 古い世代を戻すと採番も巻き戻り、その後に発行したIDをもう一度発行してしまうため。
func advance(ctx context.Context, src, dbPath string, res *Restored) error {
	res.LastSeq = map[int]int{}
	dirs, err := filepath.Glob(filepath.Join(src, "files", "documents", "[0-9][0-9][0-9][0-9]", "*"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if id, ok := ident.Parse(filepath.Base(filepath.Dir(d)) + "." + filepath.Base(d)); ok {
			res.LastSeq[id.Year] = max(res.LastSeq[id.Year], id.Seq)
		}
	}
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	return errors.Join(db.Write(ctx, func(tx *sql.Tx) error {
		for year, seq := range res.LastSeq {
			if err := store.AdvanceSeq(ctx, tx, year, seq); err != nil {
				return err
			}
		}
		return nil
	}), db.Close())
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
