package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/ddd3h/irta/internal/config"
	"github.com/ddd3h/irta/internal/store"
)

type page struct {
	Site  *config.Site
	User  *store.User
	Asset string
	Build string
	Title string
	Path  string
	Query string
	Done  string
	Data  map[string]any
}

// views は起動時に全画面のテンプレートを1度だけ読む。
type views struct {
	site         *config.Site
	pages        map[string]*template.Template
	assetVersion string
	build        string
}

func newViews(cfg *config.Config, build string) (*views, error) {
	v := &views{site: &cfg.Site, pages: map[string]*template.Template{}, build: build}
	h := sha256.New()
	err := fs.WalkDir(assets, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := assets.ReadFile(p)
		h.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	v.assetVersion = hex.EncodeToString(h.Sum(nil))[:12]

	base, err := template.New("base").Funcs(v.funcs()).Option("missingkey=error").ParseFS(assets, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(assets, "templates/[a-z]*.html")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		t, err := template.Must(base.Clone()).ParseFS(assets, n)
		if err != nil {
			return nil, err
		}
		v.pages[strings.TrimSuffix(path.Base(n), ".html")] = t
	}
	return v, nil
}

func (v *views) execute(w io.Writer, name string, p page) error {
	t := v.pages[name]
	if t == nil {
		return fmt.Errorf("テンプレート %q がありません", name)
	}
	p.Site, p.Asset, p.Build = v.site, v.assetVersion, v.build
	return t.ExecuteTemplate(w, "_layout.html", p)
}

// fragment は画面の一部だけを描画する（HTMXでの差し込み用）。
func (v *views) fragment(w io.Writer, name string, data any) error {
	return v.pages["error"].ExecuteTemplate(w, name, data)
}

func (v *views) funcs() template.FuncMap {
	return template.FuncMap{
		"date": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.In(v.site.Location).Format("2006-01-02")
		},
		"datetime": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.In(v.site.Location).Format("2006-01-02 15:04")
		},
		"iso":    func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"status": func(s string) string { return statusLabels[s] },
		"lang": func(s string) string {
			return map[string]string{"ja": "日本語", "en": "英語", "other": "その他"}[s]
		},
		"size":    humanSize,
		"links":   linkify,
		"seg":     url.PathEscape,
		"dict":    dict,
		"key":     authorKey,
		"actions": func(a string) string { return cmpOr(auditLabels[a], a) },
		"event": func(e string) string {
			return map[string]string{"new": "新規", "revised": "改訂", "withdrawn": "取り下げ"}[e]
		},
		"excerpt": func(s string) string {
			r := []rune(s)
			if len(r) >= 280 {
				return string(r) + "…"
			}
			return s
		},
	}
}

var statusLabels = map[string]string{
	"draft": "下書き", "preprint": "未査読", "reviewed": "レビュー済み", "accepted": "承認済み", "withdrawn": "取り下げ",
}

var auditLabels = map[string]string{
	"login": "ログイン", "login.fail": "ログイン失敗", "logout": "ログアウト", "logout.webmail": "共有メールからの強制ログアウト", "paper.publish": "公開", "paper.withdraw": "取り下げ",
	"paper.reinstate": "公開へ戻す", "paper.status": "状態の変更", "paper.access": "公開範囲の変更", "pdf.view": "PDFの閲覧（限定公開・取り下げ）",
	"draft.delete": "下書きの削除", "user.create": "利用者の追加", "user.update": "利用者の変更", "user.delete": "利用者の削除", "user.password": "パスワードの変更",
	"user.reset": "仮パスワードの発行", "term.save": "分類の変更",
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict: 引数の数が奇数です")
	}
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m, nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// segment は参考文献の文を、リンクとそれ以外に分けたもの。
type segment struct{ Text, URL string }

var linkPattern = regexp.MustCompile("https?://[^\\s<>\"「」『』（）、。]+|\\b10\\.[0-9]{4,9}/[^\\s<>\"「」『』（）、。]+")

func linkify(s string) []segment {
	var out []segment
	pos := 0
	for _, m := range linkPattern.FindAllStringIndex(s, -1) {
		link := strings.TrimRight(s[m[0]:m[1]], ".,;:)]}")
		if link == "" {
			continue
		}
		if m[0] > pos {
			out = append(out, segment{Text: s[pos:m[0]]})
		}
		u := link
		if !strings.HasPrefix(link, "http") {
			u = "https://doi.org/" + link
		}
		out = append(out, segment{Text: link, URL: u})
		pos = m[0] + len(link)
	}
	if pos < len(s) {
		out = append(out, segment{Text: s[pos:]})
	}
	return out
}
