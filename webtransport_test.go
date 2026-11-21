package zip

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"zap-proto.io/go/rpc"
	zapquic "zap-proto.io/go/transport/quic"
)

func certFiles(t *testing.T) (cert, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "zip-wt-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}, &x509.Certificate{}, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// A browser's session reaches the App's one handler over a real HTTP/3
// handshake: the first envelope's cap becomes the Authorization header of every
// request on the session, the payload is the body, and the status and body come
// back in the response envelope.
func TestWebTransportServesTheAppsHandler(t *testing.T) {
	cert, key := certFiles(t)
	app := New(Config{AppName: "wt", CertFile: cert, KeyFile: key})
	app.Raw("POST", "/v1/zap/:id", func(c *Ctx) error {
		if string(c.Body()) == "events" {
			push, done, ok := c.Pusher()
			if !ok {
				return c.String(500, "no session")
			}
			go func() {
				for _, e := range []string{"e1", "e2"} {
					select {
					case <-done:
						return
					default:
					}
					_ = push(200, []byte(e))
				}
			}()
			return c.String(200, "sub")
		}
		return c.String(200, c.Param("id")+"|"+c.Header("Authorization")+"|"+c.Header("X-Zap-Method")+"|"+string(c.Body()))
	})
	app.Raw("POST", "/v1/zap/:id/nope", func(c *Ctx) error { return c.String(403, "no") })

	port := freeUDPPort(t)
	h, err := Serve(app, "webtransport://127.0.0.1:"+strconv.Itoa(port)+"/v1/zap/cell")
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := "https://127.0.0.1:" + strconv.Itoa(port) + "/v1/zap/cell"
	var st interface {
		Write([]byte) (int, error)
		Read([]byte) (int, error)
	}
	var closeSession func() error
	for ctx.Err() == nil { // the UDP socket binds a moment after Serve returns
		s, c, err := zapquic.DialWebTransport(ctx, url, &tls.Config{InsecureSkipVerify: true}, nil)
		if err == nil {
			st, closeSession = s, c
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st == nil {
		t.Fatal("never connected")
	}
	defer closeSession()

	ask := func(call rpc.Call) rpc.Response {
		if err := zapquic.WriteEnvelope(st, rpc.BuildRequest(call)); err != nil {
			t.Fatal(err)
		}
		env, err := zapquic.ReadEnvelope(st)
		if err != nil {
			t.Fatal(err)
		}
		r, err := rpc.ParseResponse(env)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := ask(rpc.Call{Method: 3, PromiseID: 1, Cap: []byte("tok"), Payload: []byte("a")}); r.Status != 200 || string(r.Body) != "cell|Bearer tok|3|a" {
		t.Fatalf("first = %d %q", r.Status, r.Body)
	}
	// The bearer is the session's, not the envelope's.
	if r := ask(rpc.Call{Method: 0, PromiseID: 2, Payload: []byte("b")}); r.PromiseID != 2 || string(r.Body) != "cell|Bearer tok|0|b" {
		t.Fatalf("second = %d %q", r.PromiseID, r.Body)
	}
	// A handler keeps the session's pusher and writes under its promise.
	if err := zapquic.WriteEnvelope(st, rpc.BuildRequest(rpc.Call{PromiseID: 4, Payload: []byte("events")})); err != nil {
		t.Fatal(err)
	}
	var got []string
	for len(got) < 3 {
		env, err := zapquic.ReadEnvelope(st)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := rpc.ParseResponse(env)
		if r.PromiseID != 4 || r.Status != 200 {
			t.Fatalf("envelope %d/%d", r.PromiseID, r.Status)
		}
		got = append(got, string(r.Body))
	}
	if got[0] != "sub" || got[1] != "e1" || got[2] != "e2" {
		// the pushes may land before the ack; all three must arrive under the promise
		seen := map[string]bool{got[0]: true, got[1]: true, got[2]: true}
		if !seen["sub"] || !seen["e1"] || !seen["e2"] {
			t.Fatalf("got %v", got)
		}
	}
	// A token that cannot be a header value is refused, never forwarded.
	if r := ask(rpc.Call{PromiseID: 3, Cap: []byte("x\r\nX-Hanzo-Admin: 1")}); r.Status != rpc.StatusUnauthorized {
		t.Fatalf("injected cap = %d, want 401", r.Status)
	}
}

// The listener cannot start without the certificate or a path to admit
// sessions at.
func TestWebTransportNeedsCertAndPath(t *testing.T) {
	app := New(Config{AppName: "wt"})
	app.Raw("GET", "/x", func(c *Ctx) error { return nil })
	for _, addr := range []string{"webtransport://127.0.0.1:0/zap", "webtransport://127.0.0.1:0"} {
		a := New(Config{AppName: "wt"})
		a.Raw("GET", "/x", func(c *Ctx) error { return nil })
		done := make(chan error, 1)
		go func() { done <- a.Listen(addr) }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: served without a certificate or path", addr)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: still serving", addr)
			_ = a.Shutdown()
		}
	}
}
