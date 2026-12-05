package intent

import (
	"slices"
	"testing"
)

func TestEmbeddedConceptsMatchJavaScriptExamples(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	if len(d.concepts) != 9 {
		t.Fatalf("expected nine rules, got %d", len(d.concepts))
	}
	for _, sample := range []struct {
		question string
		want     []string
	}{
		{"P99 慢", []string{"latency"}}, {"调用报错 5XX", []string{"error"}},
		{"QPS 并发", []string{"throughput"}}, {"TCP packet loss 和重传", []string{"packet-loss"}},
		{"连接拒绝 SYN refused", []string{"connection"}}, {"流量 bandwidth", []string{"traffic"}},
		{"CPU LOAD", []string{"cpu"}}, {"容器 OOM memory", []string{"memory"}},
		{"磁盘 iowait", []string{"io"}}, {"联调说明与业务数据", nil},
		{"dirty pilot format member", nil}, {"RT IO", []string{"latency", "io"}},
		{"zero-window", []string{"packet-loss"}}, {"zero😀window", nil}, {"zero\rwindow", nil}, {"ſlow", nil},
	} {
		var got []string
		for _, found := range d.Matches(sample.question) {
			got = append(got, found.Key)
		}
		if !slices.Equal(got, sample.want) {
			t.Errorf("%q got %v want %v", sample.question, got, sample.want)
		}
	}
}

func TestDictionaryCompilesUppercaseCaseInsensitivePatterns(t *testing.T) {
	d, err := compileDictionary([]byte(`{"concepts":[{"key":"signals","patternSource":"\\b(?:CPU|OOM|HTTP)\\b","patternFlags":"i"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, question := range []string{"cpu usage", "容器 oOm", "HTTP 502"} {
		if results := d.Matches(question); len(results) != 1 || results[0].Key != "signals" {
			t.Errorf("%q did not match the insensitive uppercase rule: %v", question, results)
		}
	}
}
