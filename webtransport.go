package zip

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
	zapquic "zap-proto.io/go/transport/quic"
)

// webTransportServer is the webtransport:// transport: a browser opens a
// WebTransport session and speaks ZAP router envelopes on one stream, and each
// envelope becomes a request to the App's one handler — the handler the ZAP,
// HTTP and unix listeners serve — so there is a single router and a single
// place identity is read.
//
// The address is host:port/path: the UDP bind and the CONNECT path sessions are
// admitted at.
type webTransportServer struct {
	addr      string
	handler   fasthttp.RequestHandler
	cert, key string
	srv       *zapquic.WebTransportServer
	done      chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex // guards srv: set by ListenAndServe, read by Close
}

func (w *webTransportServer) applyConfig(cfg Config) { w.cert, w.key = cfg.CertFile, cfg.KeyFile }

func (w *webTransportServer) ListenAndServe() error {
	bind, path, ok := strings.Cut(w.addr, "/")
	if !ok || path == "" {
		return errors.New("zip: webtransport address must name a path: host:port/path")
	}
	cert, err := tls.LoadX509KeyPair(w.cert, w.key)
	if err != nil {
		return err
	}
	srv, err := zapquic.ListenWebTransport(bind, &tls.Config{Certificates: []tls.Certificate{cert}}, "/"+path, w.open)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.srv = srv
	w.mu.Unlock()
	<-w.done
	return nil
}

func (w *webTransportServer) Close() error {
	w.closeOnce.Do(func() { close(w.done) })
	w.mu.Lock()
	srv := w.srv
	w.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}

// open admits a session and returns what answers its envelopes. The session
// path is the route every envelope is sent to; the CONNECT request's headers
// are NOT carried over, because a browser page chooses them and identity
// headers are the gateway's to set, not the page's.
func (w *webTransportServer) open(r *http.Request, sess *zapquic.Session) transport.Dispatch {
	target := r.URL.RequestURI()
	var remote net.Addr
	if a, err := net.ResolveUDPAddr("udp", r.RemoteAddr); err == nil {
		remote = a
	}
	var mu sync.Mutex
	var bearer []byte // the IAM token: presented on the first envelope, held for the session
	return func(env []byte) ([]byte, error) {
		call, err := rpc.ParseRequest(env)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		if len(call.Cap) > 0 {
			bearer = append(bearer[:0], call.Cap...)
		}
		token := string(bearer)
		mu.Unlock()
		if !headerSafe(token) {
			return rpc.BuildResponse(rpc.StatusUnauthorized, call.PromiseID, nil), nil
		}

		var rc fasthttp.RequestCtx
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI(target)
		req.Header.Set("X-Zap-Method", strconv.FormatUint(uint64(call.Method), 10))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.SetBody(call.Payload)
		rc.Init(&req, remote, nil)
		rc.SetUserValue(pushKey{}, pusher{sess, call.PromiseID})
		w.handler(&rc)
		if rc.Response.IsBodyStream() {
			// A stream has no end an envelope could carry.
			rc.Response.CloseBodyStream()
			return rpc.BuildResponse(fasthttp.StatusNotImplemented, call.PromiseID, nil), nil
		}
		return rpc.BuildResponse(uint32(rc.Response.StatusCode()), call.PromiseID, rc.Response.Body()), nil
	}
}

// headerSafe reports whether a token can ride a header value: printable ASCII,
// no CR or LF to end the header early.
func headerSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// pushKey names the request-scoped slot holding the session a request arrived on.
type pushKey struct{}

type pusher struct {
	sess      *zapquic.Session
	promiseID uint32
}

// Pusher is the way a handler answers a request more than once. It returns a
// function that writes an envelope under THIS request's promise — the
// subscription id the client registered — and the channel that closes when the
// session ends. ok is false for a request that did not arrive over a
// webtransport:// session. The function outlives the handler and the Ctx; it is
// safe from any goroutine.
func (c *Ctx) Pusher() (push func(status int, body []byte) error, done <-chan struct{}, ok bool) {
	p, ok := c.fc.RequestCtx().UserValue(pushKey{}).(pusher)
	if !ok {
		return nil, nil, false
	}
	return func(status int, body []byte) error {
		return p.sess.Push(p.promiseID, uint32(status), body)
	}, p.sess.Done(), true
}
