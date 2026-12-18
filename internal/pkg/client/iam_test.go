// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issuer is Hanzo IAM as a runner sees it: a discovery document and a token endpoint that
// exchanges the owner's runner credential. It records the credential it was shown.
func issuer(t *testing.T, life int64, grants *atomic.Int32, seen *atomic.Value) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "token_endpoint": srv.URL + "/token"})
		case "/token":
			_ = r.ParseForm()
			if _, _, basic := r.BasicAuth(); basic ||
				r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" ||
				r.PostForm.Get("resource") != "hanzo-git" || r.PostForm.Get("scope") != "runner" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			seen.Store(r.PostForm.Get("assertion"))
			n := grants.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-" + strconv.Itoa(int(n)), "expires_in": life})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func credentialFile(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "credential")
	require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
	return file
}

// A RUNNER IS ITS OWNER'S: it exchanges the runner credential the owner holds, sends no
// client secret of any application, and keeps the access token until it is nearly out.
func TestAccountExchangesTheOwnersCredentialAndKeepsTheTokenUntilItIsNearlyOut(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential\n"))

	a, err := AccountFromEnv()
	require.NoError(t, err)
	first, err := a.Token(t.Context())
	require.NoError(t, err)
	again, err := a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-1", first)
	assert.Equal(t, first, again)
	assert.EqualValues(t, 1, grants.Load())
	assert.Equal(t, "owner-credential", seen.Load())
}

func TestAccountAsksAgainWhenTheTokenIsWithinAMinuteOfExpiryAndReadsTheFileAgain(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 30, &grants, &seen)
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", file)

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "credential-1", seen.Load())

	// the owner has replaced the file; the next exchange sends the new one
	require.NoError(t, os.WriteFile(file, []byte("credential-2"), 0o600))
	second, err := a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-2", second)
	assert.Equal(t, "credential-2", seen.Load())
}

func TestAccountRefusesWhatIsNotItsIssuer(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "token_endpoint": idp.URL + "/token"})
	}))
	t.Cleanup(other.Close)
	t.Setenv("HANZO_IAM_ISSUER", other.URL)
	t.Setenv("HANZO_IAM_ASSERTION", credentialFile(t, "owner-credential"))

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Zero(t, grants.Load(), "the credential is not sent to an endpoint the issuer did not name")
}

func TestAccountNeedsTheIssuerAndTheCredentialToBeNamed(t *testing.T) {
	t.Setenv("HANZO_IAM_ISSUER", "https://hanzo.id")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	_, err := AccountFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HANZO_IAM_ASSERTION")

	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "/var/run/secrets/hanzo/iam/credential")
	_, err = AccountFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HANZO_IAM_ISSUER")
}

// THE CONTAINER THAT RUNS THE JOB HOLDS NO CREDENTIAL. It reaches the forge through the pod's
// broker, which holds the owner's credential; a runner told of a broker and handed a credential
// as well is a pod built wrong, and is refused rather than quietly holding both.
func TestARunnerThroughABrokerHoldsNoCredential(t *testing.T) {
	t.Setenv("HANZO_RUNNER_BROKER", "http://127.0.0.1:8099/")
	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	tokens, err := TokensFromEnv()
	require.NoError(t, err)
	tok, err := tokens.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "brokered", tok)
	assert.Equal(t, "http://127.0.0.1:8099", BrokerFromEnv())

	for _, name := range []string{"HANZO_IAM_ASSERTION", "HANZO_IAM_ISSUER"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "x")
			_, err := TokensFromEnv()
			require.Error(t, err)
			assert.Contains(t, err.Error(), name)
		})
	}

	// no broker: the runner holds its owner's credential itself, and with none it is no runner
	t.Setenv("HANZO_RUNNER_BROKER", "")
	t.Setenv("HANZO_IAM_ISSUER", "")
	t.Setenv("HANZO_IAM_ASSERTION", "")
	_, err = TokensFromEnv()
	require.Error(t, err)
	assert.Empty(t, BrokerFromEnv())
}

// A HOST'S BROKER READS A CREDENTIAL THAT IS ITS USER'S ALONE. The steps of a job run as the runner's user, so a
// credential file that user can read is one a step can send anywhere: the broker does not start with one, and a file made
// readable after it started is not sent.
func TestAHostAccountRefusesACredentialOthersCanRead(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 30, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)

	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o602} {
		file := credentialFile(t, "owner-credential")
		require.NoError(t, os.Chmod(file, mode))
		t.Setenv("HANZO_IAM_ASSERTION", file)
		_, err := HostAccountFromEnv()
		require.Error(t, err, "%o", mode)
		assert.Contains(t, err.Error(), "another user", "%o", mode)
	}
	assert.Zero(t, grants.Load())

	for _, mode := range []os.FileMode{0o600, 0o400} {
		file := credentialFile(t, "owner-credential")
		require.NoError(t, os.Chmod(file, mode))
		t.Setenv("HANZO_IAM_ASSERTION", file)
		_, err := HostAccountFromEnv()
		require.NoError(t, err, "%o", mode)
	}

	// the owner's file is its own, so the exchange goes through; made readable afterwards, the next one is refused
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ASSERTION", file)
	a, err := HostAccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "credential-1", seen.Load())

	require.NoError(t, os.Chmod(file, 0o644))
	a.mu.Lock()
	a.expires = time.Time{} // the access token has lapsed: the next call exchanges the file again
	a.mu.Unlock()
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another user")
	assert.EqualValues(t, 1, grants.Load(), "a credential others can read is not sent")
}

// A LINK IS NOT THE CREDENTIAL: a step cannot point the broker at a file of its own, or at one it does not own, and a
// file of a user's own that a link leads to is not read through it.
func TestAHostAccountFollowsNoLinkAndReadsNoDirectory(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)

	real := credentialFile(t, "owner-credential")
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))
	t.Setenv("HANZO_IAM_ASSERTION", link)
	_, err := HostAccountFromEnv()
	require.Error(t, err, "a link to a private file")

	t.Setenv("HANZO_IAM_ASSERTION", t.TempDir())
	_, err = HostAccountFromEnv()
	require.Error(t, err, "a directory")

	t.Setenv("HANZO_IAM_ASSERTION", filepath.Join(t.TempDir(), "gone"))
	_, err = HostAccountFromEnv()
	require.Error(t, err, "no file")

	// swapped for a link after the broker started
	file := credentialFile(t, "credential-1")
	t.Setenv("HANZO_IAM_ASSERTION", file)
	a, err := HostAccountFromEnv()
	require.NoError(t, err)
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Symlink(real, file))
	_, err = a.Token(t.Context())
	require.Error(t, err)
	assert.Zero(t, grants.Load())
}

// A POD'S BROKER keeps the credential in a mounted secret, whose mode and owner the pod's spec sets: the file
// need not be one user's alone there.
func TestAPodAccountReadsAMountedCredential(t *testing.T) {
	var grants atomic.Int32
	var seen atomic.Value
	idp := issuer(t, 3600, &grants, &seen)
	file := credentialFile(t, "owner-credential")
	require.NoError(t, os.Chmod(file, 0o644))
	t.Setenv("HANZO_IAM_ISSUER", idp.URL)
	t.Setenv("HANZO_IAM_ASSERTION", file)

	a, err := AccountFromEnv()
	require.NoError(t, err)
	_, err = a.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "owner-credential", seen.Load())
}
