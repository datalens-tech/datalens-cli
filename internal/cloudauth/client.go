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
	return &Client{
		store:     store,
		name:      name,
		api:       p.RPCBaseURL(),
		issuer:    p.OAuthEndpoint,
		transport: transport,
		now:       time.Now,
	}
}

type session struct {
	Profile   string    `json:"profile"`
	API       string    `json:"api"`
	Issuer    string    `json:"issuer"`
	ClientID  string    `json:"clientId"`
	SubjectID string    `json:"subjectId"`
	KeyID     string    `json:"dpopJkt"`
	Refresh   string    `json:"refreshToken"`
	Access    string    `json:"accessToken"`
	Expires   time.Time `json:"expiresAt"`
}

func failure(message string) *output.Error {
	return &output.Error{Code: "AUTH_CLOUD_FAILED", Message: message, ExitCode: 3}
}

func (c Client) loginRequired() error {
	return &output.Error{
		Code:     "AUTH_LOGIN_REQUIRED",
		ExitCode: 3,
		Message:  "Sign in to Yandex Cloud with 'datalens auth login --profile=" + c.name + "'.",
	}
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

	profile, err := c.currentProfile()
	if err != nil {
		return err
	}
	if !c.matchesProfile(profile) {
		return failure("The profile changed. Review its settings and retry.")
	}

	form, err := c.authorize(ctx, &key.PublicKey, profile.SubjectID, out)
	if err != nil {
		return err
	}

	s := session{
		Profile:  c.name,
		API:      c.api,
		Issuer:   c.issuer,
		ClientID: clientID,
		KeyID:    thumbprint(&key.PublicKey),
	}
	if err := c.exchange(ctx, key, form, &s); err != nil {
		return err
	}
	if s.Refresh == "" {
		return failure("Cloud IAM did not issue a refresh token. Check organization key policies, offline access and refresh token quotas, or use a ready IAM token.")
	}

	s.SubjectID, err = c.userInfo(ctx, s.Access)
	if err != nil {
		return err
	}
	if profile.SubjectID != "" && s.SubjectID != profile.SubjectID {
		return failure("The signed-in account does not match this profile. Retry sign-in with the account shown in 'datalens profiles list'.")
	}

	encoded, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return c.store.SaveLogin(ctx, c.name, profile, s.SubjectID, encoded)
}

func (c Client) matchesProfile(p config.Profile) bool {
	return p.AuthType == config.AuthBrowser && p.OAuthEndpoint == c.issuer && p.RPCBaseURL() == c.api
}

func (c Client) currentProfile() (config.Profile, error) {
	doc, err := c.store.Load()
	if err != nil {
		return config.Profile{}, err
	}
	_, p, err := config.Resolve(doc, c.name, "")
	return p, err
}

func (c Client) currentSession(ctx context.Context) (session, error) {
	if err := context.Cause(ctx); err != nil {
		return session{}, err
	}
	p, err := c.currentProfile()
	if err != nil {
		return session{}, err
	}
	return c.readSession(ctx, p)
}

func (c Client) readSession(ctx context.Context, p config.Profile) (session, error) {
	if !c.matchesProfile(p) {
		return session{}, failure("The profile changed. Review its settings and retry.")
	}

	data, err := c.store.ReadSession(c.name)
	if cause := context.Cause(ctx); cause != nil {
		return session{}, cause
	}
	if err != nil {
		return session{}, err
	}
	if data == nil || p.SubjectID == "" {
		return session{}, c.loginRequired()
	}

	var s session
	if json.Unmarshal(data, &s) != nil ||
		s.Profile != c.name || s.SubjectID != p.SubjectID || s.API != c.api ||
		s.Issuer != c.issuer || s.ClientID != clientID || s.KeyID == "" ||
		!validToken(s.Refresh) || !validToken(s.Access) {
		return session{}, c.loginRequired()
	}
	return s, nil
}

type AccessToken struct {
	Value     string    `json:"accessToken"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (s session) fresh(now time.Time) bool {
	return now.Add(time.Minute).Before(s.Expires)
}

func (s session) accessToken() AccessToken {
	return AccessToken{Value: s.Access, ExpiresAt: s.Expires}
}

func (c Client) Token(ctx context.Context) (AccessToken, error) {
	s, err := c.currentSession(ctx)
	if err != nil {
		return AccessToken{}, err
	}
	if s.fresh(c.now()) {
		return s.accessToken(), nil
	}

	var token AccessToken
	err = c.store.UpdateSession(ctx, c.name, func(p config.Profile) ([]byte, error) {
		// Another process may have refreshed or removed the session while we waited.
		s, err := c.readSession(ctx, p)
		if err != nil {
			return nil, err
		}
		if s.fresh(c.now()) {
			token = s.accessToken()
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

		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {s.Refresh},
		}
		if err := c.exchange(ctx, key, form, &s); err != nil {
			return nil, err
		}

		token = s.accessToken()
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
	req.Header.Set("DPoP", jwt)

	status, data, err := c.doIAM(req)
	if err != nil {
		return err
	}

	// IAM errors and transport diagnostics may contain credentials. Never echo them.
	var reply struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		Error     string `json:"error"`
	}
	decoded := json.Unmarshal(data, &reply) == nil
	if status != http.StatusOK || reply.Error != "" {
		if form.Get("grant_type") == "refresh_token" &&
			(reply.Error == "invalid_grant" || reply.Error == "invalid_token" || status == http.StatusUnauthorized) {
			return c.loginRequired()
		}
		return failure(fmt.Sprintf("Cloud IAM rejected the token request (HTTP %d).", status))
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

func (c Client) userInfo(ctx context.Context, access string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+"/oauth/userinfo", nil)
	if err != nil {
		return "", failure("Cannot create the Cloud user info request.")
	}
	req.Header.Set("Authorization", "Bearer "+access)

	status, data, err := c.doIAM(req)
	if err != nil {
		return "", err
	}

	var info struct {
		Subject string `json:"sub"`
	}
	if status != http.StatusOK || json.Unmarshal(data, &info) != nil || !config.ValidSubjectID(info.Subject) {
		return "", failure("Cannot verify the signed-in account with Cloud IAM. Retry sign-in.")
	}
	return info.Subject, nil
}

func (c Client) doIAM(req *http.Request) (int, []byte, error) {
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "datalens-cli/"+buildinfo.Version)

	client := http.Client{
		Transport: c.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Do(req)
	if err != nil {
		if cause := context.Cause(req.Context()); cause != nil {
			return 0, nil, cause
		}
		return 0, nil, failure("Cannot reach Cloud IAM. Check the network connection and retry.")
	}
	defer res.Body.Close()

	data, err := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if err != nil {
		return 0, nil, failure("Cannot read the response from Cloud IAM.")
	}
	return res.StatusCode, data, nil
}
