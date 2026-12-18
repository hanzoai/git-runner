// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hanzoai/git-runner/internal/pkg/custody"
)

// Tokens gives the IAM access token a runner presents, fresh for the moment of the
// call. The runner is its owner's: the token is a person's, narrowed to the `runner`
// scope, and what the forge lets it do is serve the repositories of that owner.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// leeway is how long before a token expires that a new one is asked for, so a token
// never lapses between being chosen and being read by the forge.
const leeway = time.Minute

// Account is the runner credential of one owner, a person or an organization, issued to
// that owner by Hanzo IAM. It is a file, which the runner exchanges at IAM for access
// tokens that last minutes (RFC 7523); IAM names the owner, so the runner never says whose
// it is and no secret of a shared application is held. The file is read at each exchange,
// because its owner replaces it before it expires.
type Account struct {
	issuer    string
	assertion string // the file the owner's runner credential is in
	audience  string
	private   bool // the file is its reader's alone: a host's broker, whose steps run as another user
	http      *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	url     string // the token endpoint, found once in the issuer's discovery document
}

// AccountFromEnv reads the credential from HANZO_IAM_ISSUER and HANZO_IAM_ASSERTION (the
// file it is in), and the audience the token is asked for from HANZO_IAM_AUDIENCE: the
// forge's own client id, hanzo-git, when unset.
func AccountFromEnv() (*Account, error) { return accountFromEnv(false) }

// HostAccountFromEnv is AccountFromEnv for a host's broker, whose steps run as the runner's user and
// must not read the credential: the file must be a plain file, not a link, owned by the user that reads
// it, with no permission for group or other. That is checked now, so a broker whose credential others can
// read does not start, and again at each exchange, so a file that is made readable later is not sent.
func HostAccountFromEnv() (*Account, error) { return accountFromEnv(true) }

func accountFromEnv(private bool) (*Account, error) {
	a := &Account{
		issuer:    strings.TrimRight(os.Getenv("HANZO_IAM_ISSUER"), "/"),
		assertion: os.Getenv("HANZO_IAM_ASSERTION"),
		audience:  os.Getenv("HANZO_IAM_AUDIENCE"),
		private:   private,
		http:      &http.Client{Timeout: 10 * time.Second},
	}
	if a.audience == "" {
		a.audience = "hanzo-git"
	}
	for name, v := range map[string]string{"HANZO_IAM_ISSUER": a.issuer, "HANZO_IAM_ASSERTION": a.assertion} {
		if v == "" {
			return nil, fmt.Errorf("%s is not set: the runner signs in with its owner's Hanzo IAM runner credential", name)
		}
	}
	if private {
		if _, err := a.credential(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// credential is what the file holds, read as its owner and no one else when the account is private.
func (a *Account) credential() ([]byte, error) {
	if !a.private {
		return os.ReadFile(a.assertion)
	}
	f, err := custody.Open(a.assertion)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// Token is the owner's access token, asked for again a minute before it expires.
func (a *Account) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expires) > leeway {
		return a.token, nil
	}
	endpoint, err := a.endpoint(ctx)
	if err != nil {
		return "", err
	}
	raw, err := a.credential()
	if err != nil {
		return "", fmt.Errorf("read the runner credential: %w", err)
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {strings.TrimSpace(string(raw))},
		"resource":   {a.audience},
		"scope":      {"runner"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Access  string `json:"access_token"`
		Expires int64  `json:"expires_in"`
	}
	if err := a.do(req, &granted); err != nil {
		return "", fmt.Errorf("sign in with the runner credential: %w", err)
	}
	if granted.Access == "" || granted.Expires <= 0 {
		return "", errors.New("the issuer granted no access token")
	}
	a.token, a.expires = granted.Access, time.Now().Add(time.Duration(granted.Expires)*time.Second)
	return a.token, nil
}

// endpoint finds the token endpoint in the issuer's discovery document, once.
func (a *Account) endpoint(ctx context.Context) (string, error) {
	if a.url != "" {
		return a.url, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	var found struct {
		Issuer string `json:"issuer"`
		Token  string `json:"token_endpoint"`
	}
	if err := a.do(req, &found); err != nil {
		return "", fmt.Errorf("discover %s: %w", a.issuer, err)
	}
	if strings.TrimRight(found.Issuer, "/") != a.issuer || found.Token == "" {
		return "", fmt.Errorf("%s is not the issuer it says it is", a.issuer)
	}
	a.url = found.Token
	return a.url, nil
}

func (a *Account) do(req *http.Request, into any) error {
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", resp.Status)
	}
	return json.Unmarshal(body, into)
}

// Brokered is the credential of a runner that holds none. A pod's runner runs the job and
// its steps, so the credential is held by a second container, the pod's broker
// (`git-runner broker`), which presents it on each call; what the runner sends is a
// placeholder the broker replaces.
type Brokered struct{}

// Token is the placeholder.
func (Brokered) Token(context.Context) (string, error) { return "brokered", nil }

// BrokerFromEnv is where the pod's broker is, from HANZO_RUNNER_BROKER, or empty when the
// runner holds its own credential.
func BrokerFromEnv() string { return strings.TrimRight(os.Getenv("HANZO_RUNNER_BROKER"), "/") }

// TokensFromEnv is how this runner signs in: through the pod's broker when
// HANZO_RUNNER_BROKER names one, otherwise with the credential its environment names.
func TokensFromEnv() (Tokens, error) {
	if BrokerFromEnv() != "" {
		for _, name := range []string{"HANZO_IAM_ASSERTION", "HANZO_IAM_ISSUER"} {
			if os.Getenv(name) != "" {
				return nil, fmt.Errorf("%s is set beside HANZO_RUNNER_BROKER: the container that runs the job holds no credential", name)
			}
		}
		return Brokered{}, nil
	}
	return AccountFromEnv()
}
