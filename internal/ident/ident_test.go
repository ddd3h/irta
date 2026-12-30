package ident

import "testing"

func TestParse(t *testing.T) {
	ok := map[string]ID{
		"2026.00001":    {2026, 1, 0},
		"2026.00001v2":  {2026, 1, 2},
		"2026.123456v3": {2026, 123456, 3},
	}
	for s, want := range ok {
		got, valid := Parse(s)
		if !valid || got != want || got.String() != s {
			t.Errorf("Parse(%q) = %+v, %v", s, got, valid)
		}
	}
	for _, s := range []string{"", "2026.1", "2026.00000", "2026.00001v0", "2026.00001v01", "2026.000001",
		"../2026.00001", "2026.00001/..", "2026.00001v", " 2026.00001", "2026.00001\n", "0000.00001"} {
		if _, valid := Parse(s); valid {
			t.Errorf("Parse(%q) should fail", s)
		}
	}
}

func TestParseLoose(t *testing.T) {
	for _, s := range []string{"irta:2026.00001v1", " 2026.00001v1 ", "https://irta.example.com/abs/2026.00001v1"} {
		if id, ok := ParseLoose(s); !ok || id.String() != "2026.00001v1" {
			t.Errorf("ParseLoose(%q) = %v, %v", s, id, ok)
		}
	}
}

func TestParseLooseURLWithQuery(t *testing.T) {
	for _, in := range []string{"https://irta.example.com/abs/2026.00001v1?done=published", "https://irta.example.com/pdf/2026.00001v1#page=3"} {
		if id, ok := ParseLoose(in); !ok || id.String() != "2026.00001v1" {
			t.Errorf("ParseLoose(%q) = %v, %v", in, id, ok)
		}
	}
}
