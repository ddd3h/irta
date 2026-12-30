package files

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ddd3h/irta/internal/ident"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tmpCount(t *testing.T, s *Store) int {
	t.Helper()
	e, err := os.ReadDir(s.Dir() + "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	return len(e)
}

type broken struct{ r io.Reader }

func (b broken) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		err = errors.New("connection reset")
	}
	return n, err
}

func TestReceiveRejectsAndCleansUp(t *testing.T) {
	s := open(t)
	valid := "%PDF-1.7\nbody\n%%EOF\n"
	cases := map[string]struct {
		r    io.Reader
		max  int64
		want error
	}{
		"空":          {strings.NewReader(""), 100, ErrNotPDF},
		"HTML":       {strings.NewReader("<html>%%EOF"), 100, ErrNotPDF},
		"途中で切れたPDF":  {strings.NewReader("%PDF-1.7\nbody"), 100, ErrNotPDF},
		"上限を1バイト超える": {strings.NewReader(valid), int64(len(valid)) - 1, ErrTooLarge},
		"通信が切れる":     {broken{strings.NewReader(valid)}, 100, nil},
	}
	for name, c := range cases {
		_, err := s.Receive(c.r, c.max)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := tmpCount(t, s); n != 0 {
		t.Errorf("一時ファイルが%d個残っている", n)
	}
	if up, err := s.Receive(strings.NewReader(valid), int64(len(valid))); err != nil || up.Size != int64(len(valid)) || len(up.SHA256) != 64 {
		t.Errorf("正しいPDF: %+v %v", up, err)
	}
	if err := s.CleanTemp(); err != nil || tmpCount(t, s) != 0 {
		t.Errorf("CleanTemp: %v", err)
	}
}

// 200MBを受け取っても、確保するメモリは一定の範囲に収まる。
func TestReceiveDoesNotBuffer(t *testing.T) {
	s := open(t)
	const size = 200 << 20
	r := io.MultiReader(strings.NewReader("%PDF-1.7\n"), io.LimitReader(zeros{}, size), strings.NewReader("%%EOF"))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	up, err := s.Receive(r, size+100)
	runtime.ReadMemStats(&after)
	if err != nil || up.Size < size {
		t.Fatal(up, err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
		t.Errorf("受信中に%dバイトを確保した", alloc)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestPathsStayInside(t *testing.T) {
	s := open(t)
	secret := s.Dir() + "/../secret.txt"
	os.WriteFile(secret, []byte("x"), 0o600)
	defer os.Remove(secret)
	os.Symlink(secret, s.Dir()+"/documents/link.pdf")
	for _, p := range []string{"../secret.txt", "documents/../../secret.txt", "/etc/passwd", "documents/link.pdf"} {
		if f, err := s.Open(p); err == nil {
			f.Close()
			t.Errorf("保存先の外を開けた: %s", p)
		}
	}
	if err := s.Remove("documents/2026/00001/v1/2026.00001v1.pdf"); err == nil {
		t.Error("公開済みの文書を消せる")
	}
}

func TestPlaceVersionKeepsOrphans(t *testing.T) {
	s := open(t)
	up, err := s.Receive(bytes.NewReader([]byte("%PDF-1.7\n%%EOF")), 100)
	if err != nil {
		t.Fatal(err)
	}
	src, err := s.KeepDraft(up)
	if err != nil {
		t.Fatal(err)
	}
	id := ident.ID{Year: 2026, Seq: 1, Version: 1}
	if _, err := s.PlaceVersion(src, id, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PlaceVersion(src, id, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	e, _ := os.ReadDir(s.Dir() + "/documents/2026/00001")
	if len(e) != 2 {
		t.Errorf("残骸を脇へよけていない: %v", e)
	}
}
