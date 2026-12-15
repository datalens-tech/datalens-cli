package cloudauth

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/buildinfo"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const clientID = "yc.oauth.public-sdk"

type Client struct {
	store       config.Store
	name        string
	api         string
	issuer      string
	transport   http.RoundTripper
	OpenBrowser func(context.Context, string) error
	now         func() time.Time
}

func New(store config.Store, name string, p config.Profile, transport http.RoundTripper) *Client {
	if p.Installation != "cloud" || p.AuthType != config.AuthBrowser || p.OAuthEndpoint == "" {
		return nil
	}
	return &Client{store: store, name: name, api: p.RPCBaseURL(), issuer: p.OAuthEndpoint, transport: transport, now: time.Now}
}

type session struct {
	Profile  string    `json:"profile"`
	API      string    `json:"api"`
	Issuer   string    `json:"issuer"`
	ClientID string    `json:"clientId"`
	KeyID    string    `json:"dpopJkt"`
	Refresh  string    `json:"refreshToken"`
	Access   string    `json:"accessToken"`
	Expires  time.Time `json:"expiresAt"`
}

func failure(message string) *output.Error {
	return &output.Error{Code: "AUTH_CLOUD_FAILED", Message: message, ExitCode: 3}
}

func (c Client) loginRequired() error {
	return &output.Error{Code: "AUTH_LOGIN_REQUIRED", ExitCode: 3,
		Message: "Sign in to Yandex Cloud with 'datalens auth login --profile=" + c.name + "'."}
}

func (c Client) Login(ctx context.Context, out io.Writer) error {
	data, file, err := c.store.EnsureDPoPKey(ctx, generateDPoPKey)
	if err != nil {
		return err
	}
	key, err := parseDPoPKey(data)
	if err != nil {
		return failure("Cannot read the shared Cloud DPoP key. Check your credential storage.")
	}
	if file {
		fmt.Fprintln(out, "Warning: Cloud credentials will be stored in encrypted files bound to this computer and user.")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	form, err := c.authorize(ctx, &key.PublicKey, out)
	if err != nil {
		return err
	}
	s := session{Profile: c.name, API: c.api, Issuer: c.issuer, ClientID: clientID, KeyID: thumbprint(&key.PublicKey)}
	if err := c.exchange(ctx, key, form, &s); err != nil {
		return err
	}
	if s.Refresh == "" {
		return failure("Cloud IAM did not issue a refresh token. Check organization key policies, offline access and refresh token quotas, or use a ready IAM token.")
	}
	return c.store.UpdateSession(ctx, c.name, func(p config.Profile) ([]byte, error) {
		if !c.matchesProfile(p) {
			return nil, failure("The profile changed during sign-in. Review its settings and retry.")
		}
		return json.Marshal(s)
	})
}

func (c Client) matchesProfile(p config.Profile) bool {
	return p.AuthType == config.AuthBrowser && p.OAuthEndpoint == c.issuer && p.RPCBaseURL() == c.api
}

func (c Client) read() (session, error) {
	data, err := c.store.ReadSession(c.name)
	if err != nil {
		return session{}, err
	}
	if data == nil {
		return session{}, c.loginRequired()
	}
	var s session
	if json.Unmarshal(data, &s) != nil || s.Profile != c.name || s.API != c.api ||
		s.Issuer != c.issuer || s.ClientID != clientID || s.KeyID == "" || !validToken(s.Refresh) || !validToken(s.Access) {
		return session{}, c.loginRequired()
	}
	return s, nil
}

// AccessToken is the only part of a session that callers may export.
type AccessToken struct {
	Value     string    `json:"accessToken"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (c Client) Token(ctx context.Context) (AccessToken, error) {
	var token AccessToken
	err := c.store.UpdateSession(ctx, c.name, func(p config.Profile) ([]byte, error) {
		if !c.matchesProfile(p) {
			return nil, failure("The profile changed. Review its settings and retry.")
		}
		s, err := c.read()
		if err != nil {
			return nil, err
		}
		if c.now().Add(time.Minute).Before(s.Expires) {
			token = AccessToken{Value: s.Access, ExpiresAt: s.Expires}
			return nil, nil
		}
		data, err := c.store.ReadDPoPKey()
		if err != nil {
			return nil, err
		}
		key, err := parseDPoPKey(data)
		if err != nil || thumbprint(&key.PublicKey) != s.KeyID {
			return nil, c.loginRequired()
		}
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.Refresh}}
		if err := c.exchange(ctx, key, form, &s); err != nil {
			return nil, err
		}
		token = AccessToken{Value: s.Access, ExpiresAt: s.Expires}
		return json.Marshal(s)
	})
	if err != nil {
		return AccessToken{}, err
	}
	return token, nil
}

func validToken(s string) bool {
	return s != "" && len(s) <= 64<<10 && !strings.ContainsFunc(s, func(r rune) bool { return r < '!' || r > '~' })
}

func (c Client) exchange(ctx context.Context, key *rsa.PrivateKey, form url.Values, s *session) error {
	target := c.issuer + "/oauth/token"
	now := c.now()
	jwt, err := proof(key, target, now)
	if err != nil {
		return failure("Cannot sign the Cloud token request.")
	}
	form.Set("client_id", clientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return failure("Cannot create the Cloud token request.")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "datalens-cli/"+buildinfo.Version)
	req.Header.Set("DPoP", jwt)
	client := http.Client{Transport: c.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return failure("Cannot reach Cloud IAM. Check the network connection and retry.")
	}
	defer res.Body.Close()
	// IAM errors and transport diagnostics may contain credentials. Never echo them.
	var reply struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		Error     string `json:"error"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	decoded := err == nil && json.Unmarshal(data, &reply) == nil
	if res.StatusCode != http.StatusOK || reply.Error != "" {
		if form.Get("grant_type") == "refresh_token" &&
			(reply.Error == "invalid_grant" || reply.Error == "invalid_token" || res.StatusCode == http.StatusUnauthorized) {
			return c.loginRequired()
		}
		return failure(fmt.Sprintf("Cloud IAM rejected the token request (HTTP %d).", res.StatusCode))
	}
	if !decoded || !validToken(reply.Access) || reply.ExpiresIn <= 0 || reply.ExpiresIn > 1<<31 ||
		(reply.Refresh != "" && !validToken(reply.Refresh)) {
		return failure("Cloud IAM returned an invalid token response.")
	}
	s.Access = reply.Access
	s.Expires = now.Add(time.Duration(reply.ExpiresIn) * time.Second)
	if reply.Refresh != "" {
		s.Refresh = reply.Refresh
	}
	return nil
}
