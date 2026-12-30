package library

import (
	"encoding/json"
	"time"

	"github.com/ddd3h/irta/internal/ident"
	"github.com/ddd3h/irta/internal/store"
)

// Record は1つの版の書誌情報。PDFの隣に置く控えと、全件の書き出しで同じ形を使う。
// DBが失われても、この控えとPDFだけで文書を読み解けるようにする。
type Record struct {
	Schema       string         `json:"schema"`
	ID           string         `json:"id"`
	PaperID      string         `json:"paper_id"`
	Version      int            `json:"version"`
	Title        string         `json:"title"`
	TitleEn      string         `json:"title_en,omitempty"`
	Authors      []RecordAuthor `json:"authors"`
	Submitter    string         `json:"submitter"`
	Abstract     string         `json:"abstract,omitempty"`
	Category     string         `json:"category"`
	Fields       []string       `json:"fields,omitempty"`
	Tags         []string       `json:"tags,omitempty"`
	Language     string         `json:"language"`
	PublishedAt  time.Time      `json:"published_at"`
	RevisionNote string         `json:"revision_note,omitempty"`
	Citations    []string       `json:"citations,omitempty"`
	Related      []string       `json:"related,omitempty"`
	References   []string       `json:"references,omitempty"`
	Repositories []string       `json:"repositories,omitempty"`
	DOI          string         `json:"doi,omitempty"`
	File         RecordFile     `json:"file"`

	// ここから下は公開後に変わりうるので、全件の書き出しにだけ入れる。
	Status          string     `json:"status,omitempty"`
	Visibility      string     `json:"visibility,omitempty"`
	WithdrawnAt     *time.Time `json:"withdrawn_at,omitempty"`
	WithdrawnReason string     `json:"withdrawn_reason,omitempty"`
}

type RecordAuthor struct {
	Name        string `json:"name"`
	Affiliation string `json:"affiliation,omitempty"`
	Username    string `json:"username,omitempty"`
}

type RecordFile struct {
	Path   string `json:"path"`
	Name   string `json:"original_name,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func newRecord(id ident.ID, v *store.Version, path string, at time.Time, cites, related []string) Record {
	r := Record{
		Schema: "irta-record-1", ID: id.String(), PaperID: id.Base(), Version: id.Version,
		Title: v.Title, TitleEn: v.TitleEn, Submitter: v.Submitter, Abstract: v.Abstract, Category: v.Category.Slug,
		Tags: v.Tags, Language: v.Lang, PublishedAt: at.UTC().Truncate(time.Second), RevisionNote: v.RevisionNote,
		Citations: cites, Related: related, References: v.References, Repositories: v.Repos, DOI: v.DOI,
		File: RecordFile{Path: path, Name: v.File.Name, Size: v.File.Size, SHA256: v.File.SHA256},
	}
	for _, a := range v.Authors {
		r.Authors = append(r.Authors, RecordAuthor{a.Name, a.Affiliation, a.Username})
	}
	for _, f := range v.Fields {
		r.Fields = append(r.Fields, f.Slug)
	}
	return r
}

func (r Record) encode() []byte {
	b, _ := json.MarshalIndent(r, "", "  ")
	return append(b, '\n')
}
