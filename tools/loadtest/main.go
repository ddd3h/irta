// loadtest は隔離した開発環境で、場面ごとの応答時間とサーバーのメモリ・CPUを測る。
// 本番のサーバーに向けて実行してはいけない（localhost 以外は拒否する）。
//
//	go run ./tools/loadtest fill -config dev-data/local/.env -n 5000    文書を増やす（サーバー停止中に実行）
//	go run ./tools/loadtest run -base http://localhost:18090 -pid <PID>
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ddd3h/irta/internal/archive"
	"github.com/ddd3h/irta/internal/config"
	"github.com/ddd3h/irta/internal/devdata"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		log.Fatal("使い方: loadtest fill|run [オプション]")
	}
	var err error
	switch os.Args[1] {
	case "fill":
		err = fill(os.Args[2:])
	case "run":
		err = run(os.Args[2:])
	default:
		err = errors.New("fill か run を指定してください")
	}
	if err != nil {
		log.Fatal(err)
	}
}

var words = strings.Fields("分散 キャッシュ 検証 応答時間 整合性 学習 推定 評価 監視 障害 復旧 設計 比較 再現 測定 負荷 索引 検索 暗号 認証 圧縮 転送 遅延 予測 分類 異常 検知 最適化 並列 同期 replication latency benchmark index cache consensus")

func sentence(n int) string {
	var b strings.Builder
	for range n {
		b.WriteString(words[rand.IntN(len(words))])
		b.WriteString([]string{"の", "と", "を", "による", "に関する", "、"}[rand.IntN(6)])
	}
	return b.String()
}

func fill(args []string) error {
	fs := flag.NewFlagSet("fill", flag.ExitOnError)
	path, n := fs.String("config", "", "開発用の設定"), fs.Int("n", 5000, "増やす文書の数")
	fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	if cfg.SecureCookies() {
		return errors.New("開発用の設定（http://localhost）でだけ使えます")
	}
	ctx := context.Background()
	fsys, err := files.Open(cfg.Storage.DataDir)
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, archive.DatabasePath(cfg.Storage.DataDir))
	if err != nil {
		return err
	}
	defer db.Close()
	u, err := db.UserByName(ctx, "yamada")
	if err != nil {
		return err
	}
	lib := library.New(db, fsys, cfg.Site.Location)
	pdf := devdata.PDF("負荷試験", "", 0)
	start := time.Now()
	for i := range *n {
		id, err := lib.NewDraft(ctx, u)
		if err != nil {
			return err
		}
		in := &store.DraftInput{Title: sentence(4), Abstract: sentence(90), Lang: "ja", CategoryID: int64(1 + i%10), FieldIDs: []int64{int64(1 + i%9)},
			Tags: []string{words[i%len(words)]}, Authors: []store.Author{{Name: fmt.Sprintf("著者 %d", i%300)}, {Name: "山田 太郎", UserID: u.ID}}, Visibility: "internal"}
		if err := devdata.PublishWith(ctx, lib, u, id, in, pdf); err != nil {
			return err
		}
	}
	log.Printf("%d件を%.0f秒で追加しました", *n, time.Since(start).Seconds())
	return nil
}

type client struct {
	base string
	http *http.Client
}

func (c *client) send(method, path, ctype string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return c.http.Do(req)
}

func (c *client) get(path string) error {
	res, err := c.send("GET", path, "", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("GET %s: %d", path, res.StatusCode)
	}
	return nil
}

var revPattern = regexp.MustCompile(`name="rev" value="(\d+)"`)

// upload は下書きにPDFを付け、公開する。返り値は公開したページのパス。
func (c *client) upload(pdf []byte, publish bool) (string, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for k, v := range map[string]string{"title": "負荷試験の文書", "author_name": "負荷 試験", "category": "2", "visibility": "internal", "rev": "0"} {
			mw.WriteField(k, v)
		}
		f, _ := mw.CreateFormFile("pdf", "load.pdf")
		_, err := io.Copy(f, bytes.NewReader(pdf))
		mw.Close()
		pw.CloseWithError(err)
	}()
	res, err := c.send("POST", "/submit", mw.FormDataContentType(), pr)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	if res.StatusCode != 303 {
		return "", fmt.Errorf("POST /submit: %d", res.StatusCode)
	}
	draft := res.Header.Get("Location")
	if !publish {
		res, err := c.send("POST", draft+"/delete", "", nil)
		if err != nil {
			return "", err
		}
		return "", res.Body.Close()
	}
	res, err = c.send("GET", draft, "", nil)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := revPattern.FindSubmatch(b)
	if m == nil {
		return "", errors.New("公開ボタンがありません")
	}
	res, err = c.send("POST", draft+"/publish", "application/x-www-form-urlencoded", strings.NewReader("rev="+string(m[1])))
	if err != nil {
		return "", err
	}
	res.Body.Close()
	p, _, _ := strings.Cut(res.Header.Get("Location"), "?")
	return p, nil
}

type usage struct {
	rss, anon int64 // KB
	cpu       time.Duration
	cgroup    int64 // バイト。ページキャッシュを含む
}

func measure(pid int) usage {
	var u usage
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for l := range strings.Lines(string(b)) {
		f := strings.Fields(l)
		if len(f) > 1 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			switch f[0] {
			case "VmRSS:":
				u.rss = n
			case "RssAnon:":
				u.anon = n
			}
		}
	}
	b, _ = os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if _, rest, ok := strings.Cut(string(b), ") "); ok {
		f := strings.Fields(rest)
		ut, _ := strconv.Atoi(f[11])
		st, _ := strconv.Atoi(f[12])
		u.cpu = time.Duration(ut+st) * 10 * time.Millisecond
	}
	b, _ = os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if _, p, ok := strings.Cut(strings.TrimSpace(string(b)), "::"); ok {
		b, _ = os.ReadFile("/sys/fs/cgroup" + p + "/memory.current")
		u.cgroup, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	return u
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	base := fs.String("base", "http://localhost:18090", "開発用サーバー")
	pid := fs.Int("pid", 0, "サーバーのPID")
	password := fs.String("password", "irta-dev-password", "yamada のパスワード")
	secs := fs.Int("seconds", 6, "1場面あたりの秒数")
	mb := fs.Int("mb", 49, "PDFの大きさ")
	fs.Parse(args)
	u, err := url.Parse(*base)
	if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return errors.New("localhost の開発用サーバーにだけ実行できます")
	}
	jar, _ := cookiejar.New(nil)
	c := &client{*base, &http.Client{Jar: jar, Transport: &http.Transport{MaxIdleConnsPerHost: 64},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	// ログイン前の静かな状態を先に測る。
	time.Sleep(2 * time.Second)
	fmt.Printf("%-34s %8s %8s %8s %8s %8s %8s %8s\n", "場面", "回数", "中央値ms", "95%ms", "最大RSS", "うち匿名", "cgroup", "CPU%")
	phase(*pid, "アイドル（起動直後）", 0, *secs/2, nil)
	res, err := c.send("POST", "/login", "application/x-www-form-urlencoded", strings.NewReader(url.Values{"username": {"yamada"}, "password": {*password}}.Encode()))
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 303 {
		return fmt.Errorf("ログインできません: %d", res.StatusCode)
	}
	pdf := devdata.PDF("大きいPDF", "", *mb<<20)
	big, err := c.upload(pdf, true)
	if err != nil {
		return err
	}
	big = strings.Replace(big, "/abs/", "/pdf/", 1)
	word := func() string { return url.QueryEscape(words[rand.IntN(len(words))]) }
	search := func() error { return c.get("/search?q=" + word() + "+" + word()) }
	list := func() error { return c.get(fmt.Sprintf("/list/new?page=%d", 1+rand.IntN(40))) }
	put := func() error { _, err := c.upload(pdf, false); return err }
	phase(*pid, "トップページ 1人", 1, *secs, func() error { return c.get("/") })
	phase(*pid, "文書一覧 1人", 1, *secs, list)
	phase(*pid, "検索（2語）1人", 1, *secs, search)
	phase(*pid, fmt.Sprintf("PDFアップロード %dMB 2人", *mb), 2, *secs, put)
	phase(*pid, fmt.Sprintf("PDFダウンロード %dMB 4人", *mb), 4, *secs, func() error { return c.get(big) })
	var k atomic.Int64
	phase(*pid, "混在 20人", 20, *secs, func() error {
		switch n := k.Add(1); {
		case n%40 == 0:
			return put()
		case n%10 == 0:
			return c.get(big)
		case n%3 == 0:
			return search()
		case n%3 == 1:
			return list()
		}
		return c.get("/")
	})
	phase(*pid, "アイドル（負荷の後）", 0, *secs, nil)
	return nil
}

func phase(pid int, name string, workers, secs int, fn func() error) {
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var times []time.Duration
	var failed int
	var lastErr error
	var wg sync.WaitGroup
	before, start := measure(pid), time.Now()
	for range workers {
		wg.Go(func() {
			for time.Now().Before(end) {
				t := time.Now()
				err := fn()
				mu.Lock()
				if err != nil {
					failed++
					lastErr = err
				} else {
					times = append(times, time.Since(t))
				}
				mu.Unlock()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	var peak usage
	sample := func() {
		u := measure(pid)
		peak.rss, peak.anon, peak.cgroup = max(peak.rss, u.rss), max(peak.anon, u.anon), max(peak.cgroup, u.cgroup)
	}
	for running := true; running; {
		sample()
		select {
		case <-done:
			running = workers == 0 && time.Now().Before(end)
			time.Sleep(20 * time.Millisecond)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cpu := 100 * float64(measure(pid).cpu-before.cpu) / float64(time.Since(start))
	slices.Sort(times)
	at := func(q float64) float64 {
		if len(times) == 0 {
			return 0
		}
		return float64(times[int(q*float64(len(times)-1))].Microseconds()) / 1000
	}
	fmt.Printf("%-34s %8d %8.1f %8.1f %6.1fMB %6.1fMB %6.1fMB %8.1f", name, len(times), at(.5), at(.95), float64(peak.rss)/1024, float64(peak.anon)/1024, float64(peak.cgroup)/(1<<20), cpu)
	if failed > 0 {
		fmt.Printf("  失敗 %d (%v)", failed, lastErr)
	}
	fmt.Println()
}
