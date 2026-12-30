// Package textnorm は検索用の文字列正規化をまとめる。
package textnorm

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Fold は全角・半角と大文字・小文字の違いを吸収し、空白を1つにまとめる。
// 保存する本文には使わず、検索列と検索語の両方に同じ変換をかける。
func Fold(s string) string {
	s = strings.ToLower(norm.NFKC.String(s))
	return strings.Join(strings.Fields(s), " ")
}

// Key は著者名やタグの同一判定に使う。「山田 太郎」と「山田太郎」を同じとみなすため空白も除く。
func Key(s string) string {
	return strings.ReplaceAll(Fold(s), " ", "")
}

// Terms は検索欄の入力を空白（全角を含む）で区切った語にする。
func Terms(s string) []string {
	const maxTerms = 8
	t := strings.Fields(Fold(s))
	if len(t) > maxTerms {
		t = t[:maxTerms]
	}
	return t
}

// Line は1行の入力欄向けに、改行や制御文字を空白へ置き換えて前後を詰める。
func Line(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		if isBidiControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return strings.TrimSpace(s)
}

// Text は複数行の入力欄向けに、改行コードをそろえて制御文字を除く。
func Text(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || isBidiControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

// 表示の向きを変える制御文字は、題名やURLの見た目を偽装できるため取り除く。
func isBidiControl(r rune) bool {
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}
