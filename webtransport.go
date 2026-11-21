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
	w.srv = srv
	<-w.done
	return nil
}

func (w *webTransportServer) Close() error {
	w.closeOnce.Do(func() { close(w.done) })
	if w.srv == nil {
		return nil
	}
	return w.srv.Close()
}

// open admits a session and returns what answers its envelopes. The session
// path is the route every envelope is sent to; the CONNECT request's headers
// are NOT carried over, because a browser page chooses them and identity
// headers are the gateway's to set, not the page's.
func (w *webTransportServer) open(r *http.Request) transport.Dispatch {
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
