package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func resolveTestToken(ctx context.Context, profile config.Profile, lookup func(string) string, explicit *string) (string, error) {
	a := app{options: Options{LookupEnv: lookup}}
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().StringVar(&a.authToken, "auth-token", "", "")
	if explicit != nil {
		if err := cmd.Flags().Set("auth-token", *explicit); err != nil {
			return "", err
		}
	}
	return a.resolveToken(cmd, profileContext{Profile: profile})
}

func requireCode(t *testing.T, err error, code string, exit int) {
	t.Helper()
	var failure *output.Error
	if !errors.As(err, &failure) || failure.Code != code || failure.ExitCode != exit {
		t.Fatalf("got %v; want %s and exit %d", err, code, exit)
	}
}

func TestResolveToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("from-file\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DATALENS_TOKEN": "from-env", "DATALENS_TOKEN_PATH": path}
	lookup := func(name string) string { return env[name] }
	resolve := func(flag *string) (string, error) {
		return resolveTestToken(t.Context(), config.Profile{Installation: "yateam", AuthType: config.AuthStaticToken}, lookup, flag)
	}
	explicit := "from-flag"
	check := func(flag *string, want string) {
		t.Helper()
		got, err := resolve(flag)
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	env["DATALENS_OAUTH_TOKEN"] = "from-oauth"
	check(&explicit, "from-flag")
	check(nil, "from-oauth")
	explicit = ""
	_, err := resolve(&explicit)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	env["DATALENS_OAUTH_TOKEN"] = "invalid token"
	_, err = resolve(nil)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	delete(env, "DATALENS_OAUTH_TOKEN")
	check(nil, "from-env")
	delete(env, "DATALENS_TOKEN")
	check(nil, "from-file")
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = resolve(nil)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	env["DATALENS_TOKEN_PATH"] = filepath.Dir(path)
	_, err = resolve(nil)
	requireCode(t, err, "AUTH_TOKEN_FILE_INVALID", 2)
	delete(env, "DATALENS_TOKEN_PATH")
	_, err = resolve(nil)
	requireCode(t, err, "AUTH_TOKEN_REQUIRED", 3)
	if !strings.Contains(err.Error(), "DATALENS_OAUTH_TOKEN") {
		t.Fatal("missing YaTeam token hint")
	}
	env["DATALENS_OAUTH_TOKEN"] = "from-oauth"
	for _, installation := range []string{"cloud", "on-premises", "stackland"} {
		_, err := resolveTestToken(t.Context(), config.Profile{Installation: installation, AuthType: config.AuthStaticToken}, lookup, nil)
		requireCode(t, err, "AUTH_TOKEN_REQUIRED", 3)
		if strings.Contains(err.Error(), "DATALENS_OAUTH_TOKEN") {
			t.Errorf("unexpected YaTeam token hint for %s", installation)
		}
	}
}

func TestProfileTokenCommand(t *testing.T) {
	lookup := func(string) string {
		t.Fatal("consulted the environment despite an explicit token or profile command")
		return ""
	}
	resolve := func(ctx context.Context, explicit *string, command []string) (string, error) {
		profile := config.Profile{Installation: "yateam", AuthType: config.AuthTokenCommand, TokenCommand: command}
		return resolveTestToken(ctx, profile, lookup, explicit)
	}
	missing := []string{filepath.Join(t.TempDir(), "private-argument")}
	explicit := "from-flag"
	_, err := resolve(t.Context(), &explicit, missing)
	requireCode(t, err, "INVALID_USAGE", 2)
	legacy := []string{filepath.FromSlash("./tools/helper"), "private-argument"}
	_, err = resolve(t.Context(), nil, legacy)
	requireCode(t, err, "AUTH_TOKEN_COMMAND_FAILED", 3)
	if !strings.Contains(err.Error(), "absolute path") || strings.Contains(err.Error(), "private-argument") {
		t.Fatalf("unexpected remediation for a saved relative token command: %v", err)
	}
	explicit = ""
	_, err = resolve(t.Context(), &explicit, missing)
	requireCode(t, err, "INVALID_USAGE", 2)

	for _, tc := range []struct{ name, value, code string }{
		{"plain", "a$b|c", ""},
		{"newline", "a$b|c\n", ""},
		{"CRLF", "a$b|c\r\n", ""},
		{"empty", "", "AUTH_TOKEN_INVALID"},
		{"multiline", "private-output\nextra\n", "AUTH_TOKEN_INVALID"},
		{"trailing space", "private-output ", "AUTH_TOKEN_INVALID"},
		{"bare carriage return", "private-output\r", "AUTH_TOKEN_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolve(t.Context(), nil, tokenHelper("echo", tc.value))
			if tc.code == "" {
				if err != nil || got != "a$b|c" {
					t.Fatal("did not read the token from stdout")
				}
				return
			}
			requireCode(t, err, tc.code, 3)
			if got != "" || strings.Contains(err.Error(), "private-") {
				t.Fatal("returned invalid token data")
			}
		})
	}

	for _, cmd := range [][]string{missing, tokenHelper("fail", "private-argument")} {
		got, err := resolve(t.Context(), nil, cmd)
		requireCode(t, err, "AUTH_TOKEN_COMMAND_FAILED", 3)
		if got != "" || strings.Contains(err.Error(), "private-") {
			t.Fatal("returned helper diagnostics, output, or arguments")
		}
	}
	_, err = resolve(t.Context(), nil, tokenHelper("oversized"))
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = resolve(ctx, nil, tokenHelper("sleep"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a timeout, got %v", err)
	}
}

func TestTokenCommandInheritedStdout(t *testing.T) {
	for _, tc := range []struct{ name, output, exit, code string }{
		{"with newline", "token\n", "0", ""},
		{"without newline", "token", "0", ""},
		{"invalid output", "token\nextra", "0", "AUTH_TOKEN_INVALID"},
		{"nonzero exit", "token\n", "7", "AUTH_TOKEN_COMMAND_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			token, err := runTokenCommand(ctx, tokenHelper("spawn", t.TempDir(), tc.output, tc.exit), nil)
			if tc.code != "" {
				requireCode(t, err, tc.code, 3)
			} else if err != nil || token != "token" {
				t.Fatalf("expected token from successful helper, got error %v", err)
			}
		})
	}
}

func tokenHelper(args ...string) []string {
	return append([]string{os.Args[0], "-test.run=^TestTokenCommandHelper$", "--"}, args...)
}

func TestTokenCommandHelper(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 {
		return
	}
	switch args[0] {
	case "echo":
		io.WriteString(os.Stdout, args[1])
	case "fail":
		io.WriteString(os.Stdout, "private-output")
		io.WriteString(os.Stderr, "private-diagnostics")
		os.Exit(7)
	case "oversized":
		io.WriteString(os.Stdout, strings.Repeat("x", maxTokenSize+1))
	case "sleep":
		time.Sleep(10 * time.Second)
	case "spawn":
		argv := tokenHelper("hold-pipe", args[1])
		child := exec.Command(argv[0], argv[1:]...)
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		io.WriteString(os.Stdout, args[2])
		if args[3] == "7" {
			os.Exit(7)
		}
	case "hold-pipe":
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat(args[1]); err != nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	default:
		t.Fatal("unknown token test helper mode")
	}
	os.Exit(0)
}
