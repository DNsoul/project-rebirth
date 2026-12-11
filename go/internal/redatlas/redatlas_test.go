package redatlas

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A live check as Red Atlas returned it for a real address on 2026-12-11.
const doneCheck = `{"id": "tio8p5svHMnE", "status": "done", "created": 1796996598, "result": {"target": "84.32.190.32", "net": "84.32.190.0", "ts": 1796996598, "source": "globalping", "v": 2, "status": "open", "status_text": "Открывается из России", "reason_text": "TCP на порт 22 проходит из 3 сетей России", "port": 22, "proto": "tcp", "asked_port": 0, "ru_ok": 3, "ru_total": 3, "ping": true, "gp_tests": 3, "ru": [{"city": "Москва", "net": "Hosting technology", "asn": 48282, "ok": true, "rtt": 39.06}, {"city": "Новосибирск", "net": "MTS", "asn": 8359, "ok": true, "rtt": 93.65}, {"city": "Москва", "net": "Timeweb", "asn": 9123, "ok": false, "rtt": 0}], "ctrl_ok": 1, "ctrl_total": 1, "ctrl": [{"city": "Франкфурт", "net": "наша точка, порт 22", "ok": true, "rtt": 59.7}], "registry": {"blocked": false, "whitelist": null}}}`

func TestALiveCheckIsWaitedForAndRead(t *testing.T) {
	var asked map[string]string
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/check":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &asked)
			_, _ = w.Write([]byte(`{"id": "tio8p5svHMnE", "cached": true}`))
		case r.URL.Path == "/check/tio8p5svHMnE":
			polls++
			if polls == 1 {
				_, _ = w.Write([]byte(`{"id": "tio8p5svHMnE", "status": "running"}`))
				return
			}
			_, _ = w.Write([]byte(doneCheck))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewAt(srv.URL, time.Millisecond).LiveCheck(context.Background(), "84.32.190.32")
	if err != nil {
		t.Fatal(err)
	}
	if asked["target"] != "84.32.190.32" || polls != 2 {
		t.Errorf("asked %v, polled %d times", asked, polls)
	}
	if c.Proto != "tcp" || c.Port != 22 || len(c.RU) != 3 || len(c.Control) != 1 || !c.Cached {
		t.Fatalf("%+v", c)
	}
	if c.RU[1].ASN != 8359 || !c.RU[1].OK || c.RU[2].OK {
		t.Errorf("points %+v", c.RU)
	}
	if c.Registry.Blocked || c.Registry.Whitelisted() {
		t.Errorf("registry %+v", c.Registry)
	}
}

func TestAWhitelistEntryIsRecognised(t *testing.T) {
	for raw, want := range map[string]bool{`null`: false, ``: false, `false`: false, `[]`: false,
		`true`: true, `{"list": "mts"}`: true, `["mts"]`: true} {
		if got := (Registry{Whitelist: json.RawMessage(raw)}).Whitelisted(); got != want {
			t.Errorf("%q: %v", raw, got)
		}
	}
}

func TestAFailedCheckAndTheLimitAreErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error": "rate_limited", "message": "слишком много проверок"}`))
			return
		}
	}))
	defer srv.Close()
	if _, err := NewAt(srv.URL, time.Millisecond).LiveCheck(context.Background(), "203.0.113.7"); !errors.Is(err, ErrLimit) {
		t.Fatalf("%v", err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id": "x"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id": "x", "status": "error", "error": "globalping is down"}`))
	}))
	defer srv2.Close()
	if _, err := NewAt(srv2.URL, time.Millisecond).LiveCheck(context.Background(), "203.0.113.7"); err == nil {
		t.Fatal("a failed check must be an error")
	}
}

func TestTheSubnetIsAskedByItsSlash24(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if r.URL.Path == "/subnets/192.0.2.0" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": "not_found", "net": "192.0.2.0"}`))
			return
		}
		_, _ = w.Write([]byte(`{"net": "84.32.190.0", "hoster_name": "Cherry Servers", "status": "open", "status_text": "Открывается из России", "last_check": 1796928642,
			"cut": {"has_cut": false, "last": 1796995517, "red": "", "calm": "С Билайна (AS16345, 1 адрес) обрыва нет.", "cut": [], "tested": 1}}`))
	}))
	defer srv.Close()
	c := NewAt(srv.URL, time.Millisecond)

	s, err := c.SubnetOf(context.Background(), "84.32.190.32")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/subnets/84.32.190.0" || s.StatusText != "Открывается из России" || s.Cut == nil || s.Cut.Seen ||
		s.Cut.Words() != "С Билайна (AS16345, 1 адрес) обрыва нет." {
		t.Fatalf("%s %+v %+v", path, s, s.Cut)
	}

	s, err = c.SubnetOf(context.Background(), "192.0.2.77")
	if err != nil || s.Status != "" || s.Net != "192.0.2.0" {
		t.Fatalf("a subnet Red Atlas does not watch: %+v %v", s, err)
	}
	if _, err := c.SubnetOf(context.Background(), "2001:db8::1"); err == nil {
		t.Error("IPv6 has no /24")
	}
}

func TestTheCutSaysTheRedLineWhenThereIsOne(t *testing.T) {
	c := Cut{Seen: true, Red: "С МТС режет после 16 КБ.", Calm: "С Билайна обрыва нет."}
	if c.Words() != c.Red {
		t.Error(c.Words())
	}
}
