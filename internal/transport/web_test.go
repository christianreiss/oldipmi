package transport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestSameHostPath(t *testing.T) {
	w, _ := NewWeb(Policy{Host: "bmc.example"})
	for ref, want := range map[string]string{
		"/redfish/v1/SessionService/Sessions/7":                         "/redfish/v1/SessionService/Sessions/7",
		"https://bmc.example/redfish/v1/SessionService/Sessions/7":      "/redfish/v1/SessionService/Sessions/7",
		"https://BMC.example:443/redfish/v1/SessionService/Sessions/7":  "/redfish/v1/SessionService/Sessions/7",
		"https://bmc.example:8443/redfish/v1/SessionService/Sessions/7": "",
		"http://bmc.example/redfish/x.IKVM":                             "",
		"https://evil.invalid/redfish/x.IKVM":                           "",
		"//evil.invalid/x":                                              "",
		"/cgi/url_redirect.cgi?url_name=man_ikvm_html5_bootstrap&x=1":   "/cgi/url_redirect.cgi?url_name=man_ikvm_html5_bootstrap&x=1",
	} {
		if got, ok := w.SameHostPath(ref); got != want || ok != (want != "") {
			t.Errorf("%s: %q %v", ref, got, ok)
		}
	}
}

// ATEN firmware sends a malformed-date "delete" cookie for SID before the real one.
func TestEmptyCookieDoesNotShadowSession(t *testing.T) {
	var seen string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cgi/login.cgi" {
			h := rw.Header()
			h.Add("Set-Cookie", "SID=; expires=Thursday,01-Jan-1970 00:00:00 GMT; ;Secure; HttpOnly")
			h.Add("Set-Cookie", "SID=real-session; path=/ ; ;Secure; HttpOnly")
			io.WriteString(rw, "ok")
			return
		}
		seen = r.Header.Get("Cookie")
		io.WriteString(rw, "<jnlp><application-desc main-class='aten'/></jnlp>")
	}))
	defer srv.Close()
	w, err := NewWeb(Policy{Host: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	w.Base = srv.URL
	if _, err := w.Request(context.Background(), "POST", "/cgi/login.cgi", url.Values{"name": {"u"}}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Request(context.Background(), "GET", "/cgi/url_redirect.cgi", nil, false); err != nil {
		t.Fatal(err)
	}
	if seen != "SID=real-session" {
		t.Fatalf("cookie header %q", seen)
	}
}

// The first request falls back to the other transport when the BMC cannot be
// reached at all the preferred way, and the session stays with what worked.
// A BMC that answers, even with an error status, is not left, and a Base set
// from outside (as tests do) does not fall back.
func TestWebFallsBackToTheOtherTransport(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { io.WriteString(rw, "ok") }))
	defer plain.Close()
	httpsBase := "https://" + plain.Listener.Addr().String()
	w, _ := NewWeb(Policy{Host: "127.0.0.1"})
	w.Base, w.other = httpsBase, plain.URL // as NewWeb pairs them for a host
	if b, err := w.Request(context.Background(), "GET", "/", nil, false); err != nil || string(b) != "ok" {
		t.Fatal(b, err)
	}
	if !w.Plain() || w.Base != plain.URL {
		t.Fatalf("base %q", w.Base)
	}

	status := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(404) }))
	defer status.Close()
	w, _ = NewWeb(Policy{Host: "127.0.0.1"})
	w.Base, w.other = status.URL, otherScheme(status.URL)
	if _, err := w.Request(context.Background(), "GET", "/", nil, false); HTTPStatus(err) != 404 || w.Plain() {
		t.Fatalf("error %v, base %q", err, w.Base)
	}

	w, _ = NewWeb(Policy{Host: "127.0.0.1"})
	w.Base = httpsBase
	if _, err := w.Request(context.Background(), "GET", "/", nil, false); err == nil || w.Plain() {
		t.Fatalf("error %v, base %q", err, w.Base)
	}

	for _, c := range []struct {
		http        bool
		base, other string
	}{
		{false, "https://bmc.example", "http://bmc.example"},
		{true, "http://bmc.example", "https://bmc.example"},
	} {
		w, _ := NewWeb(Policy{Host: "bmc.example", HTTP: c.http})
		if w.Base != c.base || w.other != c.other {
			t.Errorf("HTTP %v: base %q, other %q", c.http, w.Base, w.other)
		}
	}
}
