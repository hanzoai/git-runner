// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package broker holds a runner pod's IAM credential so the container that runs the job
// never does.
//
// A pod is two containers. This one mounts the runner credential of the owner the job is
// billed to and exchanges it at IAM; the other runs the runner and, in host mode, the steps
// of the job beside it, which are whatever the repository says. The runner reaches the forge through
// this process, which puts its IAM access token on each call. A step can reach this
// process too, so it admits only what the pod's runner is for:
//
//   - the five operations of the runner protocol and nothing else;
//   - one registration, forced ephemeral and for the job this pod was started for, which a
//     caller cannot change;
//   - every other operation only with the handle that registration returned.
//
// What a step could do through it is what its own runner can do: report on its own task.
// It cannot register another runner, so it cannot be handed another job.
//
// A host serves job after job for its owner, so its broker (NewHost) is a separate process under
// a user of its own, with the credential file readable by that user alone. The steps of a job run as
// the runner's user: they read no credential, but whatever the runner can ask of this process, they can
// ask too, and no socket or file mode keeps out a process of the same user. So a host's broker holds
// one runner, the host's own, and nothing a step sends can make another:
//
//   - one registration, for the owner the host is for, under the name the host was started with, not
//     ephemeral; any later registration is refused, and the broker's handle is kept in a file of its
//     own user's, so a broker that restarted still holds it and refuses (a host whose file is empty
//     takes the first handle the forge accepts as the host's);
//   - every other operation only with that handle;
//   - the labels the broker was started with, on every registration and declaration.
//
// The forge too hands a runner's handle to no one that names it only: registering a name the
// owner's runner already has is a conflict unless the caller presents that runner's handle, and a
// registration through a host's broker presents none, whatever the caller sends.
//
// A step on a host can therefore do what the host's runner does and no more: take the jobs those labels
// select, as the owner's. It cannot register a runner, or relabel the host's, to reach the rest of the
// queue. Jobs that must not share a host with another repository's (a deploy)
// carry labels of a host of their own, and a fork pull request's job is offered to an ephemeral runner
// only, never to a host.
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Tokens gives the IAM access token the broker presents, fresh for the moment of the call.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// operations are the five the forge serves under /v1/runner.
var operations = map[string]bool{"register": true, "declare": true, "task": true, "state": true, "log": true}

// bodyLimit bounds a request: a log batch is the large one, and the forge's own ceiling is the same.
const bodyLimit = 16 << 20

// Broker forwards a pod's runner protocol to the forge as the owner whose credential it holds.
type Broker struct {
	upstream *url.URL
	tokens   Tokens
	job      int64    // the one job of a pod; zero for a host
	owner    string   // the owner a host registers for, when it names one
	name     string   // the name a host's runner registers under, whatever a caller sends
	labels   []string // the label names a host's runner has, whatever a caller declares
	http     *http.Client

	state string // where a host's handle is kept; empty for a pod, whose broker dies with it

	mu   sync.Mutex
	uuid string // the handle the one registration returned
}

// New returns a broker for the forge at upstream, for the one job this pod was started for.
func New(upstream string, tokens Tokens, job int64) (*Broker, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("forge address %q is not an absolute URL", upstream)
	}
	if job <= 0 {
		return nil, errors.New("the broker is for one job: its id is not set")
	}
	if tokens == nil {
		return nil, errors.New("the broker has no credential to present")
	}
	return &Broker{upstream: u, tokens: tokens, job: job, http: &http.Client{Timeout: 5 * time.Minute}}, nil
}

// NewHost returns a broker for the runner of a host: one that serves the owner's jobs for as long as
// it runs. The registration it makes is the host's own, never ephemeral and never for one job, and it
// is for owner when that is named, under name. The label names are the host's: they are what
// `runs-on:` selects it by, set on every registration and every declaration, so nothing a step sends
// changes them, and neither the name: a step cannot register a runner of a name of its own.
//
// state is the file that keeps the runner's handle. It is made now when it is not there, so a broker
// that cannot keep its handle does not start, and it is read now, so a broker that restarted holds the
// handle it had and registers no second runner. A step runs as the runner's user, so the file and its
// directory must be this user's alone: owned by it, a plain file and a plain directory, with no write
// for group or other. Anything else and the broker does not start.
func NewHost(upstream string, tokens Tokens, owner, name string, labels []string, state string) (*Broker, error) {
	b, err := New(upstream, tokens, 1)
	if err != nil {
		return nil, err
	}
	if len(labels) == 0 {
		return nil, errors.New("a host's runner has labels: they are what selects it for a job")
	}
	if name == "" {
		return nil, errors.New("a host's runner has a name: the broker registers no other")
	}
	if state == "" {
		return nil, errors.New("a host's broker keeps its runner's handle in a file: its path is not set")
	}
	b.job, b.owner, b.name, b.labels, b.state = 0, owner, name, labels, state
	if err := b.recall(); err != nil {
		return nil, fmt.Errorf("runner state: %w", err)
	}
	return b, nil
}

// recall reads the handle this host's runner was kept under, and makes the file when there is none.
func (b *Broker) recall() error {
	if err := trusted(filepath.Dir(b.state), true); err != nil {
		return err
	}
	switch err := trusted(b.state, false); {
	case errors.Is(err, os.ErrNotExist):
		return b.keep("")
	case err != nil:
		return err
	}
	raw, err := os.ReadFile(b.state)
	if err != nil {
		return err
	}
	b.uuid = strings.TrimSpace(string(raw))
	if b.uuid != "" && !handle.MatchString(b.uuid) {
		return fmt.Errorf("%s holds no runner handle", b.state)
	}
	return nil
}

// trusted is nil when path is a plain directory (dir) or a plain file owned by this user, which no one
// else can write: a link is not followed, and a mode that lets group or other write is refused.
func trusted(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if dir != info.IsDir() || (!dir && !info.Mode().IsRegular()) {
		return fmt.Errorf("%s is not a plain %s", path, map[bool]string{true: "directory", false: "file"}[dir])
	}
	if !ownedByMe(info) {
		return fmt.Errorf("%s is not owned by the broker's user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s may be written by another user (mode %o)", path, info.Mode().Perm())
	}
	return nil
}

// handle is what the forge calls a runner: a UUID.
var handle = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)

// keep writes the handle where a restart finds it: whole or not at all, readable by this user alone.
// The temporary file is made new, and no link is followed to it: whatever lay at its name is removed
// first (the directory is this user's alone), so what is written is what is renamed.
func (b *Broker) keep(uuid string) error {
	tmp := b.state + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(uuid + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, b.state)
}

// pin makes uuid the runner this broker forwards for, and keeps it when the broker is a host's.
// The caller holds the lock.
func (b *Broker) pin(uuid string) error {
	b.uuid = uuid
	if b.state == "" {
		return nil
	}
	return b.keep(uuid)
}

func (b *Broker) host() bool { return b.job == 0 }

func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op, ok := strings.CutPrefix(r.URL.Path, "/v1/runner/")
	if r.Method != http.MethodPost || !ok || !operations[op] {
		http.Error(w, "not a runner operation", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil || len(body) > bodyLimit {
		http.Error(w, "request body", http.StatusRequestEntityTooLarge)
		return
	}

	if op == "register" {
		b.register(w, r, body)
		return
	}
	presented := r.Header.Get("x-runner-uuid")
	if presented == "" {
		http.Error(w, "no runner named", http.StatusForbidden)
		return
	}
	if b.host() && op == "declare" {
		if body, err = b.labelled(body); err != nil {
			http.Error(w, "declare: malformed body", http.StatusBadRequest)
			return
		}
	}
	b.mu.Lock()
	if b.uuid == "" && b.host() {
		// A host's broker restarted after its runner registered, and the handle is the runner's:
		// the first one the forge accepts for the owner is the host's, and the only one this process
		// forwards from then on. Held under the lock so two cannot both be first.
		resp, payload, err := b.call(r.Context(), op, body, presented)
		if err == nil && resp.StatusCode == http.StatusOK && handle.MatchString(presented) {
			err = b.pin(presented)
		}
		b.mu.Unlock()
		if err != nil {
			http.Error(w, "forge unreachable or its runner not kept", http.StatusBadGateway)
			return
		}
		answer(w, resp, payload)
		return
	}
	uuid := b.uuid
	b.mu.Unlock()
	if uuid == "" || presented != uuid {
		http.Error(w, "not this runner", http.StatusForbidden)
		return
	}
	b.forward(w, r, op, body, uuid)
}

// register admits one registration, held under the lock so two cannot race, and makes it the
// pod's: ephemeral and for the job. A registration the forge refuses is not spent.
func (b *Broker) register(w http.ResponseWriter, r *http.Request, body []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.uuid != "" {
		http.Error(w, "this broker's runner is registered", http.StatusForbidden)
		return
	}
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil || in == nil {
		http.Error(w, "register: malformed body", http.StatusBadRequest)
		return
	}
	if b.host() {
		in["ephemeral"], in["job"], in["labels"], in["name"] = false, 0, b.labels, b.name
		if b.owner != "" {
			in["owner"] = b.owner
		}
	} else {
		in["ephemeral"], in["job"] = true, b.job
	}
	forced, err := json.Marshal(in)
	if err != nil {
		http.Error(w, "register: body", http.StatusInternalServerError)
		return
	}
	resp, payload, err := b.call(r.Context(), "register", forced, "")
	if err != nil {
		http.Error(w, "forge unreachable", http.StatusBadGateway)
		return
	}
	if resp.StatusCode == http.StatusOK {
		var out struct {
			Runner struct {
				UUID string `json:"uuid"`
			} `json:"runner"`
		}
		if json.Unmarshal(payload, &out) != nil || !handle.MatchString(out.Runner.UUID) {
			http.Error(w, "register: the forge answered no handle", http.StatusBadGateway)
			return
		}
		if err := b.pin(out.Runner.UUID); err != nil {
			http.Error(w, "register: the runner's handle is not kept: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	answer(w, resp, payload)
}

// labelled is a host's declaration with the host's own labels in place of what the caller sent.
func (b *Broker) labelled(body []byte) ([]byte, error) {
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil || in == nil {
		return nil, errors.New("malformed")
	}
	in["labels"] = b.labels
	return json.Marshal(in)
}

func (b *Broker) forward(w http.ResponseWriter, r *http.Request, op string, body []byte, uuid string) {
	resp, payload, err := b.call(r.Context(), op, body, uuid)
	if err != nil {
		http.Error(w, "forge unreachable", http.StatusBadGateway)
		return
	}
	answer(w, resp, payload)
}

// call makes one request to the forge as the owner. Nothing of the caller's
// credential is forwarded: the Authorization header is the broker's own.
func (b *Broker) call(ctx context.Context, op string, body []byte, uuid string) (*http.Response, []byte, error) {
	token, err := b.tokens.Token(ctx)
	if err != nil {
		return nil, nil, err
	}
	u := *b.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/runner/" + op
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if uuid != "" {
		req.Header.Set("x-runner-uuid", uuid)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(payload) > bodyLimit {
		return nil, nil, errors.New("the forge's answer is unreadable")
	}
	return resp, payload, nil
}

func answer(w http.ResponseWriter, resp *http.Response, payload []byte) {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}
