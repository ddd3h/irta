// Package notify はMattermostのIncoming Webhookへ、公開・改訂・取り下げを知らせる。
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/store"
)

const (
	maxAttempts = 3
	giveUpAfter = 24 * time.Hour
)

// Sender はDBに積まれた通知を1件ずつ送る。待っている間は何も処理しない。
type Sender struct {
	db      *store.Store
	webhook string
	baseURL string
	client  *http.Client
	wake    chan struct{}
	Backoff []time.Duration
}

func New(db *store.Store, webhook, baseURL string, timeout time.Duration) *Sender {
	return &Sender{
		db: db, webhook: webhook, baseURL: baseURL,
		client: &http.Client{
			Timeout:   timeout,
			Transport: &http.Transport{MaxIdleConns: 1, IdleConnTimeout: 10 * time.Second, Proxy: nil},
			// 転送先を信用しない。Webhookの本文が別の場所へ送られるのを防ぐ。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		wake:    make(chan struct{}, 1),
		Backoff: []time.Duration{10 * time.Second, time.Minute},
	}
}

// Wake は送るものがあると知らせる。呼び出し側を待たせない。
func (s *Sender) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run は ctx が終わるまで通知を送り続ける。
func (s *Sender) Run(ctx context.Context) {
	for {
		s.flush(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
	}
}

func (s *Sender) flush(ctx context.Context) {
	list, err := s.db.PendingNotifications(ctx, time.Now().Add(-giveUpAfter))
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("通知の一覧を読めません", "err", err)
		}
		return
	}
	for _, n := range list {
		s.deliver(ctx, n)
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Sender) deliver(ctx context.Context, n store.Notification) {
	for attempt := n.Attempts + 1; ; attempt++ {
		state, detail := "sent", ""
		retry, err := s.send(ctx, n)
		switch {
		case ctx.Err() != nil:
			return // 停止中。送信待ちのまま残し、次の起動で送る
		case errors.Is(err, errSkip):
			state = "skipped"
		case err != nil && retry && attempt < maxAttempts:
			state, detail = "pending", err.Error()
		case err != nil:
			state, detail = "failed", err.Error()
			slog.Warn("Mattermostへの通知に失敗しました", "id", n.FullID, "event", n.Event, "err", err)
		}
		if err := s.db.MarkNotification(ctx, n.ID, state, attempt, detail); err != nil {
			slog.Error("通知の状態を保存できません", "err", err)
			return
		}
		if state != "pending" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Backoff[min(attempt-1, len(s.Backoff)-1)]):
		}
	}
}

var errSkip = errors.New("通知の対象外")

func (s *Sender) send(ctx context.Context, n store.Notification) (retry bool, err error) {
	p, v, err := s.db.PaperOfVersion(ctx, n.VersionID)
	if err != nil {
		return false, err
	}
	// 送る時点の公開範囲で判断する。限定公開の文書は、チャンネルの参加者が
	// 閲覧できるとは限らないので、題名も含めて一切送らない。
	if p.Visibility != store.VisibilityInternal || (p.Withdrawn() && n.Event != "withdrawn") || (!p.Withdrawn() && n.Event == "withdrawn") {
		return false, errSkip
	}
	body, err := json.Marshal(map[string]string{"text": Message(s.baseURL, n.Event, p, v)})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhook, bytes.NewReader(body))
	if err != nil {
		return false, hideURL(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return true, hideURL(err)
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	if res.StatusCode != http.StatusOK {
		return res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests, fmt.Errorf("MattermostがHTTP %dを返しました", res.StatusCode)
	}
	return false, nil
}

// hideURL は、Go標準のエラー文に入るWebhook URL（それ自体が秘密情報）を取り除く。
func hideURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return errors.New("Mattermostへの接続が時間切れになりました")
		}
		err = ue.Err
	}
	return fmt.Errorf("Mattermostへ接続できません: %w", err)
}

var headings = map[string]string{"new": "📄 新規プレプリント", "revised": "🔁 改訂版", "withdrawn": "⚠️ 取り下げ"}

// Message は通知の本文をMarkdownで作る。
func Message(baseURL, event string, p *store.Paper, v *store.Version) string {
	id := fmt.Sprintf("%sv%d", p.PublicID, v.No)
	abs := baseURL + "/abs/" + id
	var names, fields []string
	for i, a := range v.Authors {
		if i == 10 {
			names = append(names, fmt.Sprintf("ほか%d名", len(v.Authors)-i))
			break
		}
		names = append(names, escape(a.Name))
	}
	for _, f := range v.Fields {
		fields = append(fields, escape(f.Name))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#### %s\n**[%s](%s) %s**\n\n著者：%s\n分類：%s\n", headings[event], id, abs, escape(v.Title), strings.Join(names, "、"), escape(v.Category.Name))
	if len(fields) > 0 {
		fmt.Fprintf(&b, "分野：%s\n", strings.Join(fields, "、"))
	}
	switch event {
	case "withdrawn":
		fmt.Fprintf(&b, "\n理由：%s\n\n[文書詳細](%s)", escape(shorten(p.WithdrawnReason, 200)), abs)
		return b.String()
	case "revised":
		if v.RevisionNote != "" {
			fmt.Fprintf(&b, "\n改訂内容：%s\n", escape(shorten(v.RevisionNote, 200)))
		}
	}
	if v.Abstract != "" {
		fmt.Fprintf(&b, "\n概要：%s\n", escape(shorten(v.Abstract, 200)))
	}
	fmt.Fprintf(&b, "\n[文書詳細](%s)　[PDF](%s/pdf/%s)", abs, baseURL, id)
	return b.String()
}

func shorten(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

var escaper = strings.NewReplacer(
	`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "(", `\(`, ")", `\)`, "#", `\#`, "|", `\|`, "~", `\~`,
	"<", `\<`, ">", `\>`, "!", `\!`, "\n", " ",
	// 題名に @all や @channel があっても、チャンネル全員を呼び出さない。
	"@", "@\u200b",
)

func escape(s string) string { return escaper.Replace(s) }
