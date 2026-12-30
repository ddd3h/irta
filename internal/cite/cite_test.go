package cite

import (
	"strings"
	"testing"
	"time"

	"github.com/ddd3h/irta/internal/store"
)

func TestBibTeX(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Tokyo")
	s := Source{FullID: "2027.00001v1", Organization: "A & B", SiteName: "irta", BaseURL: "https://irta.example.com", Location: loc,
		Version: &store.Version{Title: "100% {危険} な_題名", Lang: "ja", Category: store.Term{Name: "技術報告", NameEn: "Technical Report"},
			Authors:     []store.Author{{Name: "山田 太郎"}, {Name: "Jun Sato"}, {Name: "Smith, John"}},
			PublishedAt: time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)}}
	b := s.BibTeX()
	for _, want := range []string{"@techreport{irta:2027.00001v1,", "{{山田 太郎} and Jun Sato and {Smith, John}}", `{{100\% \{危険\} な\_題名}}`,
		`{A \& B}`, "year        = {2027}", "month       = jan,"} {
		if !strings.Contains(b, want) {
			t.Errorf("%q がない:\n%s", want, b)
		}
	}
	if strings.Count(b, "{") != strings.Count(b, "}") {
		t.Errorf("波括弧がそろっていない:\n%s", b)
	}
	if got := s.Text(); got != "山田 太郎、Jun Sato、Smith, John. 「100% {危険} な_題名」. irta:2027.00001v1 (技術報告), 2027-01-01. https://irta.example.com/abs/2027.00001v1" {
		t.Error(got)
	}
}
