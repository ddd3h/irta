package textnorm

import (
	"reflect"
	"testing"
)

func TestFold(t *testing.T) {
	cases := map[string]string{
		"ＣＡＣＨＥ　戦略":   "cache 戦略",
		"ｷｬｯｼｭ":      "キャッシュ",
		"  A \n B  ": "a b",
	}
	for in, want := range cases {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
	if Key("山田　太郎") != Key("山田太郎") {
		t.Error("Key should ignore spaces")
	}
	if got := Terms("分散　キャッシュ"); !reflect.DeepEqual(got, []string{"分散", "キャッシュ"}) {
		t.Errorf("Terms = %v", got)
	}
}

func TestLine(t *testing.T) {
	if got := Line("a\r\nb\u202ec\x00"); got != "a  bc" {
		t.Errorf("Line = %q", got)
	}
}
