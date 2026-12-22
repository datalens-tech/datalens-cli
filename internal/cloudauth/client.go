package cloudauth

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"uuid"

	"github.com/datalens-tech/datalens-cli/internal/buildinfo"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const clientID = "yc.oauth.datalens-public-api"

type Client struct {
	store              config.Store
	name               string
	profile            config.Profile
	transport          http.RoundTripper
	OpenBrowser        func(context.Context, string) error
	ConfirmFileStorage func(context.Context) error
	now                func() time.Time
}

func New(store config.Store, name string, profile config.Profile, transport http.RoundTripper) *Client {
	return &Client{
		store:     store,
		name:      name,
		profile:   profile,
		transport: transport,
		now:       time.Now,
	}
}

type session struct {
	ProfileID uuid.UUID `json:"profileId"`
	API       string    `json:"api"`
	Issuer    string    `json:"issuer"`
	ClientID  string    `json:"clientId"`
	SubjectID string    `json:"subjectId"`
	KeyID     string    `json:"dpopJkt,omitempty"`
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

func (c Client) loginKey(ctx context.Context) (*rsa.PrivateKey, error) {
	if c.profile.DPoPDisabled {
		return nil, nil
	}
	data, err := c.store.EnsureDPoPKey(ctx, false, generateDPoPKey)
	if errors.Is(err, config.ErrFileStorageConsent) && c.ConfirmFileStorage != nil {
		// Wait outside the config lock, then recheck the storage and shared key.
		if err := c.ConfirmFileStorage(ctx); err != nil {
			return nil, err
		}
		data, err = c.store.EnsureDPoPKey(ctx, true, generateDPoPKey)
	}
	if err != nil {
		return nil, err
	}
	key, err := parseDPoPKey(data)
	if err != nil {
		return nil, failure("Cannot read the shared Cloud DPoP key. Check your credential storage.")
	}
	return key, nil
}

func (c Client) signIn(ctx context.Context, out io.Writer, key *rsa.PrivateKey, subjectID string) (session, error) {
	if err := context.Cause(ctx); err != nil {
		return session{}, err
	}

	newSession := session{
		ProfileID: c.profile.ProfileID,
		API:       c.profile.RPCBaseURL(),
		Issuer:    c.profile.OAuthEndpoint,
		ClientID:  clientID,
	}
	if key != nil {
		newSession.KeyID = thumbprint(&key.PublicKey)
	}
	form, err := c.authorizeInBrowser(ctx, newSession.KeyID, subjectID, out)
	if err != nil {
		return session{}, err
	}
	if err := c.exchange(ctx, key, form, &newSession); err != nil {
		return session{}, err
	}

	newSession.SubjectID, err = c.userInfo(ctx, newSession.Access)
	if err != nil {
		return session{}, err
	}
	if subjectID != "" && newSession.SubjectID != subjectID {
		if c.profile.SubjectID == "" {
			return session{}, failure("The account changed during sign-in. Use the same account for both attempts.")
		}
		return session{}, failure("The signed-in account does not match this profile. Retry sign-in with the account shown in 'datalens profiles list'.")
	}
	return newSession, nil
}

func (c *Client) Login(ctx context.Context, out io.Writer) error {
	key, err := c.loginKey(ctx)
	if err != nil {
		return err
	}
	newSession, err := c.signIn(ctx, out, key, c.profile.SubjectID)
	if err != nil {
		return err
	}
	if key != nil && newSession.Refresh == "" {
		fmt.Fprintln(out, "No refresh token received. Retrying browser sign-in without DPoP...")
		newSession, err = c.signIn(ctx, out, nil, newSession.SubjectID)
		if err != nil {
			return err
		}
	}

	if newSession.ProfileID == uuid.Nil() {
		newSession.ProfileID = uuid.New()
	}

	if err := c.saveSession(ctx, newSession); err != nil {
		return err
	}

	c.profile.ProfileState = newSession.binding()

	if newSession.Refresh == "" {
		fmt.Fprint(out, "\nWarning: Yandex Cloud did not issue a refresh token.\n"+
			"You'll need to sign in again when your IAM token expires.\n"+
			"Check whether you've reached your IAM refresh token quota.\n\n")
	}
	return nil
}

func (s session) binding() config.ProfileState {
	return config.ProfileState{ProfileID: s.ProfileID, SubjectID: s.SubjectID, DPoPDisabled: s.KeyID == ""}
}

func (c Client) saveSession(ctx context.Context, current session) error {
	encoded, err := json.Marshal(current)
	if err != nil {
		return err
	}
	return c.store.SaveSession(ctx, c.name, c.profile, current.binding(), encoded)
}

func (c Client) currentSession(ctx context.Context) (session, error) {
	if err := context.Cause(ctx); err != nil {
		return session{}, err
	}
	doc, err := c.store.Load()
	if err != nil {
		return session{}, err
	}
	_, profile, err := config.Resolve(doc, c.name, "")
	if err != nil {
		return session{}, err
	}

	if profile.AuthType != config.AuthOAuth || profile.ProfileState != c.profile.ProfileState ||
		profile.OAuthEndpoint != c.profile.OAuthEndpoint || profile.RPCBaseURL() != c.profile.RPCBaseURL() {
		return session{}, failure("The profile changed. Review its settings and retry.")
	}

	data, err := c.store.ReadSession(c.name)
	if cause := context.Cause(ctx); cause != nil {
		return session{}, cause
	}
	if err != nil {
		return session{}, err
	}
	if data == nil || profile.SubjectID == "" {
		return session{}, c.loginRequired()
	}

	var saved session
	if json.Unmarshal(data, &saved) != nil ||
		saved.binding() != profile.ProfileState || saved.API != profile.RPCBaseURL() ||
		saved.Issuer != profile.OAuthEndpoint || saved.ClientID != clientID ||
		!validToken(saved.Access) || (saved.Refresh != "" && !validToken(saved.Refresh)) {
		return session{}, c.loginRequired()
	}
	return saved, nil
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
	current, err := c.currentSession(ctx)
	if err != nil {
		return AccessToken{}, err
	}

	if current.fresh(c.now()) {
		return current.accessToken(), nil
	}

	if current.Refresh == "" {
		return AccessToken{}, c.loginRequired()
	}

	var key *rsa.PrivateKey
	if !c.profile.DPoPDisabled {
		data, err := c.store.ReadDPoPKey()
		if err != nil {
			return AccessToken{}, err
		}
		key, err = parseDPoPKey(data)
		if err != nil || thumbprint(&key.PublicKey) != current.KeyID {
			return AccessToken{}, c.loginRequired()
		}
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {current.Refresh},
	}
	if err := c.exchange(ctx, key, form, &current); err != nil {
		return AccessToken{}, err
	}

	encoded, err := json.Marshal(current)
	if err != nil {
		return AccessToken{}, err
	}
	// IAM may have invalidated the old refresh token before cancellation.
	saved, err := c.store.SaveRefreshedSession(context.WithoutCancel(ctx), c.name, c.profile, encoded)
	if err != nil {
		return AccessToken{}, err
	}
	if !saved {
		return AccessToken{}, c.loginRequired()
	}
	if err := context.Cause(ctx); err != nil {
		return AccessToken{}, err
	}
	return current.accessToken(), nil
}

func validToken(s string) bool {
	return s != "" && len(s) <= 64<<10 && !strings.ContainsFunc(s, func(r rune) bool { return r < '!' || r > '~' })
}

func (c Client) exchange(ctx context.Context, key *rsa.PrivateKey, form url.Values, targetSession *session) error {
	tokenURL := c.profile.OAuthEndpoint + "/oauth/token"
	now := c.now()

	form.Set("client_id", clientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return failure("Cannot create the Cloud token request.")
	}
	if key != nil {
		jwt, err := proof(key, tokenURL, now)
		if err != nil {
			return failure("Cannot sign the Cloud token request.")
		}
		req.Header.Set("DPoP", jwt)
	}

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

	targetSession.Access = reply.Access
	targetSession.Expires = now.Add(time.Duration(reply.ExpiresIn) * time.Second)
	if reply.Refresh != "" {
		targetSession.Refresh = reply.Refresh
	}
	return nil
}

func (c Client) userInfo(ctx context.Context, access string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.profile.OAuthEndpoint+"/oauth/userinfo", nil)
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
