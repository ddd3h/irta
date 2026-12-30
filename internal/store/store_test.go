package store

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// 表の形を変える更新と、DEPLOYMENT.md の「更新で戻せないとき」の手順を確かめる。
func TestMigrationAndManualRollback(t *testing.T) {
	// 今あるマイグレーションを「古い版」とし、次の番号を1つ足したものを「新しい版」とする。
	names, err := fs.Glob(embedded, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	old, updated, rewritten := fstest.MapFS{}, fstest.MapFS{}, fstest.MapFS{}
	for _, n := range names {
		b, err := embedded.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		old[n], updated[n] = &fstest.MapFile{Data: b}, &fstest.MapFile{Data: b}
		rewritten[n] = &fstest.MapFile{Data: append([]byte("-- 書き換え\n"), b...)}
	}
	next := fmt.Sprintf("%04d", len(names)+1)
	updated["migrations/"+next+"_note.sql"] = &fstest.MapFile{Data: []byte("ALTER TABLE users ADD COLUMN note TEXT NOT NULL DEFAULT ''")}
	defer func() { migrationFS = embedded }()
	path := filepath.Join(t.TempDir(), "database", "papers.db")
	open := func(p string) *Store {
		t.Helper()
		s, err := Open(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	migrationFS = old
	s := open(path)
	if err := s.Write(t.Context(), func(tx *sql.Tx) error {
		return CreateUser(t.Context(), tx, &User{Username: "yamada", DisplayName: "山田", Role: "admin", State: "active"})
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	migrationFS = updated
	open(path).Close()
	open(path).Close() // 二度目は何もしない
	before, _ := filepath.Glob(path + ".before-" + next + "-*")
	if len(before) != 1 {
		t.Fatalf("変更前のコピー: %v", before)
	}

	migrationFS = old
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "新しい版") {
		t.Errorf("新しいDBを古い版で開けた: %v", err)
	}
	b, err := os.ReadFile(before[0])
	if err != nil {
		t.Fatal(err)
	}
	back := filepath.Join(t.TempDir(), "papers.db")
	if err := os.WriteFile(back, b, 0o600); err != nil {
		t.Fatal(err)
	}
	s = open(back)
	defer s.Close()
	if u, err := s.UserByName(t.Context(), "yamada"); err != nil || !u.IsAdmin() {
		t.Errorf("戻したDBの利用者: %+v %v", u, err)
	}

	migrationFS = rewritten
	if _, err := Open(t.Context(), back); err == nil {
		t.Error("適用済みのマイグレーションの書き換えに気付かない")
	}
}
