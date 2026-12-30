// Package devdata は開発とテストに使うダミーのPDFと文書を作る。
package devdata

import (
	"bytes"
	"context"
	"fmt"
	"time"
	"unicode/utf16"

	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/store"
)

// PDF は1ページの小さなPDFを作る。size が大きければ、未使用のデータを足してその大きさにする。
func PDF(title, body string, size int) []byte {
	hex := func(s string) string {
		var b bytes.Buffer
		for _, u := range utf16.Encode([]rune(s)) {
			fmt.Fprintf(&b, "%04X", u)
		}
		return b.String()
	}
	var content bytes.Buffer
	fmt.Fprintf(&content, "BT /F1 18 Tf 60 770 Td <%s> Tj ET\n", hex(title))
	r := []rune(body)
	for i, y := 0, 730; i < len(r) && y > 60; i, y = i+38, y-20 {
		fmt.Fprintf(&content, "BT /F1 12 Tf 60 %d Td <%s> Tj ET\n", y, hex(string(r[i:min(i+38, len(r))])))
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", content.Len(), content.String()),
		"<< /Type /Font /Subtype /Type0 /BaseFont /HeiseiKakuGo-W5 /Encoding /UniJIS-UTF16-H /DescendantFonts [6 0 R] >>",
		"<< /Type /Font /Subtype /CIDFontType0 /BaseFont /HeiseiKakuGo-W5 /CIDSystemInfo << /Registry (Adobe) /Ordering (Japan1) /Supplement 5 >> /FontDescriptor 7 0 R >>",
		"<< /Type /FontDescriptor /FontName /HeiseiKakuGo-W5 /Flags 4 /FontBBox [-92 -250 1010 922] /ItalicAngle 0 /Ascent 752 /Descent -221 /CapHeight 737 /StemV 114 >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	var offsets []int
	add := func(o string) {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offsets), o)
	}
	for _, o := range objects {
		add(o)
	}
	if pad := size - b.Len() - 1024; pad > 0 {
		filler := make([]byte, pad)
		x := uint32(len(title)*7919 + 1)
		for i := range filler {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			filler[i] = byte(x)
		}
		add(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", pad, filler))
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return b.Bytes()
}

type sample struct {
	owner, title, titleEn, abstract, category string
	fields                                    []string
	tags                                      []string
	authors                                   []store.Author
	cites                                     []int
	refs, repos                               []string
	year                                      int
}

var samples = []sample{
	{owner: "yamada", title: "分散処理環境におけるキャッシュ戦略の比較検証", titleEn: "A Comparative Study of Cache Strategies in Distributed Processing",
		abstract: "3種類のキャッシュ戦略（書き込み時無効化、期限切れ、先読み）について、実運用を模した負荷で応答時間と一貫性を比較した。読み取りが9割を超える条件では先読みが最も速く、書き込みが3割を超えると書き込み時無効化が安定した。",
		category: "technical-report", fields: []string{"distributed-systems", "infrastructure"}, tags: []string{"キャッシュ", "性能評価"},
		authors: []store.Author{{Name: "山田 太郎", Affiliation: "基盤開発部", Username: "yamada"}, {Name: "鈴木 花子", Affiliation: "研究開発部", Username: "suzuki"}},
		refs:    []string{"R. Nishtala et al. Scaling Memcache at Facebook. NSDI 2013. https://www.usenix.org/conference/nsdi13/technical-sessions/presentation/nishtala"},
		repos:   []string{"https://git.example.com/platform/cache-bench"}, year: -1},
	{owner: "suzuki", title: "問い合わせ文の自動分類における誤り分析", abstract: "分類器が誤った300件を人手で見直した。約4割は正解ラベル側の揺れが原因で、モデルの改良より先にラベル付けの基準をそろえる方が効果が大きいと見込む。",
		category: "research-note", fields: []string{"machine-learning"}, tags: []string{"分類", "誤り分析"},
		authors: []store.Author{{Name: "鈴木 花子", Affiliation: "研究開発部", Username: "suzuki"}}, year: -1},
	{owner: "yamada", title: "先読みキャッシュの本番導入を見送った理由", abstract: "検証では最も速かった先読み方式を、本番と同じ負荷で2週間試した。夜間の一括処理と重なると先読みが無駄になり、全体では遅くなった。採用しなかった判断の根拠を残す。",
		category: "negative-results", fields: []string{"distributed-systems"}, tags: []string{"キャッシュ", "見送り"},
		authors: []store.Author{{Name: "山田 太郎", Affiliation: "基盤開発部", Username: "yamada"}}, cites: []int{0}},
	{owner: "sato", title: "Reproducing Cache Strategy Results on a Single-Node Setup", abstract: "We re-ran the published benchmark on a single node with 2 CPU cores and 1 GB of memory. The ranking of the three strategies was preserved, while the absolute gain of prefetching shrank to about a third.",
		category: "reproduction-report", fields: []string{"distributed-systems", "databases"}, tags: []string{"cache", "reproducibility"},
		authors: []store.Author{{Name: "Jun Sato", Affiliation: "Platform Engineering", Username: "sato"}}, cites: []int{0, 2}},
	{owner: "sato", title: "10月12日の認証サーバー停止の振り返り", abstract: "証明書の更新に失敗し、42分間ログインできなくなった。更新処理は成功と記録していたが、再読み込みに失敗していた。監視を「更新の記録」から「実際に配られている証明書の期限」へ変えた。",
		category: "postmortem", fields: []string{"infrastructure", "security"}, tags: []string{"証明書", "監視"},
		authors: []store.Author{{Name: "Jun Sato", Affiliation: "Platform Engineering", Username: "sato"}, {Name: "山田 太郎", Affiliation: "基盤開発部", Username: "yamada"}}},
	{owner: "suzuki", title: "社内文書検索に全文検索エンジンを使わない設計の提案", abstract: "文書が1万件に満たない間は、題名・著者・要旨の部分一致だけで十分に速い。専用の検索サーバーを置かず、SQLiteだけで始める構成を提案する。",
		category: "design-proposal", fields: []string{"databases", "software-engineering"}, tags: []string{"検索", "SQLite"},
		authors: []store.Author{{Name: "鈴木 花子", Affiliation: "研究開発部", Username: "suzuki"}, {Name: "高橋 一郎", Affiliation: "協力会社"}}, cites: []int{3}},
}

// Seed は見本の文書を公開する。利用者 yamada・suzuki・sato は先に作っておくこと。
func Seed(ctx context.Context, lib *library.Library) (int, error) {
	cats, err := lib.DB.Taxonomy(ctx, &store.User{Role: "admin"}, "categories", false)
	if err != nil {
		return 0, err
	}
	fields, err := lib.DB.Taxonomy(ctx, &store.User{Role: "admin"}, "fields", false)
	if err != nil {
		return 0, err
	}
	id := func(terms []store.Term, slug string) int64 {
		for _, t := range terms {
			if t.Slug == slug {
				return t.ID
			}
		}
		return 0
	}
	real := lib.Now
	defer func() { lib.Now = real }()
	var papers []int64
	for i, s := range samples {
		owner, err := lib.DB.UserByName(ctx, s.owner)
		if err != nil {
			return i, err
		}
		at := real().AddDate(s.year, 0, -3*(len(samples)-i))
		lib.Now = func() time.Time { return at }
		in := &store.DraftInput{Title: s.title, TitleEn: s.titleEn, Abstract: s.abstract, Lang: "ja", CategoryID: id(cats, s.category), Tags: s.tags,
			References: s.refs, Repos: s.repos, Visibility: store.VisibilityInternal}
		if s.owner == "sato" && i == 3 {
			in.Lang = "en"
		}
		for _, f := range s.fields {
			in.FieldIDs = append(in.FieldIDs, id(fields, f))
		}
		for _, a := range s.authors {
			if a.Username != "" {
				u, err := lib.DB.UserByName(ctx, a.Username)
				if err != nil {
					return i, err
				}
				a.UserID = u.ID
			}
			in.Authors = append(in.Authors, a)
		}
		for _, c := range s.cites {
			in.Citations = append(in.Citations, store.Link{PaperID: papers[c], Version: 1})
		}
		draft, err := lib.NewDraft(ctx, owner)
		if err != nil {
			return i, err
		}
		if err := PublishWith(ctx, lib, owner, draft, in, PDF(s.title, s.abstract, 0)); err != nil {
			return i, err
		}
		v, err := lib.DB.VersionByID(ctx, draft)
		if err != nil {
			return i, err
		}
		papers = append(papers, v.PaperID)
		if i == 0 { // 改訂の見本
			draft, err := lib.Revise(ctx, owner, v.PaperID)
			if err != nil {
				return i, err
			}
			in.RevisionNote = "書き込みが多い条件の測定を追加し、図3の軸の誤りを直した。"
			at = at.AddDate(0, 0, 9)
			if err := PublishWith(ctx, lib, owner, draft, in, PDF(s.title+"（第2版）", s.abstract, 0)); err != nil {
				return i, err
			}
		}
	}
	return len(samples), nil
}

// PublishWith は下書きに内容とPDFを入れて公開する。
func PublishWith(ctx context.Context, lib *library.Library, u *store.User, draft int64, in *store.DraftInput, pdf []byte) error {
	d, err := lib.DB.Draft(ctx, u, draft)
	if err != nil {
		return err
	}
	if err := lib.Save(ctx, u, draft, d.Version.Rev, in); err != nil {
		return err
	}
	var up *files.Upload
	if up, err = lib.Files.Receive(bytes.NewReader(pdf), 1<<30); err != nil {
		return err
	}
	if err := lib.AttachUpload(ctx, u, draft, up, "sample.pdf"); err != nil {
		return err
	}
	if d, err = lib.DB.Draft(ctx, u, draft); err != nil {
		return err
	}
	_, err = lib.Publish(ctx, u, draft, d.Version.Rev, "")
	return err
}
