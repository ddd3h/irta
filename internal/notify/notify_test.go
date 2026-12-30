package notify

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddd3h/irta/internal/archive"
	"github.com/ddd3h/irta/internal/devdata"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
)

type hook struct {
	mu     sync.Mutex
	status []int // 順に返す状態。尽きたら200
	delay  time.Duration
	got    []string
}

func (h *hook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	time.Sleep(h.delay)
	var m map[string]string
	json.NewDecoder(r.Body).Decode(&m)
	h.mu.Lock()
	defer h.mu.Unlock()
	code := http.StatusOK
	if len(h.status) > 0 {
		code, h.status = h.status[0], h.status[1:]
	}
	if code == http.StatusOK {
		h.got = append(h.got, m["text"])
	}
	if code == http.StatusFound {
		w.Header().Set("Location", "/elsewhere")
	}
	w.WriteHeader(code)
}

func (h *hook) texts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

type env struct {
	*testing.T
	lib *library.Library
	u   *store.User
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	fs, err := files.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), archive.DatabasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); fs.Close() })
	e := &env{t, library.New(db, fs, time.UTC), &store.User{Username: "yamada", DisplayName: "山田", Role: "admin", State: "active"}}
	if err := db.Write(t.Context(), func(tx *sql.Tx) error { return store.CreateUser(t.Context(), tx, e.u) }); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) publish(title, visibility string) int64 {
	e.Helper()
	id, err := e.lib.NewDraft(e.Context(), e.u)
	if err != nil {
		e.Fatal(err)
	}
	in := &store.DraftInput{Title: title, Abstract: "概要", Lang: "ja", CategoryID: 2, Authors: []store.Author{{Name: "山田 太郎"}, {Name: "鈴木 花子"}}, FieldIDs: []int64{3}, Visibility: visibility}
	if err := devdata.PublishWith(e.Context(), e.lib, e.u, id, in, devdata.PDF("x", "", 0)); err != nil {
		e.Fatal(err)
	}
	return id
}

// run は送るものがなくなるまで送信係を動かす。
func (e *env) run(s *Sender) {
	e.Helper()
	ctx, cancel := context.WithCancel(e.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, _ := e.lib.DB.PendingNotifications(e.Context(), time.Time{}); len(p) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func sender(e *env, url string) *Sender {
	s := New(e.lib.DB, url, "https://irta.example.com", 300*time.Millisecond)
	s.Backoff = []time.Duration{time.Millisecond}
	return s
}

func TestEvents(t *testing.T) {
	e := setup(t)
	h := &hook{}
	ts := httptest.NewServer(h)
	defer ts.Close()
	id := e.publish("キャッシュ @all [罠](https://evil.example) の比較", store.VisibilityInternal)
	e.publish("限定公開の題名", store.VisibilityRestricted)
	e.lib.NewDraft(t.Context(), e.u) // 下書きは通知しない
	e.run(sender(e, ts.URL))
	_, v, _ := e.lib.DB.PaperOfVersion(t.Context(), id)
	if err := e.lib.Withdraw(t.Context(), e.u, v.PaperID, "誤りのため", ""); err != nil {
		t.Fatal(err)
	}
	e.run(sender(e, ts.URL))
	got := h.texts()
	if len(got) != 2 {
		t.Fatalf("通知 %d件: %q", len(got), got)
	}
	for _, want := range []string{"新規プレプリント", "v1](https://irta.example.com/abs/", "山田 太郎、鈴木 花子", "分類：技術報告", "分野：分散システム", "概要：概要", "/pdf/"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("%q がない:\n%s", want, got[0])
		}
	}
	if strings.Contains(got[0], "@all") || strings.Contains(got[0], "](https://evil") {
		t.Errorf("呼び出しや偽のリンクが効いてしまう:\n%s", got[0])
	}
	if !strings.Contains(got[1], "取り下げ") || !strings.Contains(got[1], "誤りのため") || strings.Contains(got[1], "/pdf/") {
		t.Errorf("取り下げの通知:\n%s", got[1])
	}
	if strings.Contains(strings.Join(got, ""), "限定公開") {
		t.Error("限定公開の文書を通知した")
	}
}

func TestRetryAndFailure(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	const secret = "/hooks/himitsu-key"
	state := func(e *env) (string, string) {
		t.Helper()
		f, err := e.lib.DB.FailedNotifications(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(f) == 0 {
			return "ok", ""
		}
		return f[0].State, f[0].LastError
	}
	cases := []struct {
		name  string
		h     *hook
		close bool
		sent  int
		state string
	}{
		{"一時的な失敗は送り直す", &hook{status: []int{500, 503}}, false, 1, "ok"},
		{"続けて失敗したらあきらめる", &hook{status: []int{500, 500, 500, 500}}, false, 0, "failed"},
		{"拒否は送り直さない", &hook{status: []int{403}}, false, 0, "failed"},
		{"転送には従わない", &hook{status: []int{302}}, false, 0, "failed"},
		{"応答が遅い", &hook{delay: 500 * time.Millisecond}, false, 0, "failed"},
		{"つながらない", &hook{}, true, 0, "failed"},
	}
	for _, c := range cases {
		e := setup(t)
		ts := httptest.NewServer(c.h)
		if c.close {
			ts.Close()
		}
		e.publish("題名", store.VisibilityInternal) // 通知の成否に関係なく公開は成功する
		e.run(sender(e, ts.URL+secret))
		st, msg := state(e)
		if st != c.state || (c.h.delay == 0 && len(c.h.texts()) != c.sent) {
			t.Errorf("%s: state=%s sent=%d msg=%q", c.name, st, len(c.h.texts()), msg)
		}
		if strings.Contains(msg, "himitsu") {
			t.Errorf("%s: 記録にWebhook URLが入った: %s", c.name, msg)
		}
		if !c.close {
			ts.Close()
		}
	}
	if strings.Contains(logs.String(), "himitsu") {
		t.Errorf("ログにWebhook URLが出た: %s", logs.String())
	}
}
