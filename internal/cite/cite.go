// Package cite は引用のための文字列（書式付きの1行とBibTeX）を作る。
package cite

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/ddd3h/irta/internal/store"
)

type Source struct {
	FullID       string // 2026.00001v1
	Version      *store.Version
	Organization string
	SiteName     string
	BaseURL      string
	Location     *time.Location
}

func (s Source) url() string { return s.BaseURL + "/abs/" + s.FullID }

// Text は本文や議事録に貼るための1行の引用。
func (s Source) Text() string {
	var names []string
	for _, a := range s.Version.Authors {
		names = append(names, a.Name)
	}
	sep, open, end := "、", "「", "」"
	if s.Version.Lang == "en" {
		sep, open, end = ", ", "“", "”"
	}
	return fmt.Sprintf("%s. %s%s%s. %s:%s (%s), %s. %s", strings.Join(names, sep), open, s.Version.Title, end,
		s.SiteName, s.FullID, s.Version.Category.NameOrEn(s.Version.Lang), s.Version.PublishedAt.In(s.Location).Format("2006-01-02"), s.url())
}

// BibTeX は @techreport の項目を作る。
func (s Source) BibTeX() string {
	var names []string
	for _, a := range s.Version.Authors {
		n := escape(a.Name)
		// 「山田 太郎」をそのまま書くと姓と名が逆に読まれるため、英字以外を含む名前は波括弧で1語にする。
		if !isASCII(a.Name) || strings.Contains(strings.ToLower(a.Name), " and ") || strings.Contains(a.Name, ",") {
			n = "{" + n + "}"
		}
		names = append(names, n)
	}
	at := s.Version.PublishedAt.In(s.Location)
	var b strings.Builder
	field := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "  %-11s = {%s},\n", k, v)
		}
	}
	fmt.Fprintf(&b, "@techreport{%s:%s,\n", s.SiteName, s.FullID)
	field("author", strings.Join(names, " and "))
	field("title", "{"+escape(s.Version.Title)+"}")
	field("institution", escape(s.Organization))
	field("type", escape(s.Version.Category.NameEn))
	field("number", s.FullID)
	field("year", at.Format("2006"))
	fmt.Fprintf(&b, "  %-11s = %s,\n", "month", strings.ToLower(at.Format("Jan")))
	field("url", s.url())
	field("doi", escapeURL(s.Version.DOI))
	b.WriteString("}\n")
	return b.String()
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

var texEscaper = strings.NewReplacer(`\`, `\textbackslash{}`, "{", `\{`, "}", `\}`, "&", `\&`, "%", `\%`, "$", `\$`, "#", `\#`,
	"_", `\_`, "~", `\textasciitilde{}`, "^", `\textasciicircum{}`)

func escape(s string) string { return texEscaper.Replace(s) }

// DOIには波括弧や空白を使わないため、BibTeXを壊す文字だけを除く。
func escapeURL(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '{' || r == '}' || r == '\\' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}
