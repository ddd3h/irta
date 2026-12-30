// Package ident は文書ID (2026.00001) と版付きID (2026.00001v2) を扱う。
package ident

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// 通し番号は5桁で始め、99999を超えた年は6桁以上に伸ばす。
var pattern = regexp.MustCompile(`^([0-9]{4})\.([0-9]{5,9})(?:v([1-9][0-9]{0,3}))?$`)

// ID は文書IDを表す。Version が0なら版の指定なし（最新版）。
type ID struct {
	Year    int
	Seq     int
	Version int
}

// Parse は文字列を文書IDとして読む。余分な桁の0埋めなど、正規形でないものは受け付けない。
func Parse(s string) (ID, bool) {
	m := pattern.FindStringSubmatch(s)
	if m == nil {
		return ID{}, false
	}
	var id ID
	id.Year, _ = strconv.Atoi(m[1])
	id.Seq, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		id.Version, _ = strconv.Atoi(m[3])
	}
	if id.Year == 0 || id.Seq == 0 || id.String() != s {
		return ID{}, false
	}
	return id, true
}

// ParseLoose は利用者が貼り付けた表記（irta:2026.00001v1 や /abs/ のURL）からIDを読む。
func ParseLoose(s string) (ID, bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		s = s[i+1:]
	}
	return Parse(s)
}

// Base は版を除いた文書ID。
func (id ID) Base() string { return fmt.Sprintf("%04d.%05d", id.Year, id.Seq) }

func (id ID) String() string {
	if id.Version == 0 {
		return id.Base()
	}
	return fmt.Sprintf("%sv%d", id.Base(), id.Version)
}

// WithVersion は版を付けたIDを返す。
func (id ID) WithVersion(v int) ID { id.Version = v; return id }
