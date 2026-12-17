package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestResolveLang(t *testing.T) {
	if got := ResolveLang("en", "zh", "zh"); got != "en" {
		t.Fatalf("flag should win: %q", got)
	}
	if got := ResolveLang("", "zh-TW", "en"); got != "zh" {
		t.Fatalf("env should beat cfg: %q", got)
	}
	if got := ResolveLang("", "", "en-US"); got != "en" {
		t.Fatalf("cfg should apply: %q", got)
	}
	if got := NormalizeLang("zh_CN.UTF-8"); got != "zh" {
		t.Fatalf("normalize zh_CN.UTF-8: %q", got)
	}
	if got := NormalizeLang("en_US.UTF-8"); got != "en" {
		t.Fatalf("normalize en_US.UTF-8: %q", got)
	}
}

func TestStatusReportEnglish(t *testing.T) {
	defer SetLang("zh")
	SetLang("en")
	now := time.Now()
	st := Status{
		Started:   now.Add(-10 * time.Minute),
		Updated:   now.Add(-10 * time.Second),
		Targets:   map[string]int{"icmp": 12},
		LastRound: now.Add(-30 * time.Second),
		Measured:  10,
		Sent:      9,
		Dropped:   1,
		LastPush:  now.Add(-20 * time.Second),
	}
	txt, ok := st.Report(now)
	if !ok {
		t.Fatalf("expected ok=true, got:\n%s", txt)
	}
	for _, want := range []string{"Agent: running", "Probing: 12 icmp", "Since start: 10 measured: 9 reported", "failure rate 10%", "Local spool: no pending data"} {
		if !strings.Contains(txt, want) {
			t.Errorf("english status missing %q:\n%s", want, txt)
		}
	}
}

func TestCheckSendsAcceptLanguage(t *testing.T) {
	defer SetLang("zh")
	SetLang("en")
	var gotAL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAL = r.Header.Get("Accept-Language")
		w.Write([]byte(`{"cadence":{"step":60,"interval":3,"count":20},"targets":[{"kind":"icmp","host":"1.1.1.1"}]}`))
	}))
	defer srv.Close()
	n, err := Check(context.Background(), srv.URL, "tok")
	if err != nil || n != 1 || gotAL != "en" {
		t.Fatalf("n=%d err=%v Accept-Language=%q", n, err, gotAL)
	}
}
