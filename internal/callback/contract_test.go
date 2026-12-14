package callback

import "testing"

func TestChromeVersionSources(t *testing.T) {
	cases := []struct {
		name     string
		env      *Env
		bodyUA   string
		headerUA string
		want     string
		source   string
	}{
		{"client hints win", &Env{UserAgent: "Chrome/150.0.0.0", UserAgentData: &UserAgentData{FullVersionList: []Brand{
			{Brand: "Not)A;Brand", Version: "99.0.0.0"}, {Brand: "Chromium", Version: "150.0.7100.12"}, {Brand: "Opera", Version: "100.0.0.1"}}}},
			"", "", "150.0.7100.12", "userAgentData"},
		{"opera UA", &Env{UserAgent: "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Mobile Safari/537.36 OPR/100.0.0.1"},
			"", "", "150.0.0.0", "userAgent"},
		{"samsung UA", nil, "Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/27.0 Chrome/125.0.6422.165 Mobile Safari/537.36",
			"", "125.0.6422.165", "userAgent"},
		{"webview header UA", nil, "", "Mozilla/5.0 (Linux; Android 13; Pixel 7 Build/TQ3A; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/148.0.7000.3 Mobile Safari/537.36",
			"148.0.7000.3", "header"},
		{"none", nil, "Mozilla/5.0 (Android 14; Mobile; rv:130.0) Gecko/130.0 Firefox/130.0", "", "", ""},
	}
	for _, c := range cases {
		v, s := ChromeVersion(c.env, c.bodyUA, c.headerUA)
		if v != c.want || s != c.source {
			t.Errorf("%s: got %q/%q want %q/%q", c.name, v, s, c.want, c.source)
		}
	}
}

func TestParseLenient(t *testing.T) {
	m, err := Parse([]byte(`{"status":"failed","logs":["a"]}`))
	if err != nil || m.Type != "result" || ResultPassed(m) {
		t.Fatalf("legacy result: %+v %v", m, err)
	}
	m, _ = Parse([]byte(`{"type":"result","status":"pass","summary":{"total":3,"failed":1}}`))
	if ResultPassed(m) {
		t.Error("pass status with failures counted as passed")
	}
	if NormalizeStatus("Skipped") != "skip" || NormalizeStatus("OK") != "pass" || NormalizeStatus("weird") != "error" {
		t.Error("NormalizeStatus")
	}
}
