package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"oldipmi"
	"strings"
	"sync"
	"time"
)

// Web is a session with a BMC's web interface: one cookie jar, requests that
// stay on the BMC, and what closing the session has to undo.
type Web struct {
	Client *http.Client
	Base   string
	// RedfishToken, once a Redfish session exists, goes with every /redfish/
	// request as X-Auth-Token.
	RedfishToken string

	// other is Base over the other transport (HTTPS or plain HTTP), which the
	// first request falls back to when Base cannot be reached at all; settled
	// once a request got an answer. A Base set from outside (a test's server)
	// has no other.
	other   string
	settled bool

	onClose   []func(context.Context)
	closeOnce sync.Once
}

// StatusError is a BMC HTTP answer other than the expected success status.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("BMC HTTP status %d", e.Code) }

// HTTPStatus is the code of the *StatusError in err's chain, else 0.
func HTTPStatus(err error) int {
	var s *StatusError
	if errors.As(err, &s) {
		return s.Code
	}
	return 0
}

// cleanJar ignores empty-valued cookies. ATEN firmware "deletes" SID with an
// unparsable expiry date; Go would keep the empty cookie (at a narrower path) and
// send it ahead of the real session cookie.
type cleanJar struct{ http.CookieJar }

func (j cleanJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	keep := cookies[:0:0]
	for _, c := range cookies {
		if c.Value != "" {
			keep = append(keep, c)
		}
	}
	j.CookieJar.SetCookies(u, keep)
}

// NewWeb starts a session with the web interface of p's host, over HTTPS or,
// if p prefers it, plain HTTP. When the first request cannot reach the BMC
// that way, it tries the other. Redirects must stay on that host and
// transport.
func NewWeb(p Policy) (*Web, error) {
	if err := ValidateHost(p.Host); err != nil {
		return nil, err
	}
	base := func(scheme string) string {
		u := &url.URL{Scheme: scheme, Host: p.Host}
		if strings.Contains(p.Host, ":") {
			u.Host = "[" + p.Host + "]"
		}
		return u.String()
	}
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Timeout: 20 * time.Second, Jar: cleanJar{jar}, Transport: &http.Transport{TLSClientConfig: TLSConfig(p), DisableKeepAlives: true}}
	w := &Web{Client: c, Base: base("https"), other: base("http")}
	if p.HTTP {
		w.Base, w.other = w.other, w.Base
	}
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 || r.URL.Hostname() != p.Host || r.URL.Scheme != w.scheme() {
			return fmt.Errorf("BMC redirect changes host or transport")
		}
		return nil
	}
	return w, nil
}

// Plain reports whether the session uses plain HTTP.
func (w *Web) Plain() bool { return w.scheme() == "http" }

func (w *Web) scheme() string { return strings.SplitN(w.Base, ":", 2)[0] }

// Response is a BMC's answer to Do.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Do sends one request and returns any HTTP status; only transport, size and
// truncation problems are errors. tolerant accepts a body that ends early.
func (w *Web) Do(ctx context.Context, method, path string, body []byte, contentType string, tolerant bool) (Response, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return Response{}, fmt.Errorf("invalid BMC endpoint")
	}
	res, err := w.do(ctx, method, path, body, contentType, tolerant)
	if err != nil && !w.settled && w.other == otherScheme(w.Base) && switchable(ctx, err) {
		w.Base, w.other = w.other, w.Base
		res2, err2 := w.do(ctx, method, path, body, contentType, tolerant)
		if err2 == nil {
			res, err = res2, nil
		} else {
			// Report the first way; it is the one the profile expects.
			w.Base, w.other = w.other, w.Base
			err = fmt.Errorf("%w (over %s as well: %v)", err, strings.ToUpper(strings.SplitN(w.other, ":", 2)[0]), err2)
		}
	}
	if err == nil {
		w.settled = true
	}
	return res, err
}

// otherScheme is base over plain HTTP if it is HTTPS, and the other way round.
func otherScheme(base string) string {
	if s, ok := strings.CutPrefix(base, "https://"); ok {
		return "http://" + s
	}
	if s, ok := strings.CutPrefix(base, "http://"); ok {
		return "https://" + s
	}
	return ""
}

// switchable reports whether err, a failed first request, says that the BMC
// cannot be reached this way, so that the other transport is worth a try: not
// a name that does not resolve, a timeout or a request that ctx ended.
func switchable(ctx context.Context, err error) bool {
	var d *net.DNSError
	var n net.Error
	return ctx.Err() == nil && !errors.As(err, &d) && !(errors.As(err, &n) && n.Timeout()) &&
		!errors.Is(err, context.DeadlineExceeded)
}

func (w *Web) do(ctx context.Context, method, path string, body []byte, contentType string, tolerant bool) (Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	r, e := http.NewRequestWithContext(ctx, method, w.Base+path, rd)
	if e != nil {
		return Response{}, fmt.Errorf("invalid BMC request")
	}
	// Some ATEN web servers answer 500 without a Referer.
	r.Header.Set("Referer", w.Base+"/")
	r.Header.Set("User-Agent", "OldIPMI/"+oldipmi.Version)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if w.RedfishToken != "" && strings.HasPrefix(path, "/redfish/") {
		r.Header.Set("X-Auth-Token", w.RedfishToken)
	}
	res, e := w.Client.Do(r)
	if e != nil {
		return Response{}, fmt.Errorf("BMC HTTP transport failed: %w", e)
	}
	defer res.Body.Close()
	b, e := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if len(b) > 1<<20 {
		return Response{}, fmt.Errorf("BMC response too large")
	}
	if e != nil && !(tolerant && errors.Is(e, io.ErrUnexpectedEOF)) {
		return Response{}, fmt.Errorf("incomplete BMC response")
	}
	return Response{Status: res.StatusCode, Header: res.Header, Body: b}, nil
}

// Request performs a form or plain request that must answer HTTP 200; any
// other status is a *StatusError.
func (w *Web) Request(ctx context.Context, method, path string, form url.Values, tolerant bool) ([]byte, error) {
	var body []byte
	ctype := ""
	if form != nil {
		body, ctype = []byte(form.Encode()), "application/x-www-form-urlencoded"
	}
	res, e := w.Do(ctx, method, path, body, ctype, tolerant)
	if e != nil {
		return nil, e
	}
	if res.Status != 200 {
		return nil, &StatusError{res.Status}
	}
	return res.Body, nil
}

// SameHostPath accepts an absolute path or an absolute URL on this BMC.
func (w *Web) SameHostPath(ref string) (string, bool) {
	if ref == "" || strings.ContainsAny(ref, "\r\n\x00\\") {
		return "", false
	}
	u, e := url.Parse(ref)
	if e != nil {
		return "", false
	}
	if u.IsAbs() || u.Host != "" {
		base, _ := url.Parse(w.Base)
		port := func(v *url.URL) string {
			if p := v.Port(); p != "" {
				return p
			}
			if v.Scheme == "http" {
				return "80"
			}
			return "443"
		}
		if u.Scheme != base.Scheme || !strings.EqualFold(u.Hostname(), base.Hostname()) || port(u) != port(base) {
			return "", false
		}
	}
	p := u.EscapedPath()
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "", false
	}
	return p, true
}

// OnClose adds f to what Close does: a logout, for instance. The last added
// runs first.
func (w *Web) OnClose(f func(ctx context.Context)) { w.onClose = append(w.onClose, f) }

// Close ends the session: it runs the OnClose functions, the last added first
// and all within three seconds, forgets the Redfish token and drops idle
// connections. It is safe to call twice.
func (w *Web) Close() {
	w.closeOnce.Do(func() {
		ctx, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		for i := len(w.onClose) - 1; i >= 0; i-- {
			w.onClose[i](ctx)
		}
		w.RedfishToken = ""
		w.Client.CloseIdleConnections()
	})
}
