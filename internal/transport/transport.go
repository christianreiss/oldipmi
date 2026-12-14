// Package transport is how OldIPMI reaches a BMC: the TLS settings, console
// connections, the session with the BMC's web interface and the JNLP files it
// hands out. Every console family goes through it.
//
// Reaching the BMC comes first: OldIPMI is the tool for a server that has
// stopped, so it takes whatever the BMC offers. TLS accepts every version and
// cipher Go still speaks and does not check the certificate (old BMCs carry
// self-signed, expired or foreign ones), and a console or web interface that
// offers only plain text is used as it is.
package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrClientCert is a profile's client certificate that cannot be loaded;
// protocol.ErrorCode gives it its class, for the desktop's hints.
var ErrClientCert = errors.New("cannot load client certificate/key")

// Policy is how a connection profile reaches its BMC
// (protocol.Profile.Policy).
type Policy struct {
	Host string
	// HTTP: try the web interface over plain HTTP first, then HTTPS. Without
	// it, HTTPS comes first.
	HTTP bool
	// ClientCert and ClientKey name the client certificate of console
	// connections.
	ClientCert, ClientKey string
}

// cipherSuites are all the TLS 1.0-1.2 suites Go implements, the insecure
// ones included: old BMCs offer nothing else. (Go orders them itself.)
var cipherSuites = func() []uint16 {
	var ids []uint16
	for _, s := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
		ids = append(ids, s.ID)
	}
	return ids
}()

// TLSConfig is the TLS configuration for p's host: any TLS version from 1.0
// and any cipher suite Go has, without checking the BMC's certificate.
func TLSConfig(p Policy) *tls.Config {
	return &tls.Config{
		ServerName:         p.Host,
		MinVersion:         tls.VersionTLS10,
		CipherSuites:       cipherSuites,
		InsecureSkipVerify: true, // old BMCs: self-signed, expired or for another name
	}
}

// ValidateHost refuses what is not a bare host name or address, such as a URL.
func ValidateHost(host string) error {
	if host == "" || strings.ContainsAny(host, "/\\@?#\x00\r\n ") {
		return fmt.Errorf("enter a BMC hostname or IP address without a URL")
	}
	return nil
}

// Wire is a console connection. WritePacket writes a packet whole, one writer
// at a time.
type Wire struct {
	net.Conn
	mu sync.Mutex
}

func (w *Wire) WritePacket(b []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	for len(b) > 0 {
		n, e := w.Write(b)
		if e != nil {
			return e
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// Dial opens a console connection to port on p's host: TLS, with p's client
// certificate if it names one, or plain TCP if secure is false.
func Dial(ctx context.Context, p Policy, port int, secure bool) (*Wire, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid console port")
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	addr := net.JoinHostPort(p.Host, strconv.Itoa(port))
	var c net.Conn
	var err error
	if secure {
		tc := TLSConfig(p)
		if p.ClientCert != "" || p.ClientKey != "" {
			cert, e := tls.LoadX509KeyPair(p.ClientCert, p.ClientKey)
			if e != nil {
				return nil, ErrClientCert
			}
			tc.Certificates = []tls.Certificate{cert}
		}
		c, err = (&tls.Dialer{NetDialer: d, Config: tc}).DialContext(ctx, "tcp", addr)
	} else {
		c, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	return &Wire{Conn: c}, nil
}

// UpgradeTLS starts TLS on a connection that began in plain text, as the
// Avocent console does after its session setup. It sends no client
// certificate.
func UpgradeTLS(ctx context.Context, raw net.Conn, p Policy) (net.Conn, error) {
	t := tls.Client(raw, TLSConfig(p))
	return t, t.HandshakeContext(ctx)
}
