// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	forge "github.com/hanzoai/git/modules/actions/runner"
	"github.com/hanzoai/git-runner/internal/pkg/broker"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"
)

// TestOpNames pins the five names this client sends against zip's own
// derivation from the route the forge registers. The address and the name are
// one registration on the forge's side; this is what keeps them one on ours.
func TestOpNames(t *testing.T) {
	for name, op := range map[string]string{
		"register": "post_runner_register",
		"declare":  "post_runner_declare",
		"task":     "post_runner_task",
		"state":    "post_runner_state",
		"log":      "post_runner_log",
	} {
		assert.Equal(t, op, zip.ID("POST", "/v1/runner/"+name))
	}
}

// forgeDouble serves the five ops the way the forge does — typed, on the zip
// app's op plane — so the exchange under test is a real encode, a real socket
// and a real decode rather than a stand-in for one.
func forgeDouble(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return forgeDoubleAt(t, addr)
}

// forgeDoubleAt is forgeDouble serving at addr.
func forgeDoubleAt(t *testing.T, addr string) string {
	t.Helper()

	app := zip.New(zip.Config{})
	app.Post("/v1/runner/register", func(_ context.Context, in *forge.RegisterIn) (*forge.RegisterOut, error) {
		if in.Token != "Bearer iam-token" || in.UUID != "" {
			return nil, zip.Errorf(401, "unregistered runner")
		}
		return &forge.RegisterOut{Runner: forge.Identity{
			ID: 3, UUID: "3c921fce", Name: in.Name, Labels: in.Labels,
		}}, nil
	})
	app.Post("/v1/runner/declare", func(_ context.Context, in *forge.DeclareIn) (*forge.DeclareOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		return &forge.DeclareOut{Runner: forge.Identity{UUID: in.UUID, Version: in.Version, Labels: in.Labels}}, nil
	})
	app.Post("/v1/runner/task", func(_ context.Context, in *forge.TaskIn) (*forge.TaskOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		if in.Queue == 41 { // the queue has not moved: no work, and say where it stands
			return &forge.TaskOut{Queue: 41}, nil
		}
		return &forge.TaskOut{Queue: in.Queue, Task: &forge.Task{
			ID:       17,
			Workflow: []byte("on: push"),
			Context:  forge.Context{Repository: "hanzoai/git", Event: []byte(`{"ref":"refs/heads/main"}`)},
			Secrets:  []forge.Pair{{Name: "GIT_TOKEN", Value: "t"}},
			Needs:    []forge.Need{{Job: "build", Result: forge.Success, Outputs: []forge.Pair{{Name: "o", Value: "v"}}}},
		}}, nil
	})
	app.Post("/v1/runner/state", func(_ context.Context, in *forge.StateIn) (*forge.StateOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		stored := make([]string, 0, len(in.Outputs))
		for _, o := range in.Outputs {
			stored = append(stored, o.Name)
		}
		return &forge.StateOut{State: in.State, Stored: stored}, nil
	})
	app.Post("/v1/runner/log", func(_ context.Context, in *forge.LogIn) (*forge.LogOut, error) {
		if err := seen(in.Credential); err != nil {
			return nil, err
		}
		// Echoed back, so the caller can prove a timestamp survived the wire.
		return &forge.LogOut{Ack: in.Lines[0].Time}, nil
	})

	stopped := make(chan error, 1)
	go func() { stopped <- app.Listen("http://" + addr) }()
	t.Cleanup(func() { _ = app.Shutdown() })

	// Wait for the listener rather than sleeping a guess, and say why if it
	// never arrives instead of only that it did not.
	require.Eventually(t, func() bool {
		select {
		case err := <-stopped:
			require.NoError(t, err, "the forge double stopped before it answered")
		default:
		}
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		return c.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)

	return "http://" + addr
}

func seen(c forge.Credential) error {
	if c.UUID != "3c921fce" || c.Token != "Bearer iam-token" {
		return zip.Errorf(401, "unregistered runner")
	}
	return nil
}

// account is an owner whose token is whatever it is told.
type account string

func (a account) Token(context.Context) (string, error) { return string(a), nil }

func TestForge(t *testing.T) {
	address := forgeDouble(t)
	ctx := context.Background()

	// Registering presents the owner's bearer and no runner handle yet:
	// the handle is what it is for.
	blank, err := New(address, "", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, address, blank.Address())

	out, err := blank.Register(ctx, &forge.RegisterIn{Name: "evo", Labels: []string{"self-hosted"}})
	require.NoError(t, err)
	assert.Equal(t, "3c921fce", out.Runner.UUID)

	f, err := New(address, out.Runner.UUID, account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)

	t.Run("the credential is presented without a caller filling it in", func(t *testing.T) {
		got, err := f.Declare(ctx, &forge.DeclareIn{Version: "1.2.3", Labels: []string{"rocm"}})
		require.NoError(t, err)
		assert.Equal(t, "3c921fce", got.Runner.UUID)
		assert.Equal(t, "1.2.3", got.Runner.Version)
	})

	t.Run("a task crosses whole", func(t *testing.T) {
		got, err := f.Task(ctx, &forge.TaskIn{Queue: 42})
		require.NoError(t, err)
		require.NotNil(t, got.Task)
		assert.Equal(t, int64(17), got.Task.ID)
		assert.Equal(t, "hanzoai/git", got.Task.Context.Repository)
		assert.JSONEq(t, `{"ref":"refs/heads/main"}`, string(got.Task.Context.Event))
		assert.Equal(t, []forge.Pair{{Name: "GIT_TOKEN", Value: "t"}}, got.Task.Secrets)
		require.Len(t, got.Task.Needs, 1)
		assert.Equal(t, "build", got.Task.Needs[0].Job)
		assert.Equal(t, forge.Success, got.Task.Needs[0].Result)
		assert.Equal(t, []forge.Pair{{Name: "o", Value: "v"}}, got.Task.Needs[0].Outputs)
	})

	// A forge with nothing queued answers, and a nil Task is how it says so.
	// The wire rebuilds an all-zero struct pointer as nil, so a task must never
	// be recognised by anything but this.
	t.Run("no work is a nil task and not an error", func(t *testing.T) {
		got, err := f.Task(ctx, &forge.TaskIn{Queue: 41})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Nil(t, got.Task)
		assert.Equal(t, int64(41), got.Queue)
	})

	t.Run("state carries outputs and reports what was stored", func(t *testing.T) {
		started := time.Now().UnixNano()
		got, err := f.State(ctx, &forge.StateIn{
			State:   forge.State{ID: 17, Result: forge.Success, Started: started},
			Outputs: []forge.Pair{{Name: "digest", Value: "sha256:1"}},
		})
		require.NoError(t, err)
		assert.Equal(t, forge.Success, got.State.Result)
		assert.Equal(t, started, got.State.Started, "a timestamp must survive the wire exactly")
		assert.Equal(t, []string{"digest"}, got.Stored)
	})

	// Nanoseconds, because the stored log format keeps 100ns ticks: a
	// millisecond timestamp would round every line the log viewer renders.
	t.Run("a log line keeps its nanosecond", func(t *testing.T) {
		at := time.Date(2026, 9, 6, 12, 0, 0, 123456789, time.UTC).UnixNano()
		got, err := f.Log(ctx, &forge.LogIn{Task: 17, Lines: []forge.Line{{Time: at, Content: "hello"}}, Last: true})
		require.NoError(t, err)
		assert.Equal(t, at, got.Ack)
	})

	t.Run("a refusal arrives as the status the forge chose", func(t *testing.T) {
		wrong, err := New(address, "3c921fce", account("stale"), false, 5*time.Second)
		require.NoError(t, err)
		_, err = wrong.Task(ctx, &forge.TaskIn{})
		require.Error(t, err)
		var fault *zip.HTTPError
		require.True(t, errors.As(err, &fault))
		assert.Equal(t, 401, fault.Status)
		assert.Equal(t, "unregistered runner", fault.Msg)
	})
}

func TestNewRefusesAnAddressItCannotDial(t *testing.T) {
	for _, address := range []string{"", "git.hanzo.ai", "://nope"} {
		_, err := New(address, "", account("iam-token"), false, time.Second)
		assert.Error(t, err, "address %q", address)
	}
}

// TestOwn pins the copy that take() makes, without depending on when a pool
// happens to hand the same buffer out twice.
//
// It builds the value zap builds — strings that are views onto the message —
// and then writes over the message, which is what the next call does with a
// pooled response. A reply the caller owns is unchanged; one that still points
// at the wire is not.
func TestOwn(t *testing.T) {
	msg := []byte("runner-secretrefs/heads/main")
	view := func(at, n int) string { return unsafe.String(&msg[at], n) }

	out := &forge.TaskOut{Task: &forge.Task{
		Context: forge.Context{Ref: view(13, 15), Event: msg[13:]},
		Secrets: []forge.Pair{{Name: "GIT_TOKEN", Value: view(0, 13)}},
		Needs:   []forge.Need{{Job: view(0, 6), Result: forge.Success}},
	}}
	own(reflect.ValueOf(out).Elem())

	copy(msg, "1.2.31.2.31.2.31.2.31.2.31.2.3")

	assert.Equal(t, "refs/heads/main", out.Task.Context.Ref)
	assert.Equal(t, "refs/heads/main", string(out.Task.Context.Event))
	assert.Equal(t, "runner-secret", out.Task.Secrets[0].Value)
	assert.Equal(t, "runner", out.Task.Needs[0].Job)
}

// A declare that never left this host — no name resolved, no connection made —
// is sent again, 2 s later and longer each time; the forge never saw it.
func TestADeclareThatNeverLeftIsSentAgain(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close()) // nothing listens: the first declare is refused at dial

	f, err := New("http://"+addr, "3c921fce", account("iam-token"), false, 5*time.Second)
	require.NoError(t, err)
	type result struct {
		out *forge.DeclareOut
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		out, err := f.Declare(context.Background(), &forge.DeclareIn{Version: "1.2.3"})
		done <- result{out, err}
	}()
	time.Sleep(300 * time.Millisecond)
	forgeDoubleAt(t, addr)
	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "3c921fce", got.out.Runner.UUID)
	assert.GreaterOrEqual(t, time.Since(start), declareStep, "declared without waiting out a refused dial")
}

// A declare the forge answered, or one sent whose answer did not come, is not
// sent again: the forge may have acted on it.
func TestADeclareThatWasSentIsNotSentAgain(t *testing.T) {
	t.Run("an answer", func(t *testing.T) {
		f, err := New(forgeDouble(t), "3c921fce", account("stale"), false, 5*time.Second)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.Declare(context.Background(), &forge.DeclareIn{Version: "1.2.3"})
		var fault *zip.HTTPError
		require.ErrorAs(t, err, &fault)
		assert.Equal(t, 401, fault.Status)
		assert.Less(t, time.Since(start), declareStep)
	})
	t.Run("no answer after the request was sent", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		var got atomic.Int32
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				got.Add(1)
				go func() { _, _ = io.Copy(io.Discard, c) }() // reads the request, never answers
			}
		}()
		f, err := New("http://"+l.Addr().String(), "3c921fce", account("iam-token"), false, 300*time.Millisecond)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.Declare(context.Background(), &forge.DeclareIn{Version: "1.2.3"})
		require.Error(t, err)
		assert.Less(t, time.Since(start), declareStep, "a declare that was sent waited to be sent again")
		assert.Equal(t, int32(1), got.Load())
	})
}

// unsent is decided by the error's type, never its text.
func TestUnsentIsTheErrorsType(t *testing.T) {
	read := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&net.DNSError{Err: "i/o timeout", Name: "factory.hanzo.ai", IsTimeout: true}, true},
		{&net.OpError{Op: "dial", Net: "tcp4", Err: &net.DNSError{Err: "no such host", Name: "factory.hanzo.ai"}}, true},
		{fmt.Errorf("error when dialing 104.21.3.9:443: %w", &net.OpError{Op: "dial", Net: "tcp4", Err: syscall.EHOSTUNREACH}), true},
		{fmt.Errorf("error when dialing 104.21.3.9:443: %w", fasthttp.ErrDialTimeout), true},
		{fmt.Errorf("error when reading response headers: %w", read), false},
		{&net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}, false},
		{fasthttp.ErrTimeout, false},
		{fasthttp.ErrConnectionClosed, false},
		{errors.New("lookup factory.hanzo.ai: i/o timeout"), false}, // the words, without the type
		{nil, false},
	} {
		assert.Equal(t, c.want, unsent(c.err), "%v", c.err)
	}
}

// TestForgeViaBroker exercises all five runner operations end-to-end through the
// HTTP JSON broker sidecar (POST /v1/runner/<op> + x-runner-uuid), proving the
// client speaks the exact wire format the broker serves.
func TestForgeViaBroker(t *testing.T) {
	upstream := forgeDouble(t)
	b, err := broker.New(upstream, account("iam-token"), 17)
	require.NoError(t, err)
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)

	t.Setenv("HANZO_RUNNER_BROKER", srv.URL)
	ctx := context.Background()

	blank, err := New(upstream, "", Brokered{}, false, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, upstream, blank.Address(), "jobs still learn the real Factory address, not the loopback broker")

	reg, err := blank.Register(ctx, &forge.RegisterIn{Name: "pod-runner", Labels: []string{"linux-amd64"}})
	require.NoError(t, err)
	assert.Equal(t, "3c921fce", reg.Runner.UUID)

	f, err := New(upstream, reg.Runner.UUID, Brokered{}, false, 5*time.Second)
	require.NoError(t, err)

	decl, err := f.Declare(ctx, &forge.DeclareIn{Version: "9.2.2", Labels: []string{"linux-amd64"}})
	require.NoError(t, err)
	assert.Equal(t, "3c921fce", decl.Runner.UUID)
	assert.Equal(t, "9.2.2", decl.Runner.Version)

	got, err := f.Task(ctx, &forge.TaskIn{Queue: 42})
	require.NoError(t, err)
	require.NotNil(t, got.Task)
	assert.Equal(t, int64(17), got.Task.ID)
	assert.Equal(t, "hanzoai/git", got.Task.Context.Repository)

	empty, err := f.Task(ctx, &forge.TaskIn{Queue: 41})
	require.NoError(t, err)
	assert.Nil(t, empty.Task)
	assert.Equal(t, int64(41), empty.Queue)

	started := time.Now().UnixNano()
	st, err := f.State(ctx, &forge.StateIn{
		State:   forge.State{ID: 17, Result: forge.Success, Started: started},
		Outputs: []forge.Pair{{Name: "digest", Value: "sha256:abc"}},
	})
	require.NoError(t, err)
	assert.Equal(t, forge.Success, st.State.Result)
	assert.Equal(t, started, st.State.Started)
	assert.Equal(t, []string{"digest"}, st.Stored)

	at := time.Date(2026, 12, 23, 2, 0, 0, 123456789, time.UTC).UnixNano()
	logged, err := f.Log(ctx, &forge.LogIn{Task: 17, Lines: []forge.Line{{Time: at, Content: "ok"}}, Last: true})
	require.NoError(t, err)
	assert.Equal(t, at, logged.Ack)

	// A mismatched handle is refused by the broker with 403 as a *zip.HTTPError.
	wrong, err := New(upstream, "wrong-uuid", Brokered{}, false, 5*time.Second)
	require.NoError(t, err)
	_, err = wrong.Task(ctx, &forge.TaskIn{})
	var fault *zip.HTTPError
	require.ErrorAs(t, err, &fault)
	assert.Equal(t, http.StatusForbidden, fault.Status)
}

func TestForgeViaBrokerRejectsInvalidBrokerURL(t *testing.T) {
	for _, bad := range []string{"127.0.0.1:8099", "ftp://127.0.0.1:8099", "://nope"} {
		t.Setenv("HANZO_RUNNER_BROKER", bad)
		_, err := New("https://factory.hanzo.ai", "", Brokered{}, false, time.Second)
		assert.Error(t, err, "broker %q", bad)
	}
}

func TestForgeViaBrokerDeclareRetriesDialFailure(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close()) // closed: first declare fails at dial

	t.Setenv("HANZO_RUNNER_BROKER", "http://"+addr)
	f, err := New("https://factory.hanzo.ai", "3c921fce", Brokered{}, false, 5*time.Second)
	require.NoError(t, err)

	type result struct {
		out *forge.DeclareOut
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		out, err := f.Declare(context.Background(), &forge.DeclareIn{Version: "9.2.2"})
		done <- result{out, err}
	}()
	time.Sleep(300 * time.Millisecond)

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runner/declare" || r.Header.Get("x-runner-uuid") != "3c921fce" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runner":{"uuid":"3c921fce","version":"9.2.2"}}`))
	})}
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "3c921fce", got.out.Runner.UUID)
	assert.GreaterOrEqual(t, time.Since(start), declareStep)
}
