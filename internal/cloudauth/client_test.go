package cloudauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/zalando/go-keyring"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func init() { keyring.MockInit() }

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func testClient(t *testing.T) *Client {
	t.Helper()
	store := config.Store{Dir: filepath.Join(t.TempDir(), "config")}
	profile := config.Profile{
		Installation:  "cloud",
		Endpoint:      "https://preprod.datalens.ru",
		APIEndpoint:   "https://api.preprod.datalens.tech",
		OAuthEndpoint: "https://auth-preprod.yandex.cloud",
		AuthType:      config.AuthOAuth,
	}
	if err := store.Create(t.Context(), "work", profile); err != nil {
		t.Fatal(err)
	}

	client := New(store, "work", profile, transportFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected IAM request")
		return nil, errors.New("unexpected request")
	}))
	client.OpenBrowser = func(ctx context.Context, address string) error {
		u, _ := url.Parse(address)
		q := u.Query()
		return callbackRequest(q.Get("redirect_uri"), q.Get("state"), "code=secret-code", 200)
	}
	return client
}

func callbackRequest(redirect, state, query string, status int) error {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(redirect + "?state=" + url.QueryEscape(state) + "&" + query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status || bytes.Contains(body, []byte("secret")) {
		return errors.New("bad loopback response")
	}
	return nil
}

func verifyProof(t *testing.T, req *http.Request, jkt string, now time.Time) string {
	t.Helper()
	parts := strings.Split(req.Header.Get("DPoP"), ".")
	if len(parts) != 3 {
		t.Fatal("missing DPoP proof")
	}
	decode := func(s string) []byte {
		data, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	var header struct {
		Alg, Typ string
		JWK      map[string]string
	}
	var claims struct {
		HTM, HTU, JTI string
		IAT           int64
	}
	if json.Unmarshal(decode(parts[0]), &header) != nil || header.Alg != "RS256" || header.Typ != "dpop+jwt" ||
		len(header.JWK) != 3 || header.JWK["kty"] != "RSA" || header.JWK["e"] != "AQAB" {
		t.Fatal("unexpected proof header")
	}
	if json.Unmarshal(decode(parts[1]), &claims) != nil || claims.HTM != "POST" || claims.HTU != req.URL.String() ||
		claims.IAT != now.Unix() || claims.JTI == "" {
		t.Fatal("unexpected proof claims")
	}

	n := header.JWK["n"]
	sum := sha512.Sum512([]byte(`{"e":"AQAB","kty":"RSA","n":"` + n + `"}`))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != jkt {
		t.Fatal("authorization and token keys differ")
	}

	key := &rsa.PublicKey{E: 65537, N: new(big.Int).SetBytes(decode(n))}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if key.N.BitLen() != 2048 || rsa.VerifyPKCS1v15(key, crypto.SHA256, hash[:], decode(parts[2])) != nil {
		t.Fatal("invalid signature")
	}
	return claims.JTI
}

func TestLoginAndRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := testClient(t)
	now := time.Unix(1800000000, 0)
	client.now = func() time.Time { return now }
	const issuer = "https://auth-preprod.yandex.cloud"

	var params url.Values
	ready := make(chan struct{})
	client.OpenBrowser = func(ctx context.Context, address string) error {
		authURL, err := url.Parse(address)
		if err != nil || authURL.Scheme+"://"+authURL.Host+authURL.Path != issuer+"/oauth/authorize" {
			t.Error("wrong authorization endpoint")
			return errors.New("bad URL")
		}
		params = authURL.Query()
		close(ready)

		redirect, state := params.Get("redirect_uri"), params.Get("state")
		callbackURL, err := url.Parse(redirect)
		if err != nil || callbackURL.Hostname() != "127.0.0.1" || callbackURL.Scheme != "http" ||
			callbackURL.Port() == "" || callbackURL.Path != "/auth/callback" ||
			params.Get("client_id") != "yc.oauth.datalens-public-api" || params.Get("scope") != "openid offline_access" ||
			params.Get("response_type") != "code" || params.Get("code_challenge_method") != "S256" ||
			len(state) < 32 || params.Get("prompt") != "select_account" || params.Has("yc_sub_hint") {
			t.Error("invalid authorization parameters")
			return errors.New("invalid parameters")
		}

		if err := callbackRequest(redirect, "wrong", "code=wrong", 404); err != nil {
			t.Error(err)
		}
		return callbackRequest(redirect, state, "code=secret-code", 200)
	}

	seen := map[string]bool{}
	userInfoCalls := 0
	client.transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == issuer+"/oauth/userinfo" {
			userInfoCalls++
			if req.Method != "POST" ||
				req.Header.Get("Authorization") != "Bearer access1" ||
				req.Header.Get("DPoP") != "" ||
				req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
				t.Fatal("invalid userinfo request")
			}
			return response(200, `{"sub":"account-1"}`), nil
		}

		if req.Method != "POST" || req.URL.String() != issuer+"/oauth/token" || req.Header.Get("Authorization") != "" ||
			!strings.HasPrefix(req.UserAgent(), "datalens-cli/") || req.ParseForm() != nil ||
			req.Form.Get("client_id") != clientID || req.Form.Has("client_secret") {
			t.Fatal("invalid token request")
		}

		<-ready
		jti := verifyProof(t, req, params.Get("dpop_jkt"), now)
		if seen[jti] {
			t.Fatal("reused proof")
		}
		seen[jti] = true

		if len(seen) == 1 {
			verifier := req.Form.Get("code_verifier")
			hash := sha256.Sum256([]byte(verifier))
			if len(verifier) != 43 || base64.RawURLEncoding.EncodeToString(hash[:]) != params.Get("code_challenge") ||
				req.Form.Get("code") != "secret-code" || req.Form.Get("redirect_uri") != params.Get("redirect_uri") ||
				req.Form.Get("grant_type") != "authorization_code" {
				t.Fatal("bad PKCE exchange")
			}
			return response(200, `{"access_token":"access1","refresh_token":"refresh1","expires_in":3600}`), nil
		}

		if req.Form.Get("grant_type") != "refresh_token" || len(req.Form) != 3 {
			t.Fatal("invalid refresh request")
		}
		if len(seen) == 2 {
			if req.Form.Get("refresh_token") != "refresh1" {
				t.Fatal("missing refresh token")
			}
			return response(200, `{"access_token":"access2","refresh_token":"rotated","expires_in":3600}`), nil
		}
		if req.Form.Get("refresh_token") != "rotated" {
			t.Fatal("lost rotated token")
		}
		return response(200, `{"access_token":"access3","expires_in":3600}`), nil
	})

	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	key, err := client.store.ReadDPoPKey()
	if err != nil || len(key) == 0 || len(key) > 2560 {
		t.Fatal("missing or oversized keyring entry")
	}
	data, err := client.store.ReadSession(client.name)
	if err != nil || !bytes.Contains(data, []byte(params.Get("dpop_jkt"))) ||
		bytes.Contains(data, key) || bytes.Contains(data, []byte("privateKey")) {
		t.Fatal("expected only the key thumbprint in the session")
	}

	for i, want := range []string{"access1", "access2", "access3", "access3"} {
		if got, err := client.Token(ctx); err != nil || got.Value != want || len(seen) != i+1 {
			t.Fatalf("step %d: unexpected token, calls=%d err=%v", i, len(seen), err)
		}
		now = now.Add(3590 * time.Second)
	}

	doc, err := client.store.Load()
	if err != nil || doc.Profiles[client.name].SubjectID != "account-1" || userInfoCalls != 1 {
		t.Fatal("expected one userinfo call at login and a saved account")
	}
}

func TestLoginRetriesWithoutDPoPAndRemembersMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := testClient(t)
	authorizations := make(chan url.Values, 1)
	open := client.OpenBrowser
	client.OpenBrowser = func(ctx context.Context, address string) error {
		u, err := url.Parse(address)
		if err != nil {
			return err
		}
		authorizations <- u.Query()
		return open(ctx, address)
	}

	var first url.Values
	signIns := 0
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"account-1"}`), nil
		}
		if r.FormValue("grant_type") == "refresh_token" {
			if r.Header.Values("DPoP") != nil || r.FormValue("refresh_token") != "refresh" {
				t.Fatal("expected an unsigned refresh with the retry token")
			}
			return response(200, `{"access_token":"renewed","expires_in":3600}`), nil
		}

		signIns++
		var params url.Values
		select {
		case params = <-authorizations:
		default:
			t.Fatal("token exchange without a new browser authorization")
		}
		if signIns == 1 {
			first = params
			if first.Get("dpop_jkt") == "" || r.Header.Get("DPoP") == "" {
				t.Fatal("expected DPoP on the first attempt")
			}
			return response(200, `{"access_token":"initial","expires_in":3600}`), nil
		}
		if params.Has("dpop_jkt") || r.Header.Values("DPoP") != nil ||
			params.Get("yc_sub_hint") != "account-1" || params.Has("prompt") ||
			params.Get("state") == first.Get("state") || params.Get("code_challenge") == first.Get("code_challenge") {
			t.Fatal("expected fresh authorization for the same account without DPoP")
		}
		return response(200, `{"access_token":"retry","refresh_token":"refresh","expires_in":3600}`), nil
	})

	var out bytes.Buffer
	if err := client.Login(ctx, &out); err != nil {
		t.Fatal(err)
	}
	if signIns != 2 || strings.Contains(out.String(), "Warning:") {
		t.Fatalf("expected one successful retry, got %d sign-ins and %q", signIns, out.String())
	}
	doc, err := client.store.Load()
	if err != nil || !doc.Bindings[client.name].DPoPDisabled {
		t.Fatalf("missing DPoP preference in state: %v", err)
	}
	reloaded := New(client.store, client.name, doc.Profiles[client.name].Profile, client.transport)
	reloaded.OpenBrowser = client.OpenBrowser
	saved, err := reloaded.currentSession(ctx)
	if err != nil || saved.KeyID != "" || saved.Access != "retry" {
		t.Fatalf("expected the unsigned session: %v", err)
	}
	reloaded.now = func() time.Time { return saved.Expires }
	if token, err := reloaded.Token(ctx); err != nil || token.Value != "renewed" {
		t.Fatalf("could not refresh the unsigned session: %v", err)
	}
	if err := client.store.DeleteSession(ctx, client.name); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Login(ctx, io.Discard); err != nil || signIns != 3 {
		t.Fatalf("expected one unsigned sign-in after logout, got %d total: %v", signIns, err)
	}
}

func TestExistingProfileSwitchesModeOnlyAfterVerifiedRetry(t *testing.T) {
	client := testClient(t)
	ctx := t.Context()
	retrySubject := "other"
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			if r.Header.Get("Authorization") == "Bearer retry" {
				return response(200, `{"sub":"`+retrySubject+`"}`), nil
			}
			return response(200, `{"sub":"account-1"}`), nil
		}
		if client.profile.SubjectID == "" {
			return response(200, `{"access_token":"original","refresh_token":"refresh","expires_in":3600}`), nil
		}
		if r.Header.Get("DPoP") != "" {
			return response(200, `{"access_token":"initial","expires_in":3600}`), nil
		}
		return response(200, `{"access_token":"retry","refresh_token":"new","expires_in":3600}`), nil
	})
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	original := client.profile.ProfileState
	if err := client.Login(ctx, io.Discard); err == nil {
		t.Fatal("accepted a different account on retry")
	}
	if saved, err := client.currentSession(ctx); err != nil || saved.binding() != original || saved.Access != "original" {
		t.Fatalf("failed retry changed the original session: %v", err)
	}
	retrySubject = "account-1"
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := original
	want.DPoPDisabled = true
	if saved, err := client.currentSession(ctx); err != nil || saved.binding() != want || saved.Access != "retry" {
		t.Fatalf("expected a mode change on the existing profile: %v", err)
	}
}

func TestLoginWithoutRefreshToken(t *testing.T) {
	client := testClient(t)
	now := time.Now()
	client.now = func() time.Time { return now }
	attempts := 0
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"account-1"}`), nil
		}
		attempts++
		if r.FormValue("grant_type") != "authorization_code" || attempts > 2 {
			t.Fatal("unexpected token request")
		}
		return response(200, `{"access_token":"access","expires_in":3600}`), nil
	})

	var out bytes.Buffer
	if err := client.Login(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || strings.Count(out.String(), "did not issue a refresh token") != 1 {
		t.Fatalf("expected a single warning after two attempts, got %q", out.String())
	}

	expires := now.Add(time.Hour)
	for _, instant := range []time.Time{now, expires.Add(-61 * time.Second)} {
		now = instant
		token, err := client.Token(t.Context())
		if err != nil || token.Value != "access" || !token.ExpiresAt.Equal(expires) {
			t.Fatalf("expected the saved IAM token before expiry, err=%v", err)
		}
	}

	now = expires.Add(-time.Minute)
	_, err := client.Token(t.Context())
	var problem *output.Error
	if !errors.As(err, &problem) || problem.Code != "AUTH_LOGIN_REQUIRED" {
		t.Fatalf("expected sign-in one minute before expiry, got %v", err)
	}
}

func TestLateRefreshDoesNotRestoreLoggedOutSession(t *testing.T) {
	ctx := t.Context()
	client := testClient(t)
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"account-1"}`), nil
		}
		if r.FormValue("grant_type") == "refresh_token" {
			if err := client.store.DeleteSession(ctx, client.name); err != nil {
				t.Fatal(err)
			}
			return response(200, `{"access_token":"late","refresh_token":"rotated","expires_in":3600}`), nil
		}
		return response(200, `{"access_token":"initial","refresh_token":"original","expires_in":1}`), nil
	})
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	token, err := client.Token(ctx)
	var problem *output.Error
	if !errors.As(err, &problem) || problem.Code != "AUTH_LOGIN_REQUIRED" || token.Value != "" {
		t.Fatalf("expected sign-in after logout, got %v", err)
	}
	if data, err := client.store.ReadSession(client.name); err != nil || data != nil {
		t.Fatal("late refresh restored the deleted session")
	}
}

func TestLoginRechecksStorageAfterConsent(t *testing.T) {
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	client := testClient(t)
	var otherKey []byte
	client.ConfirmFileStorage = func(ctx context.Context) error {
		// Another command initializes the keyring while the prompt is open.
		keyring.MockInit()
		var err error
		otherKey, err = client.store.EnsureDPoPKey(ctx, false, generateDPoPKey)
		return err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.OpenBrowser = func(context.Context, string) error {
		cancel()
		return nil
	}
	if err := client.Login(ctx, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	doc, err := client.store.Load()
	if err != nil || doc.CredentialStorage != "keyring" {
		t.Fatal("overrode the other command's storage selection or held the config lock during confirmation")
	}
	if data, err := client.store.ReadDPoPKey(); err != nil || len(data) == 0 || !bytes.Equal(data, otherKey) {
		t.Fatal("did not preserve the other command's key")
	}
}

func TestLoginAndRefreshFailuresPreserveSession(t *testing.T) {
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	client := testClient(t)
	client.ConfirmFileStorage = func(context.Context) error { return nil }
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"account-1"}`), nil
		}
		return response(200, `{"access_token":"old","refresh_token":"secret","expires_in":1}`), nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	client.ConfirmFileStorage = nil
	before, _ := client.store.ReadSession(client.name)
	for _, tc := range []struct {
		status   int
		body     string
		login    bool
		wantCode string
	}{
		{200, `{"access_token":"secret","refresh_token":"invalid token","expires_in":3600}`, true, "AUTH_CLOUD_FAILED"},
		{400, `{"error":"invalid_token"}`, true, "AUTH_CLOUD_FAILED"},
		{400, `{"error":"invalid_dpop_proof"}`, false, "AUTH_CLOUD_FAILED"},
		{401, `{"error_description":"secret"}`, false, "AUTH_LOGIN_REQUIRED"},
		{500, "secret", false, "AUTH_CLOUD_FAILED"},
		{200, "garbage secret", false, "AUTH_CLOUD_FAILED"},
		{307, "secret", false, "AUTH_CLOUD_FAILED"},
		{0, "secret", false, "AUTH_CLOUD_FAILED"},
	} {
		client.transport = transportFunc(func(req *http.Request) (*http.Response, error) {
			if tc.status == 0 {
				return nil, errors.New(tc.body)
			}
			if req.URL.Host != "auth-preprod.yandex.cloud" {
				t.Fatal("followed redirect")
			}
			r := response(tc.status, tc.body)
			r.Header = http.Header{"Location": {"https://example.org/secret"}}
			return r, nil
		})
		var err error
		if tc.login {
			err = client.Login(ctx, io.Discard)
		} else {
			_, err = client.Token(ctx)
		}
		var problem *output.Error
		if !errors.As(err, &problem) || problem.ExitCode != 3 || problem.Code != tc.wantCode || strings.Contains(err.Error(), "secret") ||
			tc.wantCode == "AUTH_LOGIN_REQUIRED" && !strings.Contains(err.Error(), "datalens auth login --profile=work") {
			t.Fatalf("status %d, want %s: %v", tc.status, tc.wantCode, err)
		}
		if after, _ := client.store.ReadSession(client.name); !bytes.Equal(before, after) {
			t.Fatal("lost session")
		}
	}
}

func TestBrowserCancellation(t *testing.T) {
	client := testClient(t)
	ctx, cancel := context.WithCancel(t.Context())
	var redirect string
	client.OpenBrowser = func(_ context.Context, address string) error {
		u, _ := url.Parse(address)
		redirect = u.Query().Get("redirect_uri")
		cancel()
		return nil
	}
	if err := client.Login(ctx, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if err := callbackRequest(redirect, "wrong", "code=ignored", 404); err == nil {
		t.Fatal("listener still open")
	}
}

func TestManualSignInTimeout(t *testing.T) {
	client := testClient(t)
	client.OpenBrowser = func(context.Context, string) error { return errors.New("secret launcher diagnostics") }
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, err := client.authorizeInBrowser(ctx, "key-id", "", &out)
	if !errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(out.String(), client.profile.OAuthEndpoint+"/oauth/authorize?") ||
		strings.Contains(out.String(), "secret") {
		t.Fatalf("unexpected manual sign-in fallback: %v", err)
	}
}

func TestSessionBoundToEndpointAndProfile(t *testing.T) {
	client := testClient(t)
	otherProfile := client.profile
	if err := client.store.Create(t.Context(), "Work", otherProfile); err != nil {
		t.Fatal(err)
	}
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"account-1"}`), nil
		}
		return response(200, `{"access_token":"original","refresh_token":"secret","expires_in":3600}`), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if data, err := client.store.ReadSession("Work"); err != nil || data != nil {
		t.Fatal("mixed case-sensitive profiles")
	}

	data, err := client.store.ReadSession(client.name)
	if err != nil {
		t.Fatal(err)
	}
	binding := config.ProfileState{ProfileID: uuid.New(), SubjectID: client.profile.SubjectID}
	if err := client.store.SaveSession(ctx, "Work", otherProfile, binding, data); err != nil {
		t.Fatal(err)
	}
	otherProfile.ProfileState = binding
	other := New(client.store, "Work", otherProfile, client.transport)
	if token, err := other.Token(ctx); err == nil || token.Value != "" {
		t.Fatal("accepted a copied session")
	}

	if err := client.store.SaveSession(ctx, client.name, client.profile, client.profile.ProfileState, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	if token, err := client.Token(ctx); err == nil || token.Value != "" ||
		!strings.Contains(err.Error(), "datalens auth login --profile=work") {
		t.Fatal("accepted a corrupted session")
	}
}

func TestProfilesShareKeyButNotSessions(t *testing.T) {
	ctx := t.Context()
	workClient := testClient(t)
	personalProfile, err := config.NormalizeProfile(config.Profile{Installation: "cloud"})
	if err != nil {
		t.Fatal(err)
	}
	if err := workClient.store.Create(ctx, "personal", personalProfile); err != nil {
		t.Fatal(err)
	}
	workClient.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"work-id"}`), nil
		}
		return response(200, `{"access_token":"work","refresh_token":"secret","expires_in":3600}`), nil
	})
	if err := workClient.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	personalClient := New(workClient.store, "personal", personalProfile, transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return response(200, `{"sub":"personal-id"}`), nil
		}
		return response(200, `{"access_token":"personal","refresh_token":"another","expires_in":3600}`), nil
	}))
	personalClient.OpenBrowser = workClient.OpenBrowser
	if err := personalClient.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	work, err := workClient.currentSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	personal, err := personalClient.currentSession(ctx)
	if err != nil || personal.KeyID != work.KeyID || personal.Access != "personal" || work.Access != "work" {
		t.Fatal("expected distinct tokens bound to one key")
	}

	if err := workClient.store.DeleteSession(ctx, workClient.name); err != nil {
		t.Fatal(err)
	}
	if data, err := workClient.store.ReadDPoPKey(); err != nil || len(data) == 0 {
		t.Fatal("logout removed shared key")
	}
	if token, err := personalClient.Token(ctx); err != nil || token.Value != "personal" {
		t.Fatal("logout affected another profile")
	}

	// Restore a stale session after the shared key has been replaced.
	keyring.MockInit()
	if err := workClient.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := personalClient.saveSession(ctx, personal); err != nil {
		t.Fatal(err)
	}
	personalClient.now = func() time.Time { return personal.Expires }
	personalClient.transport = transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("attempted refresh with the wrong DPoP key")
		return nil, nil
	})
	var problem *output.Error
	if _, err := personalClient.Token(ctx); !errors.As(err, &problem) || problem.Code != "AUTH_LOGIN_REQUIRED" {
		t.Fatalf("expected a new sign-in, got %v", err)
	}
}

func TestLoginVerifiesSavedSubject(t *testing.T) {
	client := testClient(t)
	ctx := t.Context()
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/oauth/token":
			return response(200, `{"access_token":"first","refresh_token":"refresh","expires_in":3600}`), nil
		case "/oauth/userinfo":
			return response(200, `{"sub":"account-1"}`), nil
		}
		t.Fatal("unexpected IAM request")
		return nil, nil
	})
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}

	open := client.OpenBrowser
	client.OpenBrowser = func(ctx context.Context, address string) error {
		u, err := url.Parse(address)
		if err != nil {
			return err
		}
		if q := u.Query(); q.Get("yc_sub_hint") != "account-1" || q.Has("prompt") {
			t.Error("expected the saved subject hint without account selection")
		}
		return open(ctx, address)
	}

	userInfo := `{"sub":"account-2"}`
	client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/oauth/token":
			return response(200, `{"access_token":"second","refresh_token":"new-refresh","expires_in":3600}`), nil
		case "/oauth/userinfo":
			if r.Header.Get("Authorization") != "Bearer second" {
				t.Fatal("expected verification of the new access token")
			}
			return response(200, userInfo), nil
		}
		t.Fatal("unexpected IAM request on repeat sign-in", r.URL.Path)
		return nil, nil
	})

	var problem *output.Error
	if err := client.Login(ctx, io.Discard); !errors.As(err, &problem) || problem.Code != "AUTH_CLOUD_FAILED" {
		t.Fatalf("expected account mismatch, got %v", err)
	}
	if saved, err := client.currentSession(ctx); err != nil ||
		saved.Access != "first" || saved.Refresh != "refresh" || saved.SubjectID != "account-1" {
		t.Fatal("account mismatch replaced the existing session")
	}

	if err := client.store.DeleteSession(ctx, client.name); err != nil {
		t.Fatal(err)
	}
	userInfo = `{"sub":"account-1"}`
	if err := client.Login(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if token, err := client.Token(ctx); err != nil || token.Value != "second" {
		t.Fatal("could not sign back into the saved account")
	}
}

func TestFirstLoginRequiresUserInfo(t *testing.T) {
	client := testClient(t)
	ctx := t.Context()
	for _, tc := range []struct {
		code int
		body string
	}{
		{200, `{}`},
		{200, `{"sub":"secret\nwrong"}`},
		{200, "invalid secret"},
		{403, `{"sub":"account-1","error_description":"secret"}`},
		{307, `{"sub":"account-1"}`},
	} {
		client.transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/oauth/token":
				return response(200, `{"access_token":"first","refresh_token":"refresh","expires_in":3600}`), nil
			case "/oauth/userinfo":
				res := response(tc.code, tc.body)
				res.Header = http.Header{"Location": {"https://example.org/secret"}}
				return res, nil
			}
			t.Fatal("followed a userinfo redirect")
			return nil, nil
		})
		if err := client.Login(ctx, io.Discard); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unexpected result for HTTP %d: %v", tc.code, err)
		}
		if data, err := client.store.ReadSession(client.name); err != nil || data != nil {
			t.Fatal("failed account lookup left a session")
		}
	}
}
