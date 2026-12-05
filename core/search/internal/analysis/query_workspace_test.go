package analysis

import (
	"slices"
	"strings"
	"testing"
)

func TestQueryWorkspacePreservesProductionTokens(t *testing.T) {
	analyzer := NewScriptAwareAnalyzer().(*scriptAwareAnalyzer)
	for _, query := range []string{
		"\t\u2003",
		"ar ＡＲ Ar",
		"l'Œuvre\u00a0Straße\tİ café cafe\u0301",
		"東京駅 ｶﾞｯｺｳ Ａ東京Ｂ",
		"👩\ufe0f\u200d💻 ❤️ ₹+ नमस्ते น้ำ",
		"prefix a" + strings.Repeat("\u0301", 65) + " suffix",
		"prefix \xff\xef\xbf\xbd\x00 suffix \xf0\x9f",
	} {
		t.Run(query, func(t *testing.T) {
			got, _, err := analyzer.AnalyzeQueryWithWorkspace(query, func(uint64) error { return nil })
			if want := analyzer.AnalyzeQuery(query); err != nil || !slices.Equal(got, want) {
				t.Fatalf("admitted tokens = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}
