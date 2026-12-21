package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/datalens-tech/datalens-cli/internal/config"
)

func init() { keyring.MockInit() }

func browserCallback(query string) func(context.Context, string) error {
	return browserCallbackAt("https://auth.yandex.cloud", query)
}

func browserCallbackAt(issuer, query string) func(context.Context, string) error {
	return func(_ context.Context, address string) error {
		u, err := url.Parse(address)
		if err != nil || !strings.HasPrefix(address, issuer+"/oauth/authorize?") {
			return errors.New("wrong issuer")
		}
		client := http.Client{Timeout: 2 * time.Second}
		res, err := client.Get(u.Query().Get("redirect_uri") + "?state=" + u.Query().Get("state") + "&" + query)
		if err != nil {
			return err
		}
		return res.Body.Close()
	}
}

const (
	signInHeader      = "Sign in to Yandex Cloud for profile 'work'.\n"
	savedSubject      = "Subject ID: work-account\n"
	defaultOAuth      = "OAuth endpoint: https://auth.yandex.cloud\n"
	openBrowserPrompt = "\nPress Enter to open your browser..."
)

func TestCloudFileStorageConsent(t *testing.T) {
	const flag = "--confirm-weak-credentials-storage"
	for _, tc := range []struct {
		name, input string
		args        []string
		redirected  bool
		prompt      bool
		exit        int
	}{
		{"default no", "\n", []string{"auth", "login"}, false, true, 1},
		{"declined", "no\n", []string{"auth", "login"}, false, true, 1},
		{"no terminal", "yes\n", []string{"auth", "login"}, true, false, 2},
		{"flag", "", []string{flag, "auth", "login"}, true, false, 0},
		{"setup", "1\n\norg\nwork\nyes\ny\n", []string{"setup"}, false, true, 0},
		{"profile confirmation only", "1\n\norg\nwork\nyes\n", []string{"setup"}, false, true, 2},
		{"automatic sign-in", "\nyes\n", []string{"auth", "create-token"}, false, true, 0},
		{"automatic sign-in declined storage", "\n\n", []string{"auth", "create-token"}, false, true, 1},
		{"API request", "\n", []string{"tenant", "settings", "show", flag}, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
			t.Cleanup(keyring.MockInit)
			opts, store := setupOptions(t, "")
			var answers []io.Reader
			for line := range strings.Lines(tc.input) {
				answers = append(answers, strings.NewReader(line))
			}
			opts.In = io.MultiReader(answers...)
			opts.OutputsAreTerminals = !tc.redirected
			if tc.args[0] != "setup" {
				if err := store.Create(t.Context(), "work", config.Profile{Installation: "cloud", OrganizationID: "org"}); err != nil {
					t.Fatal(err)
				}
			}
			opts.OpenBrowser = func(ctx context.Context, address string) error {
				if tc.exit != 0 {
					t.Error("opened browser without storage consent")
				}
				return browserCallback("code=test")(ctx, address)
			}
			opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/oauth/token":
					return schemaResponse(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`), nil
				case "/oauth/userinfo":
					return schemaResponse(`{"sub":"account"}`), nil
				case "/rpc/getTenantDetails":
					return schemaResponse(`{}`), nil
				default:
					return serveSchema(r)
				}
			})
			result := execute(t.Context(), opts, tc.args...)
			if result.code != tc.exit || strings.Contains(result.stderr, "less secure") != tc.prompt ||
				strings.Contains(result.stderr, "[y/N]") != tc.prompt {
				t.Fatal(result)
			}
			doc, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if tc.exit != 0 {
				files, err := filepath.Glob(filepath.Join(store.Dir, "*.enc"))
				if err != nil || len(files) != 0 || doc.CredentialStorage != "" {
					t.Fatal("saved credentials or storage choice without consent")
				}
				if tc.redirected && !strings.Contains(result.stderr, flag) {
					t.Fatal("missing instructions for allowing file storage")
				}
				return
			}
			if session, err := store.ReadSession("work"); err != nil || len(session) == 0 || doc.CredentialStorage != "file" {
				t.Fatalf("expected a file-backed session: %v", err)
			}
		})
	}
}

func TestCloudSessionCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := config.Store{Dir: filepath.Join(t.TempDir(), "config")}
	env := map[string]string{"DATALENS_CONFIG_DIR": store.Dir}
	opts := testOptions(env)
	opts.IsTerminal = func(io.Reader) bool { return true }
	opts.OpenBrowser = browserCallback("code=secret-code")

	for _, name := range []string{"other", "work"} {
		if result := execute(ctx, opts, "profiles", "create", name, "--installation-type=cloud", "--organization=org"); result.code != 0 {
			t.Fatal(result)
		}
	}

	var calls, exchanges int
	want := "secret-new"
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "https://auth.yandex.cloud/oauth/userinfo" {
			return schemaResponse(`{"sub":"work-account"}`), nil
		}

		if r.URL.Host == "auth.yandex.cloud" && r.URL.Path == "/oauth/token" {
			exchanges++
			if r.Header.Get("DPoP") == "" || r.ParseForm() != nil {
				t.Fatal("missing proof or form")
			}
			switch exchanges {
			case 1, 3:
				if r.PostForm.Get("code") != "secret-code" {
					t.Fatal("missing code")
				}
				return schemaResponse(`{"access_token":"secret-initial","expires_in":2,"refresh_token":"secret-refresh"}`), nil
			case 2:
				if r.PostForm.Get("refresh_token") != "secret-refresh" {
					t.Fatal("missing refresh token")
				}
				return schemaResponse(`{"access_token":"secret-new","expires_in":3600}`), nil
			}
			t.Fatal("unexpected IAM request")
		}

		calls++
		if r.URL.Host != "api.datalens.tech" || r.Header.Get("Authorization") != "Bearer "+want ||
			r.Header.Get("x-dl-org-id") != "org" || r.Header.Get("DPoP") != "" {
			t.Fatal("unexpected API credentials")
		}
		if r.URL.Path == "/rpc/getLakehouseJob" {
			return schemaResponse(jobReadResponse), nil
		}
		return schemaResponse(`{}`), nil
	})

	run := func(code int, args ...string) execution {
		t.Helper()
		result := execute(ctx, opts, args...)
		if strings.Contains(result.stdout+result.stderr, "secret-") || strings.Contains(result.stdout+result.stderr, "privateKey") {
			t.Fatal("leaked secrets")
		}
		if result.code != code {
			t.Fatalf("%v: %#v", args, result)
		}
		return result
	}

	env["DATALENS_TOKEN"] = "secret-env"
	if res := run(0, "auth", "login", "--profile=work", "--debug"); res.stdout != "Successfully signed in to Yandex Cloud for profile 'work'.\n" ||
		!strings.Contains(res.stderr, signInHeader+defaultOAuth+"Waiting for authentication...") ||
		strings.Contains(res.stderr, "take precedence") {
		t.Fatal(res)
	}
	if doc, err := store.Load(); err != nil || doc.Profiles["work"].AuthType != config.AuthOAuth {
		t.Fatal("profile lost OAuth authentication")
	}
	if data, err := os.ReadFile(filepath.Join(store.Dir, "config.json")); err != nil ||
		strings.Contains(string(data), "secret-") || strings.Contains(string(data), "privateKey") {
		t.Fatal("profile contains secrets")
	}

	opts.IsTerminal = func(io.Reader) bool { return false }
	env["DATALENS_PROFILE"] = "work"
	run(2, "rpc", "getTenantDetails", "--auth-token=secret-flag")
	if exchanges != 1 || calls != 0 {
		t.Fatal("flag triggered authentication")
	}
	run(0, "rpc", "getTenantDetails")
	delete(env, "DATALENS_TOKEN")

	env["DATALENS_TOKEN_PATH"] = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(env["DATALENS_TOKEN_PATH"], []byte("secret-file"), 0600); err != nil {
		t.Fatal(err)
	}
	run(0, "rpc", "getTenantDetails")
	delete(env, "DATALENS_TOKEN_PATH")

	run(0, "rpc", "getWorkbook", "--help")
	run(0, "schema", "show", "getWorkbook")
	if res := run(2, "rpc", "getWorkbook", "--profile=work"); !strings.Contains(res.stderr, "--profile=work") ||
		!strings.Contains(res.stderr, "workbookId") {
		t.Fatal(res)
	}
	run(3, "rpc", "getTenantDetails", "--profile=other", "--format=json")
	if exchanges != 2 || calls != 2 {
		t.Fatalf("early auth: %d exchanges, %d calls", exchanges, calls)
	}

	want = "secret-new"
	run(0, "rpc", "getWorkbook", `{"workbookId":"w"}`, "--format=json", "--debug")
	run(0, "lakehouse", "jobs", "get", "--job-id=job-1", "--format=json")
	run(0, "tenant", "settings", "show")
	if exchanges != 2 || calls != 5 {
		t.Fatalf("refresh: %d exchanges, %d calls", exchanges, calls)
	}

	run(0, "auth", "logout", "--format=json")
	if doc, err := store.Load(); err != nil ||
		doc.Profiles["work"].SubjectID != "work-account" || doc.Profiles["other"].SubjectID != "" {
		t.Fatal("logout should preserve the account for this profile only")
	}
	listed := run(0, "profiles", "list").stdout
	if strings.Count(listed, "subjectId=") != 1 || !strings.Contains(listed, "subjectId=work-account") {
		t.Fatal(listed)
	}
	listed = run(0, "profiles", "list", "--format=json").stdout
	if strings.Count(listed, `"subjectId"`) != 1 || !strings.Contains(listed, `"subjectId":"work-account"`) {
		t.Fatal(listed)
	}
	run(3, "rpc", "getTenantDetails", "--format=json")
	run(0, "schema", "show", "getWorkbook")

	opts.IsTerminal = func(io.Reader) bool { return true }
	if r := run(0, "auth", "login"); r.stderr != signInHeader+savedSubject+defaultOAuth+"Waiting for authentication...\n" {
		t.Fatal(r)
	}

	run(0, "profiles", "delete", "work", "--confirm=yes")
	if data, err := store.ReadSession("work"); err != nil || data != nil {
		t.Fatal("profile deletion left credentials behind")
	}
}

func TestLakehouseLogsBrowserSignInWithoutCommandTimeout(t *testing.T) {
	opts, store := setupOptions(t, "\n")
	if err := store.Create(t.Context(), "work", config.Profile{Installation: "cloud", OrganizationID: "org"}); err != nil {
		t.Fatal(err)
	}
	opts.OutputsAreTerminals = true
	opts.OpenBrowser = browserCallback("code=secret-code")
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/oauth/token":
			return schemaResponse(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`), nil
		case "/oauth/userinfo":
			return schemaResponse(`{"sub":"work-account"}`), nil
		case jobLogsPath:
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Fatal("expected the new OAuth session")
			}
			return jobHTTPResponse(200, logBatch("1", true, logRecord("OUT", "ok"))), nil
		default:
			t.Fatalf("unexpected request to %s", r.URL.Path)
			return nil, nil
		}
	})

	got := execute(t.Context(), opts, jobInstanceArgs("logs", logInstanceFlag)...)
	if got.code != 0 || got.stdout != "ok\n" || !strings.Contains(got.stderr, openBrowserPrompt) {
		t.Fatal(got)
	}
}

func TestLoginRequiresExplicitInteractiveCloudProfile(t *testing.T) {
	opts, store := setupOptions(t, "")
	for name, profile := range map[string]config.Profile{
		"team":   {Installation: "yateam"},
		"custom": {Installation: "cloud", AuthType: config.AuthStaticToken},
		"helper": {Installation: "cloud", TokenCommand: []string{"yc", "iam", "create-token"}},
		"work":   {Installation: "cloud"},
	} {
		if err := store.Create(t.Context(), name, profile); err != nil {
			t.Fatal(err)
		}
	}

	opts.OpenBrowser = func(context.Context, string) error {
		t.Error("unexpected browser")
		return errors.New("unexpected browser")
	}

	for _, args := range [][]string{
		{"--profile=team"},
		{"--profile=custom"},
		{"--profile=helper"},
		{"--profile=work", "--non-interactive"},
		{"--profile=work", "--format=json"},
	} {
		res := execute(t.Context(), opts, append([]string{"auth", "login"}, args...)...)
		if res.code != 2 {
			t.Fatalf("%v: %v", args, res)
		}
	}

	opts.IsTerminal = func(io.Reader) bool { return false }
	assertFailure(t, execute(t.Context(), opts, "auth", "login", "--profile=work", "--format=json"), 2, "INVALID_USAGE")
}

func TestSetupBrowserLoginDenied(t *testing.T) {
	opts, store := setupOptions(t, "1\n\norg\nwork\nyes\n")
	opts.OpenBrowser = browserCallback("error=access_denied&error_description=secret")
	result := execute(t.Context(), opts, "setup", "--timeout=5s")
	if result.code != 3 || !strings.Contains(result.stderr, "datalens auth login --profile=work") ||
		strings.Contains(result.stderr, "secret") {
		t.Fatal(result)
	}
	if doc, err := store.Load(); err != nil || doc.ActiveName() != "work" ||
		doc.Profiles["work"].AuthType != config.AuthOAuth || len(doc.Profiles["work"].TokenCommand) != 0 {
		t.Fatal("expected saved profile without helper")
	}
	if res := execute(t.Context(), opts, "schema", "show", "getWorkbook"); res.code != 0 {
		t.Fatal(res)
	}
}

func TestCloudAuthTypes(t *testing.T) {
	opts, store := setupOptions(t, "")
	for _, tc := range []struct {
		name, want string
		flags      []string
	}{
		{"default", "oauth", nil},
		{"env", "static-token", []string{"--auth-type=static-token"}},
		{"oauth", "oauth", []string{"--auth-type=oauth"}},
		{"helper", "token-command", []string{"--token-cmd=yc iam create-token"}},
	} {
		args := append([]string{"profiles", "create", tc.name, "--installation-type=cloud"}, tc.flags...)
		if res := execute(t.Context(), opts, args...); res.code != 0 {
			t.Fatal(res)
		}
		doc, err := store.Load()
		if err != nil || doc.Profiles[tc.name].AuthType != tc.want {
			t.Fatalf("%s: %v, %v", tc.name, doc, err)
		}
	}

	for _, flags := range [][]string{
		{"--auth-type=oauth", "--installation-type=yateam"},
		{"--oauth-endpoint=http://example.org"},
		{"--installation-type=yateam", "--oauth-endpoint=https://example.org"},
		{"--auth-type=service-account"},
		{"--auth-type=oauth", "--token-cmd=helper"},
		{"--auth-type=static-token", "--token-cmd=helper"},
		{"--auth-type=token-command"},
		{"--auth-type=unknown"},
	} {
		args := append([]string{"profiles", "create", "invalid", "--format=json"}, flags...)
		assertFailure(t, execute(t.Context(), opts, args...), 2, "PROFILE_INVALID")
	}

	for _, name := range []string{"env", "helper"} {
		for _, command := range []string{"logout", "create-token"} {
			assertFailure(t, execute(t.Context(), opts, "auth", command, "--profile="+name, "--format=json"), 2, "INVALID_USAGE")
		}
	}
}

func TestSignInKeepsAccountShownBeforeConfirmation(t *testing.T) {
	ctx := t.Context()
	opts, store := setupOptions(t, "")
	opts.OutputsAreTerminals = true
	if err := store.Create(ctx, "work", config.Profile{Installation: "cloud"}); err != nil {
		t.Fatal(err)
	}

	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/userinfo" {
			return schemaResponse(`{"sub":"work-account"}`), nil
		}
		return schemaResponse(`{"access_token":"initial","refresh_token":"refresh","expires_in":3600}`), nil
	})

	opts.OpenBrowser = browserCallback("code=secret-code")
	for _, command := range []string{"login", "logout"} {
		if result := execute(ctx, opts, "auth", command); result.code != 0 {
			t.Fatal(result)
		}
	}

	opts.In = readConfirmation(func(p []byte) (int, error) {
		if _, err := store.Delete(ctx, "work", nil); err != nil {
			t.Error(err)
		}
		if err := store.Create(ctx, "work", config.Profile{Installation: "cloud"}); err != nil {
			t.Error(err)
		}
		return copy(p, "\n"), io.EOF
	})
	opts.OpenBrowser = func(ctx context.Context, address string) error {
		u, err := url.Parse(address)
		if err != nil || u.Query().Get("yc_sub_hint") != "work-account" {
			t.Error("sign-in switched accounts after confirmation")
		}
		return browserCallback("code=secret-code")(ctx, address)
	}
	result := execute(ctx, opts, "auth", "create-token")
	if result.code == 0 || result.stdout != "" || !strings.Contains(result.stderr, savedSubject) ||
		!strings.Contains(result.stderr, "profile changed") {
		t.Fatal(result)
	}
	if data, err := store.ReadSession("work"); err != nil || data != nil {
		t.Fatal("sign-in saved a session for the replacement profile")
	}
}

func TestBrowserSignInAndCreateToken(t *testing.T) {
	for _, refreshError := range []string{"invalid_grant", "invalid_token"} {
		t.Run(refreshError, func(t *testing.T) {
			testBrowserSignInAndCreateToken(t, refreshError)
		})
	}
}

func testBrowserSignInAndCreateToken(t *testing.T, refreshError string) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	env := map[string]string{"DATALENS_CONFIG_DIR": filepath.Join(t.TempDir(), "config"), "DATALENS_ORG_ID": "org"}
	opts := testOptions(env)
	opts.IsTerminal = func(io.Reader) bool { return true }
	opts.OutputsAreTerminals = true
	opts.In = strings.NewReader("\n")
	opts.OpenBrowser = func(context.Context, string) error {
		t.Error("unexpected browser")
		return errors.New("unexpected browser")
	}
	run := func(args ...string) execution { return execute(ctx, opts, args...) }

	if r := run("profiles", "create", "work", "--auth-type=oauth"); r.code != 0 {
		t.Fatal(r)
	}
	configPath := filepath.Join(env["DATALENS_CONFIG_DIR"], "config.json")
	if err := os.Chmod(configPath, 0400); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(configPath, 0600)
	before, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if r := run("profiles", "activate", "work"); r.code != 0 {
		t.Fatal(r)
	}
	if r := run("rpc", "getWorkbook"); r.code != 2 || !strings.Contains(r.stderr, "workbookId") {
		t.Fatal(r)
	}
	assertFailure(t, run("auth", "create-token", "--format=json"), 3, "AUTH_LOGIN_REQUIRED")
	for _, args := range [][]string{{"auth", "create-token", "--non-interactive"}, {"tenant", "settings", "show", "--format=json"}} {
		if r := run(args...); r.code != 3 || !strings.Contains(r.stderr, "auth login --profile=work") {
			t.Fatal(r)
		}
	}

	env["CI"] = "true"
	if r := run("auth", "create-token"); r.code != 3 {
		t.Fatal(r)
	}
	delete(env, "CI")

	opts.OutputsAreTerminals = false
	if r := run("auth", "create-token"); r.code != 3 {
		t.Fatal(r)
	}

	opts.OutputsAreTerminals = true
	opts.In = strings.NewReader("no\n")
	if r := run("tenant", "settings", "show"); r.code != 3 || !strings.Contains(r.stderr, "Press Enter") {
		t.Fatal(r)
	}

	opts.In = strings.NewReader("no\n")
	if r := run("lakehouse", "jobs", "get", "--job-id=job-1", "--format=table"); r.code != 3 || !strings.Contains(r.stderr, "Press Enter") {
		t.Fatal(r)
	}

	opts.In = strings.NewReader("\n")
	opts.OpenBrowser = browserCallback("code=secret-code")
	var exchanges, calls int
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "https://auth.yandex.cloud/oauth/userinfo" {
			return schemaResponse(`{"sub":"work-account"}`), nil
		}

		if r.URL.Host == "auth.yandex.cloud" {
			exchanges++
			if r.ParseForm() != nil || r.Header.Get("DPoP") == "" {
				t.Fatal("bad token request")
			}
			switch exchanges {
			case 1:
				if r.PostForm.Get("code") != "secret-code" {
					t.Fatal("missing authorization code")
				}
				return schemaResponse(`{"access_token":"initial","refresh_token":"secret-refresh","expires_in":3600}`), nil
			case 2:
				if r.PostForm.Get("refresh_token") != "secret-refresh" {
					t.Fatal("missing refresh token")
				}
				return schemaResponse(`{"access_token":"renewed","expires_in":3600}`), nil
			case 3:
				return nil, errors.New("temporary network failure")
			case 4, 5:
				resp := schemaResponse(`{"error":"` + refreshError + `"}`)
				resp.StatusCode = http.StatusBadRequest
				return resp, nil
			case 6:
				if r.PostForm.Get("code") != "secret-code" {
					t.Fatal("missing second authorization code")
				}
				return schemaResponse(`{"access_token":"relogin","refresh_token":"secret-next","expires_in":3600}`), nil
			}
			t.Fatal("unexpected exchange")
		}

		calls++
		if r.URL.Path != "/rpc/getTenantDetails" || r.Header.Get("Authorization") != "Bearer initial" ||
			r.Header.Get("x-dl-org-id") != "org" {
			t.Fatal("unexpected RPC")
		}
		return schemaResponse(`{"ok":true}`), nil
	})

	const prompt = signInHeader + defaultOAuth + openBrowserPrompt
	if r := run("tenant", "settings", "show"); r.code != 0 ||
		r.stderr != prompt+"Waiting for authentication...\n" || document(t, r.stdout)["ok"] != true {
		t.Fatal(r)
	}

	env["DATALENS_TOKEN"] = "env-secret"
	env["DATALENS_TOKEN_PATH"] = "missing"
	if r := run("auth", "create-token"); r.code != 0 || r.stdout != "initial\n" || r.stderr != "" {
		t.Fatal(r)
	}

	expire := func() {
		t.Helper()
		store := config.Store{Dir: env["DATALENS_CONFIG_DIR"]}
		data, err := store.ReadSession("work")
		if err != nil {
			t.Fatal(err)
		}
		session := document(t, string(data))
		session["expiresAt"] = time.Now().Add(-time.Hour)
		data, err = json.Marshal(session)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		profile := doc.Profiles["work"].Profile
		if err := store.SaveSession(ctx, "work", profile, profile.ProfileState, data); err != nil {
			t.Fatal(err)
		}
	}

	expire()
	result := run("auth", "create-token", "--format=json", "--non-interactive")
	if result.code != 0 || result.stderr != "" {
		t.Fatal(result)
	}
	got := document(t, result.stdout)
	expiresAt, err := time.Parse(time.RFC3339, got["expiresAt"].(string))
	if len(got) != 2 || got["accessToken"] != "renewed" || err != nil || time.Until(expiresAt) < 59*time.Minute {
		t.Fatal(result)
	}

	expire()
	if r := run("auth", "create-token"); r.code != 3 || strings.Contains(r.stderr, "Press Enter") || r.stdout != "" {
		t.Fatal(r)
	}
	assertFailure(t, run("auth", "create-token", "--format=json"), 3, "AUTH_LOGIN_REQUIRED")

	opts.In = strings.NewReader("\n")
	const repeatPrompt = signInHeader + savedSubject + defaultOAuth + openBrowserPrompt
	if r := run("auth", "create-token"); r.code != 0 || r.stdout != "relogin\n" ||
		r.stderr != repeatPrompt+"Waiting for authentication...\n" {
		t.Fatal(r)
	}
	if exchanges != 6 || calls != 1 {
		t.Fatalf("%d exchanges, %d RPCs", exchanges, calls)
	}

	if r := run("auth", "logout"); r.code != 0 {
		t.Fatal(r)
	}
	if after, err := os.Stat(configPath); err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("activation, sign-in, refresh or logout rewrote the read-only config")
	}
	assertFailure(t, run("auth", "create-token", "--format=json"), 3, "AUTH_LOGIN_REQUIRED")
}

func TestCloudSessionUsesConfiguredEndpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts, store := setupOptions(t, "")
	const issuer = "https://oauth.example.org/base"
	const api = "https://api.example.org/dl"
	run := func(args ...string) execution { return execute(ctx, opts, args...) }
	if r := run("profiles", "create", "work", "--installation-type=cloud", "--organization=org",
		"--endpoint=https://ui.example.org", "--api-endpoint="+api+"/", "--oauth-endpoint="+issuer+"/"); r.code != 0 {
		t.Fatal(r)
	}

	configFile := filepath.Join(store.Dir, "config.json")
	readConfig := func() string {
		t.Helper()
		data, err := os.ReadFile(configFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	original := readConfig()

	opts.OpenBrowser = browserCallbackAt(issuer, "code=secret-code")
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case issuer + "/oauth/userinfo":
			return schemaResponse(`{"sub":"work-account"}`), nil
		case issuer + "/oauth/token":
			return schemaResponse(`{"access_token":"initial","refresh_token":"secret-refresh","expires_in":3600}`), nil
		case api + "/rpc/getTenantDetails":
			if r.Header.Get("Authorization") != "Bearer initial" {
				t.Fatal("unexpected bearer token")
			}
			return schemaResponse(`{"ok":true}`), nil
		default:
			t.Fatalf("unexpected request to %s", r.URL)
			return nil, nil
		}
	})

	if r := run("auth", "login"); r.code != 0 || !strings.Contains(r.stderr, issuer) || strings.Contains(r.stderr, api) {
		t.Fatal(r)
	}
	stateFile := filepath.Join(store.Dir, "state.json")
	state, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	saved := document(t, string(state))
	binding := saved["profiles"].(map[string]any)["work"].(map[string]any)
	if readConfig() != original || saved["credentialStorage"] != "keyring" || binding["subjectId"] != "work-account" {
		t.Fatal("expected login to update only the local state")
	}
	if r := run("tenant", "settings", "show"); r.code != 0 || document(t, r.stdout)["ok"] != true {
		t.Fatal(r)
	}

	opts.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected request after a profile change")
		return nil, nil
	})
	for _, change := range []struct{ path, before, from, to string }{
		{configFile, original, issuer, "https://changed.example.org"},
		{configFile, original, api, "https://changed.example.org"},
		{stateFile, string(state), "work-account", "another-account"},
	} {
		changed := strings.Replace(change.before, change.from, change.to, 1)
		if changed == change.before {
			t.Fatalf("missing profile value %s", change.from)
		}
		if err := os.WriteFile(change.path, []byte(changed), 0600); err != nil {
			t.Fatal(err)
		}
		assertFailure(t, run("auth", "create-token", "--format=json"), 3, "AUTH_LOGIN_REQUIRED")
		if err := os.WriteFile(change.path, []byte(change.before), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
