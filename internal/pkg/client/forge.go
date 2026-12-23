// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	forge "github.com/hanzoai/git/modules/actions/runner"

	log "github.com/sirupsen/logrus"
	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"
)

// Forge is a live handle to one Factory instance. Direct calls use zip.Call
// addressed by the op's name; calls through HANZO_RUNNER_BROKER use HTTP JSON
// at POST /v1/runner/<op>, which is what the pod/host broker sidecar serves.
type Forge struct {
	address    string // as configured, and what a job is told its Factory address is
	uuid       string // the handle Factory gave this runner; empty until it registers
	tokens     Tokens // the owner's credential the runner runs with
	broker     string // non-empty when reaching Factory through HANZO_RUNNER_BROKER (/v1/runner/<op> JSON)
	brokerHTTP *http.Client
	conn       *zip.Conn
	wire       *wire
}

var _ Client = (*Forge)(nil)

// New returns a handle to Factory at address. Every call carries the access
// token tokens gives for it, and uuid, the handle Factory gave this runner when it
// registered (empty while registering); wait bounds a call, and insecure accepts a
// certificate this host does not trust.
func New(address, uuid string, tokens Tokens, insecure bool, wait time.Duration) (*Forge, error) {
	// A pod's runner reaches Factory through its broker (HTTP JSON at /v1/runner/<op>),
	// and tells its jobs Factory's own address: artifacts and the like are the job's to
	// fetch, with the job's own token.
	if b := BrokerFromEnv(); b != "" {
		u, err := url.Parse(b)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("broker address %q is not an absolute URL", b)
		}
		return &Forge{
			address:    address,
			uuid:       uuid,
			tokens:     tokens,
			broker:     strings.TrimRight(b, "/"),
			brokerHTTP: &http.Client{Timeout: wait},
		}, nil
	}
	conn, w, err := dial(address, insecure, wait)
	if err != nil {
		return nil, err
	}
	return &Forge{address: address, uuid: uuid, tokens: tokens, conn: conn, wire: w}, nil
}

func callBroker[In, Out any](ctx context.Context, f *Forge, op string, in *In) (*Out, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("broker encode %s: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.broker+"/v1/runner/"+op, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if f.uuid != "" {
		req.Header.Set("x-runner-uuid", f.uuid)
	}
	resp, err := f.brokerHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNoContent {
		return new(Out), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, zip.Errorf(resp.StatusCode, "broker %s: %s", op, msg)
	}
	out := new(Out)
	if len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return nil, fmt.Errorf("broker decode %s: %w", op, err)
		}
	}
	return out, nil
}

// credential is what a call presents: the owner's bearer, and which of its runners is
// calling.
func (f *Forge) credential(ctx context.Context) (forge.Credential, error) {
	token, err := f.tokens.Token(ctx)
	if err != nil {
		return forge.Credential{}, err
	}
	return forge.Credential{UUID: f.uuid, Token: "Bearer " + token}, nil
}

func (f *Forge) Address() string { return f.address }

// scheme names the wire a runner reaches its forge over: ordinary HTTP, with a
// ceiling on the wait and the operator's answer on certificates.
//
// It is the runner's own scheme rather than "http" and "https" because
// declaring a transport REPLACES the one registered under that name. Taking
// those two names would leave the process able to dial plain HTTP through zip
// and no longer able to serve it — a capability removed at a distance from
// whatever asked for it next.
const scheme = "forge"

// dial resolves the configured address to the wire the runner speaks over it.
//
// The ceiling is not optional: a call is not cancellable once it is on the wire
// — a context deadline fails it before the first byte and never after — so a
// forge that accepts a connection and then says nothing would hold the poll
// loop for as long as it liked.
func dial(address string, insecure bool, wait time.Duration) (*zip.Conn, *wire, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return nil, nil, fmt.Errorf("forge address %q is not an absolute URL", address)
	}
	secure := u.Scheme == "https"
	var w *wire // zip.Dial dials the transport before it returns
	zip.RegisterTransport(scheme, zip.Transport{Dial: func(addr string) zip.Client {
		w = &wire{HostClient: &fasthttp.HostClient{
			Addr:                   port(addr, secure),
			IsTLS:                  secure,
			TLSConfig:              verify(insecure),
			DisablePathNormalizing: true,
			ReadTimeout:            wait,
			WriteTimeout:           wait,
		}, failed: map[string]error{}}
		return w
	}})
	// Host only: the op plane answers at the root of the forge, and a dialer
	// cannot use a path.
	conn, err := zip.Dial(scheme + "://" + u.Host)
	return conn, w, err
}

// wire is the HTTP client a forge is reached over. It states the request's
// scheme as the client's own: zip addresses a call by host and path and leaves
// the URI's scheme at fasthttp's default, http, and a HostClient with IsTLS
// refuses a request whose scheme says otherwise ("can't follow redirects to a
// different protocol") before it dials, so an https forge was unreachable. And
// it keeps each op's last transport error as the transport gave it: zip.Call
// reports one as text, and whether a call left this host (unsent) is read from
// the error's type.
type wire struct {
	*fasthttp.HostClient
	mu     sync.Mutex
	failed map[string]error // by the op's path; nil once a call reached the forge
}

func (c *wire) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	if c.IsTLS {
		req.URI().SetScheme("https")
	} else {
		req.URI().SetScheme("http")
	}
	err := c.HostClient.Do(req, resp)
	c.mu.Lock()
	c.failed[string(req.URI().Path())] = err
	c.mu.Unlock()
	return err
}

// last is the transport error of op's last call, nil when it reached the forge.
func (c *wire) last(op string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed[zip.CallPath+op]
}

// unsent reports whether err, a call's transport error, came before the request
// left this host: the forge's name did not resolve, or no connection to it was
// made. The forge saw nothing of such a call. A failure once the request was
// written — a reply that did not come in time, a connection closed or reset
// before the answer — is not unsent: the forge may have acted on it.
func unsent(err error) bool {
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case err == nil:
		return false
	case errors.As(err, &dns):
		return true
	case errors.As(err, &op):
		return op.Op == "dial"
	}
	return errors.Is(err, fasthttp.ErrDialTimeout)
}

// port defaults the port a URL usually omits and a dialer never can.
func port(addr string, secure bool) string {
	if strings.LastIndex(addr, ":") > strings.LastIndex(addr, "]") {
		return addr
	}
	if secure {
		return addr + ":443"
	}
	return addr + ":80"
}

func verify(insecure bool) *tls.Config {
	if insecure {
		return &tls.Config{InsecureSkipVerify: true} //nolint:gosec // the operator asked for it
	}
	return nil
}

func (f *Forge) Register(ctx context.Context, in *forge.RegisterIn) (*forge.RegisterOut, error) {
	if f.broker != "" {
		return callBroker[forge.RegisterIn, forge.RegisterOut](ctx, f, "register", in)
	}
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[forge.RegisterIn, forge.RegisterOut](ctx, f.conn, "post_runner_register", in))
}

// declareTries is how many times Declare is sent when it never leaves this
// host, declareStep how much longer each wait between is than the last: 2, 4,
// 6, 8 and 10 s.
const (
	declareTries = 6
	declareStep  = 2 * time.Second
)

// Declare is sent again when it never left this host (unsent): a pod's network
// may not answer at its first moment, and a daemon that fails to declare exits.
// Declaring is idempotent, and an unsent declare was never seen; any answer
// Factory gave, and any failure after the request was sent, is returned at once.
func (f *Forge) Declare(ctx context.Context, in *forge.DeclareIn) (*forge.DeclareOut, error) {
	if f.broker != "" {
		for try := 1; ; try++ {
			out, err := callBroker[forge.DeclareIn, forge.DeclareOut](ctx, f, "declare", in)
			if err == nil || try == declareTries || !unsent(err) {
				return out, err
			}
			wait := time.Duration(try) * declareStep
			log.WithError(err).Warnf("declare: broker was not reached (try %d of %d); again in %s", try, declareTries, wait)
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(wait):
			}
		}
	}
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	const op = "post_runner_declare"
	for try := 1; ; try++ {
		out, err := take(zip.Call[forge.DeclareIn, forge.DeclareOut](ctx, f.conn, op, in))
		if err == nil || try == declareTries || !unsent(f.wire.last(op)) {
			return out, err
		}
		wait := time.Duration(try) * declareStep
		log.WithError(err).Warnf("declare: the forge was not reached (try %d of %d); again in %s", try, declareTries, wait)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

func (f *Forge) Task(ctx context.Context, in *forge.TaskIn) (*forge.TaskOut, error) {
	if f.broker != "" {
		return callBroker[forge.TaskIn, forge.TaskOut](ctx, f, "task", in)
	}
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[forge.TaskIn, forge.TaskOut](ctx, f.conn, "post_runner_task", in))
}

func (f *Forge) State(ctx context.Context, in *forge.StateIn) (*forge.StateOut, error) {
	if f.broker != "" {
		return callBroker[forge.StateIn, forge.StateOut](ctx, f, "state", in)
	}
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[forge.StateIn, forge.StateOut](ctx, f.conn, "post_runner_state", in))
}

func (f *Forge) Log(ctx context.Context, in *forge.LogIn) (*forge.LogOut, error) {
	if f.broker != "" {
		return callBroker[forge.LogIn, forge.LogOut](ctx, f, "log", in)
	}
	cred, err := f.credential(ctx)
	if err != nil {
		return nil, err
	}
	in.Credential = cred
	return take(zip.Call[forge.LogIn, forge.LogOut](ctx, f.conn, "post_runner_log", in))
}

// take gives the caller a reply it owns.
//
// ZAP reads text and bytes without copying — zap.Object.Text is an
// unsafe.String over the message — and zip.Call decodes the reply and then
// hands the response object back to fasthttp's pool. Every string a reply
// carries therefore points into memory the next call writes over. Measured on
// this wire: a runner token registered as "runner-secret" read back
// "1.2.3r-secret" one call later, the version string of the call in between
// laid over its first five bytes, and the forge answered 401 to a runner that
// was registered.
//
// So a reply is copied here, at the one door replies come through, and nothing
// downstream has to know where its strings came from.
func take[Out any](out *Out, err error) (*Out, error) {
	if out != nil {
		own(reflect.ValueOf(out).Elem())
	}
	var fault *zip.HTTPError
	if errors.As(err, &fault) {
		fault.Code, fault.Msg = strings.Clone(fault.Code), strings.Clone(fault.Msg)
	}
	return out, err
}

// own replaces every string and every []byte reachable from v with a copy.
func own(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		if v.CanSet() && v.Len() > 0 {
			v.SetString(strings.Clone(v.String()))
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			if v.CanSet() {
				v.SetBytes(bytes.Clone(v.Bytes()))
			}
			return
		}
		fallthrough
	case reflect.Array:
		for i := range v.Len() {
			own(v.Index(i))
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			own(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			own(v.Field(i))
		}
	}
}
