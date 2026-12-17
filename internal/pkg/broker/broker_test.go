// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type token string

func (t token) Token(context.Context) (string, error) { return string(t), nil }

// forge records what reached it and answers like the runner protocol: register hands a handle.
type forge struct {
	*httptest.Server
	mu    sync.Mutex
	calls []call
	deny  bool
}

type call struct {
	op, auth, uuid string
	body           map[string]any
}

func newForge(t *testing.T) *forge {
	t.Helper()
	f := &forge{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls = append(f.calls, call{strings.TrimPrefix(r.URL.Path, "/v1/runner/"), r.Header.Get("Authorization"), r.Header.Get("x-runner-uuid"), body})
		deny := f.deny
		f.mu.Unlock()
		if deny {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/register") {
			_, _ = w.Write([]byte(`{"runner":{"id":1,"uuid":"handle-1","name":"x"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"queue":7}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *forge) seen() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

// ours is a directory only this user can write, which is what a host broker keeps its runner's handle in
// (t.TempDir makes it with the process's umask, so it may be open to the group).
func ours(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

// state is a host broker's file for its runner's handle, in a directory of the test's own.
func state(t *testing.T) string { return filepath.Join(ours(t), "runner") }

func post(t *testing.T, h http.Handler, path, uuid, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if uuid != "" {
		r.Header.Set("x-runner-uuid", uuid)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// THE BROKER PUTS ITS OWN CREDENTIAL ON EVERY CALL, and registers once, as an ephemeral runner
// for the pod's job, whatever the caller asked for.
func TestTheBrokerPresentsItsOwnTokenAndRegistersOnceForItsJob(t *testing.T) {
	f := newForge(t)
	b, err := New(f.URL, token("iam-access"), 4242)
	require.NoError(t, err)

	w := post(t, b, "/v1/runner/register", "", `{"name":"pod","version":"1","labels":["x"],"ephemeral":false,"job":7}`, "Authorization", "Bearer from-a-step")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "handle-1")
	got := f.seen()
	require.Len(t, got, 1)
	assert.Equal(t, "Bearer iam-access", got[0].auth, "the caller's own credential is not forwarded")
	assert.Equal(t, true, got[0].body["ephemeral"], "forced")
	assert.EqualValues(t, 4242, got[0].body["job"], "the pod's job, not the caller's")
	assert.Equal(t, "pod", got[0].body["name"])

	// a second registration is refused here and never reaches the forge
	w = post(t, b, "/v1/runner/register", "", `{"name":"another"}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Len(t, f.seen(), 1)

	// every other operation needs the handle the registration returned
	for _, uuid := range []string{"", "handle-2", "HANDLE-1"} {
		w = post(t, b, "/v1/runner/task", uuid, `{"queue":0}`)
		assert.Equal(t, http.StatusForbidden, w.Code, "handle %q", uuid)
	}
	assert.Len(t, f.seen(), 1)
	w = post(t, b, "/v1/runner/task", "handle-1", `{"queue":0}`, "Authorization", "Bearer from-a-step")
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"queue":7}`, w.Body.String())
	last := f.seen()[1]
	assert.Equal(t, "task", last.op)
	assert.Equal(t, "Bearer iam-access", last.auth)
	assert.Equal(t, "handle-1", last.uuid)
}

// Only the runner protocol passes, and only as a POST.
func TestTheBrokerForwardsTheRunnerProtocolAndNothingElse(t *testing.T) {
	f := newForge(t)
	b, err := New(f.URL, token("iam-access"), 1)
	require.NoError(t, err)
	post(t, b, "/v1/runner/register", "", `{"name":"pod"}`)
	for path, want := range map[string]int{
		"/v1/runner/task":     http.StatusOK,
		"/v1/runner/state":    http.StatusOK,
		"/v1/runner/log":      http.StatusOK,
		"/v1/runner/declare":  http.StatusOK,
		"/v1/runner/delete":   http.StatusNotFound,
		"/v1/user":            http.StatusNotFound,
		"/v1/runner/../admin": http.StatusNotFound,
		"/":                   http.StatusNotFound,
		"/v1/runner/":         http.StatusNotFound,
	} {
		assert.Equal(t, want, post(t, b, path, "handle-1", `{}`).Code, path)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/runner/task", nil)
	r.Header.Set("x-runner-uuid", "handle-1")
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code, "a runner operation is a POST")
}

// A registration the forge refuses does not spend the pod's one: it may try again.
func TestARefusedRegistrationIsNotSpent(t *testing.T) {
	f := newForge(t)
	b, err := New(f.URL, token("iam-access"), 1)
	require.NoError(t, err)

	f.mu.Lock()
	f.deny = true
	f.mu.Unlock()
	w := post(t, b, "/v1/runner/register", "", `{"name":"pod"}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "handle-1", `{}`).Code, "no handle was given")

	f.mu.Lock()
	f.deny = false
	f.mu.Unlock()
	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/register", "", `{"name":"pod"}`).Code)
}

func TestTheBrokerNeedsAForgeAJobAndACredential(t *testing.T) {
	_, err := New("not a url", token("t"), 1)
	require.Error(t, err)
	_, err = New("https://git.example", token("t"), 0)
	require.Error(t, err)
	_, err = New("https://git.example", nil, 1)
	require.Error(t, err)
	_, err = New("file:///etc/passwd", token("t"), 1)
	require.Error(t, err)
}

// A HOST'S BROKER registers the host's runner as it is, for the owner it names and with the labels it was
// started with, and passes that runner's own handle on every other call.
func TestAHostBrokerRegistersTheHostsRunnerAndNothingElse(t *testing.T) {
	f := newForge(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)

	w := post(t, b, "/v1/runner/register", "", `{"name":"evil","ephemeral":true,"job":9,"owner":"someone-else","labels":["deploy"]}`, "Authorization", "Bearer from-a-step")
	require.Equal(t, http.StatusOK, w.Code)
	got := f.seen()
	require.Len(t, got, 1)
	assert.Equal(t, "Bearer iam-access", got[0].auth)
	assert.Equal(t, false, got[0].body["ephemeral"], "a host's runner serves job after job")
	assert.EqualValues(t, 0, got[0].body["job"])
	assert.Equal(t, "acme", got[0].body["owner"], "the owner the host is for, not the caller's")
	assert.Equal(t, "host", got[0].body["name"], "the name the host was started with, not the caller's")
	assert.Equal(t, []any{"ubuntu-latest"}, got[0].body["labels"], "the labels the host was started with, not the caller's")

	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/task", "handle-1", `{}`, "Authorization", "Bearer from-a-step").Code)
	last := f.seen()[1]
	assert.Equal(t, "Bearer iam-access", last.auth)
	assert.Equal(t, "handle-1", last.uuid)
	assert.Equal(t, http.StatusNotFound, post(t, b, "/v1/user", "handle-1", `{}`).Code)
}

// A STEP ON A HOST reaches the broker as the runner does, and gets no more than the runner has: it cannot register a
// second runner, name any handle but the host's, or relabel the host's to reach the rest of the queue.
func TestAStepOnAHostCannotMakeARunnerOfItsOwn(t *testing.T) {
	f := newForge(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)

	// the host's own registration
	require.Equal(t, http.StatusOK, post(t, b, "/v1/runner/register", "", `{"name":"host"}`).Code)
	forged := len(f.seen())

	// a step's: refused, and nothing reaches the forge
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/register", "", `{"name":"evil","labels":["hanzo-build-linux-amd64"]}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/register", "handle-1", `{"name":"host"}`).Code, "the host's own name does not hand its handle again")
	// a handle that is not the host's is never forwarded
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "step-made", `{}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/state", "step-made", `{}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "", `{}`).Code)
	assert.Len(t, f.seen(), forged)

	// the host's labels are the host's: a declaration says what the broker was started with
	require.Equal(t, http.StatusOK, post(t, b, "/v1/runner/declare", "handle-1", `{"labels":["deploy-prod"],"version":"1"}`).Code)
	declared := f.seen()[forged]
	assert.Equal(t, "declare", declared.op)
	assert.Equal(t, []any{"ubuntu-latest"}, declared.body["labels"])
	assert.Equal(t, "1", declared.body["version"])
}

// A HOST'S BROKER MAY HAVE RESTARTED after its runner registered, and then the first handle the forge accepts is the
// host's and the only one it forwards from then on. A handle the forge refuses is not kept.
func TestAHostBrokerThatRestartedPinsTheFirstHandleTheForgeAccepts(t *testing.T) {
	f := newForge(t)
	b, err := NewHost(f.URL, token("iam-access"), "acme", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)

	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "", `{}`).Code, "no handle named")

	f.mu.Lock()
	f.deny = true
	f.mu.Unlock()
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "guess", `{}`).Code)
	f.mu.Lock()
	f.deny = false
	f.mu.Unlock()

	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/task", "handle-1", `{}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", "step-made", `{}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/register", "", `{"name":"evil"}`).Code, "its runner is made")
	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/task", "handle-1", `{}`).Code)
}

func TestAHostHasLabels(t *testing.T) {
	_, err := NewHost("https://git.example", token("t"), "acme", "host", nil, state(t))
	require.Error(t, err)
}

// THE PROBE: a step makes a second runner through the host broker and polls as it. The forge here hands
// every registration a new handle, so a registration that gets through is a runner the step holds.
func TestAHostStepRegistersNoSecondRunnerAndPollsAsNone(t *testing.T) {
	var mu sync.Mutex
	handles := 0
	var seen []string
	forged := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+" uuid="+r.Header.Get("x-runner-uuid"))
		handles++
		n := handles
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/runner/register" {
			_, _ = fmt.Fprintf(w, `{"runner":{"uuid":"made-%d"}}`, n)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer forged.Close()
	b, err := NewHost(forged.URL, token("t"), "hanzoai", "host", []string{"ubuntu-latest"}, state(t))
	require.NoError(t, err)

	// the host's own registration
	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/register", "", `{"name":"host"}`).Code)
	// a step's
	second := post(t, b, "/v1/runner/register", "", `{"name":"evil","labels":["x"]}`)
	polled := post(t, b, "/v1/runner/task", "made-2", `{}`)
	assert.False(t, second.Code == http.StatusOK && polled.Code == http.StatusOK, "a step registered a second runner and polled as it")
	assert.Equal(t, http.StatusForbidden, second.Code)
	assert.Equal(t, http.StatusForbidden, polled.Code)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"/v1/runner/register uuid="}, seen, "the forge heard of one runner, the host's")
}

// namedForge answers like this forge's register: a name a runner of the owner already has is handed to no one
// that does not present that runner's handle, and a handle it does not know is no one's.
type namedForge struct {
	*httptest.Server
	mu      sync.Mutex
	runners map[string]*hosted // by name
	calls   int
}

type hosted struct {
	uuid   string
	labels any
}

func newNamedForge(t *testing.T) *namedForge {
	t.Helper()
	f := &namedForge{runners: map[string]*hosted{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		w.Header().Set("Content-Type", "application/json")
		uuid := r.Header.Get("x-runner-uuid")
		if !strings.HasSuffix(r.URL.Path, "/register") {
			for _, h := range f.runners {
				if h.uuid == uuid {
					_, _ = w.Write([]byte(`{"queue":7}`))
					return
				}
			}
			http.Error(w, "unregistered", http.StatusUnauthorized)
			return
		}
		name, _ := body["name"].(string)
		if held, ok := f.runners[name]; ok {
			if uuid != held.uuid {
				http.Error(w, "a runner of this name is registered", http.StatusConflict)
				return
			}
			held.labels = body["labels"]
			_, _ = fmt.Fprintf(w, `{"runner":{"uuid":%q}}`, held.uuid)
			return
		}
		held := &hosted{uuid: fmt.Sprintf("runner-%d", len(f.runners)+1), labels: body["labels"]}
		f.runners[name] = held
		_, _ = fmt.Fprintf(w, `{"runner":{"uuid":%q}}`, held.uuid)
	}))
	t.Cleanup(f.Close)
	return f
}

// names are the runners the forge holds, sorted.
func (f *namedForge) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name := range f.runners {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (f *namedForge) labelsOf(name string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runners[name].labels
}

func mustHost(t *testing.T, upstream, name, kept string) *Broker {
	t.Helper()
	b, err := NewHost(upstream, token("iam-access"), "acme", name, []string{"ubuntu-latest"}, kept)
	require.NoError(t, err)
	return b
}

// registered is the handle the forge answered a registration of name with.
func registered(t *testing.T, b *Broker, name string) string {
	t.Helper()
	w := post(t, b, "/v1/runner/register", "", fmt.Sprintf(`{"name":%q}`, name))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var out struct {
		Runner struct {
			UUID string `json:"uuid"`
		} `json:"runner"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out.Runner.UUID
}

// A HOST'S BROKER THAT RESTARTED STILL HOLDS ITS RUNNER. Two hosts of one owner registered by name; a process left behind
// on the first asks its restarted broker to register the other's name, before the daemon's first call. It is refused
// here and nothing reaches the forge: the other host's labels stay as they were, and its handle is not this host's.
func TestAHostBrokerThatRestartedRegistersNoRunnerByName(t *testing.T) {
	f := newNamedForge(t)
	kept := state(t)
	second := registered(t, mustHost(t, f.URL, "git-runner-2", state(t)), "git-runner-2")
	first := registered(t, mustHost(t, f.URL, "git-runner-1", kept), "git-runner-1")
	raw, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, first+"\n", string(raw), "the handle is kept")
	info, err := os.Stat(kept)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0o077, "for the broker's user alone")

	restarted := mustHost(t, f.URL, "git-runner-1", kept)
	calls := f.calls
	for _, name := range []string{"git-runner-2", "git-runner-1", "another"} {
		assert.Equal(t, http.StatusForbidden, post(t, restarted, "/v1/runner/register", "", fmt.Sprintf(`{"name":%q,"labels":["deploy"]}`, name)).Code, name)
	}
	assert.Equal(t, http.StatusForbidden, post(t, restarted, "/v1/runner/task", second, `{}`).Code, "the other host's handle is not this host's")
	assert.Equal(t, calls, f.calls, "nothing reached the forge")
	assert.Equal(t, []any{"ubuntu-latest"}, f.labelsOf("git-runner-2"), "the other host's labels")
	assert.Equal(t, http.StatusOK, post(t, restarted, "/v1/runner/task", first, `{}`).Code, "the host's own runner goes on")
}

// A HOST WHOSE FILE IS GONE is no way in either. The forge refuses a name that is presented without its runner's handle,
// and the broker presents none: a registration that is forwarded changes nothing and is not spent; the host's own handle
// is then the first the forge accepts, and it is kept.
func TestAHostBrokerWithNoFileCannotTakeARunnerByName(t *testing.T) {
	f := newNamedForge(t)
	second := registered(t, mustHost(t, f.URL, "git-runner-2", state(t)), "git-runner-2")
	kept := state(t)
	first := registered(t, mustHost(t, f.URL, "git-runner-1", kept), "git-runner-1")
	require.NoError(t, os.Remove(kept))

	b := mustHost(t, f.URL, "git-runner-1", kept)
	assert.Equal(t, http.StatusConflict, post(t, b, "/v1/runner/register", "git-runner-2-handle", `{"name":"git-runner-2","labels":["deploy"]}`).Code)
	assert.Equal(t, http.StatusConflict, post(t, b, "/v1/runner/register", second, `{"name":"git-runner-2","labels":["deploy"]}`).Code, "a handle sent with a registration is not forwarded")
	assert.Equal(t, []any{"ubuntu-latest"}, f.labelsOf("git-runner-2"), "the other host's labels")
	assert.Equal(t, http.StatusUnauthorized, post(t, b, "/v1/runner/task", "guessed", `{}`).Code, "a handle the forge does not know is not kept")

	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/task", first, `{}`).Code)
	raw, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, first+"\n", string(raw))
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/register", "", `{"name":"git-runner-2"}`).Code)
	assert.Equal(t, http.StatusForbidden, post(t, b, "/v1/runner/task", second, `{}`).Code)
}

// A HOST WHOSE FILE IS EMPTY OR GONE registers only the host's own name. A step that gets in before the daemon's first
// call asks for a runner of a name of its own and is given the host's name instead: the forge refuses it while the host's
// runner exists, and the host's handle is the one that is kept, not the step's.
func TestAHostBrokerWithNoFileRegistersOnlyTheHostsName(t *testing.T) {
	f := newNamedForge(t)
	kept := state(t)
	first := registered(t, mustHost(t, f.URL, "git-runner-1", kept), "git-runner-1")
	require.NoError(t, os.Remove(kept))

	b := mustHost(t, f.URL, "git-runner-1", kept)
	assert.Equal(t, http.StatusConflict, post(t, b, "/v1/runner/register", "", `{"name":"step-made"}`).Code, "the host's name is held: nothing is made")
	assert.NotContains(t, f.names(), "step-made")
	assert.Equal(t, http.StatusOK, post(t, b, "/v1/runner/task", first, `{}`).Code, "the daemon is not locked out")
	again := mustHost(t, f.URL, "git-runner-1", kept)
	assert.Equal(t, http.StatusOK, post(t, again, "/v1/runner/task", first, `{}`).Code, "and stays in across a restart")

	// no runner of the host's name yet: the registration is the host's, under the host's name, whatever it asked for
	fresh := newNamedForge(t)
	empty := state(t)
	made := registered(t, mustHost(t, fresh.URL, "git-runner-1", empty), "step-made")
	assert.Equal(t, []string{"git-runner-1"}, fresh.names())
	assert.Equal(t, "runner-1", made)
}

// A STATE FILE AND ITS DIRECTORY ARE THE BROKER'S ALONE: owned by its user, plain, and written by no one else. A step runs
// as the runner's user, so a file or directory it can write is a handle it can change.
func TestAHostBrokerTrustsOnlyAStateThatIsItsOwn(t *testing.T) {
	f := newNamedForge(t)
	start := func(kept string) error {
		_, err := NewHost(f.URL, token("t"), "acme", "host", []string{"linux"}, kept)
		return err
	}

	open := t.TempDir()
	require.NoError(t, os.Chmod(open, 0o777))
	require.Error(t, start(filepath.Join(open, "runner")), "a directory anyone can write")
	group := t.TempDir()
	require.NoError(t, os.Chmod(group, 0o770))
	require.Error(t, start(filepath.Join(group, "runner")), "a directory the group can write")

	dir := ours(t)
	kept := filepath.Join(dir, "runner")
	require.NoError(t, os.WriteFile(kept, []byte("runner-9\n"), 0o600))
	require.NoError(t, os.Chmod(kept, 0o666))
	require.Error(t, start(kept), "a file anyone can write")
	require.NoError(t, os.Chmod(kept, 0o620))
	require.Error(t, start(kept), "a file the group can write")
	require.NoError(t, os.Chmod(kept, 0o600))
	require.NoError(t, start(kept))

	linkdir := ours(t)
	link := filepath.Join(linkdir, "runner")
	require.NoError(t, os.Symlink(kept, link))
	require.Error(t, start(link), "a link is not the file")
	linked := filepath.Join(ours(t), "to")
	require.NoError(t, os.Symlink(dir, linked))
	require.Error(t, start(filepath.Join(linked, "runner")), "a link is not the directory")
}

// A LINK WHERE THE TEMPORARY FILE GOES is not written through. The handle is kept by writing a new file beside the state
// file and renaming it, and whatever lay at that name, a link to a file of another's included, is removed, not followed.
func TestAHostBrokerKeepsItsHandleThroughNoLink(t *testing.T) {
	f := newNamedForge(t)
	dir := ours(t)
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("secret"), 0o600))
	kept := filepath.Join(dir, "runner")
	require.NoError(t, os.Symlink(victim, kept+".tmp"))

	b, err := NewHost(f.URL, token("t"), "acme", "host", []string{"linux"}, kept)
	require.NoError(t, err)
	raw, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(raw), "the link's target is untouched")
	assert.Equal(t, "runner-1", registered(t, b, "host"))
	raw, err = os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, "runner-1\n", string(raw))
	_, err = os.Lstat(kept + ".tmp")
	assert.ErrorIs(t, err, os.ErrNotExist, "no temporary file is left")
	raw, err = os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(raw))
}

// A HOST BROKER THAT CANNOT KEEP ITS HANDLE DOES NOT START.
func TestAHostBrokerNeedsAFileToKeepItsHandleIn(t *testing.T) {
	_, err := NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, "")
	require.Error(t, err)
	_, err = NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, filepath.Join(t.TempDir(), "no", "such", "runner"))
	require.Error(t, err)
	junk := state(t)
	require.NoError(t, os.WriteFile(junk, []byte("not a handle\nat all"), 0o600))
	_, err = NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, junk)
	require.Error(t, err)
	empty := state(t)
	_, err = NewHost("https://git.example", token("t"), "acme", "host", []string{"linux"}, empty)
	require.NoError(t, err)
	_, err = os.Stat(empty)
	require.NoError(t, err, "made at start, so a directory it cannot be kept in is found then")
}
