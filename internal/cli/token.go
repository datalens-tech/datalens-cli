package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const maxTokenSize = 64 << 10

func (a *app) resolveToken(cmd *cobra.Command, profile profileContext) (string, error) {
	if cmd.Flags().Changed("auth-token") {
		if profile.AuthType != config.AuthStaticToken {
			return "", usageError("--auth-token requires a profile with --auth-type=static-token.")
		}
		return validateToken(a.authToken)
	}

	switch profile.AuthType {
	case config.AuthStaticToken:
		return staticToken(profile.Installation, a.options.LookupEnv)

	case config.AuthOAuth:
		token, err := a.sessionToken(cmd, profile)
		return token.Value, err

	case config.AuthTokenCommand:
		if profile.HasRelativeTokenCommand() {
			return "", &output.Error{
				Code:     "AUTH_TOKEN_COMMAND_FAILED",
				Message:  "Set tokenCommand[0] in this profile's config.json entry to the executable's absolute path.",
				ExitCode: 3,
			}
		}

		var stderr io.Writer
		if a.format != "json" {
			stderr = &commandStream{ctx: cmd.Context(), dest: cmd.ErrOrStderr()}
		}
		return runTokenCommand(cmd.Context(), profile.TokenCommand, stderr)

	case config.AuthServiceAccount:
		return api.ExchangeServiceAccountToken(cmd.Context(), a.options.Transport, profile.Profile)

	default:
		return "", &output.Error{
			Code:     "PROFILE_INVALID",
			Message:  "Check the authentication type in the selected profile.",
			ExitCode: 2,
		}
	}
}

func staticToken(installation string, lookupEnv func(string) string) (string, error) {
	tokenSources := "DATALENS_TOKEN or DATALENS_TOKEN_PATH"
	if installation == "yateam" {
		if token := lookupEnv("DATALENS_OAUTH_TOKEN"); token != "" {
			return validateToken(token)
		}
		tokenSources = "DATALENS_OAUTH_TOKEN, DATALENS_TOKEN, or DATALENS_TOKEN_PATH"
	}
	if token := lookupEnv("DATALENS_TOKEN"); token != "" {
		return validateToken(token)
	}

	path := lookupEnv("DATALENS_TOKEN_PATH")
	if path == "" {
		return "", &output.Error{
			Code:     "AUTH_TOKEN_REQUIRED",
			Message:  "Pass --auth-token or set " + tokenSources + ".",
			ExitCode: 3,
		}
	}
	unreadable := &output.Error{Code: "AUTH_TOKEN_FILE_INVALID", Message: "DATALENS_TOKEN_PATH must point to a readable, regular token file.", ExitCode: 2}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", unreadable
	}
	file, err := os.Open(path)
	if err != nil {
		return "", unreadable
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxTokenSize+1))
	if err != nil || len(data) > maxTokenSize {
		return "", unreadable
	}
	token := strings.TrimSuffix(string(data), "\n")
	return validateToken(strings.TrimSuffix(token, "\r"))
}

func runTokenCommand(ctx context.Context, argv []string, helperStderr io.Writer) (string, error) {
	var stdout tokenCommandOutput
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = &stdout
	cmd.Stderr = helperStderr
	// A helper can exit while its descendants still hold stdout open.
	cmd.WaitDelay = 100 * time.Millisecond
	err := cmd.Run()
	if cause := context.Cause(ctx); cause != nil {
		return "", cause
	}
	if stdout.oversized {
		return "", &output.Error{Code: "AUTH_TOKEN_INVALID", Message: "The profile token command output exceeds 64 KiB.", ExitCode: 3}
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		message := "Could not get a token from the profile command. Check that it runs successfully."
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			message = fmt.Sprintf("The profile token command failed (exit code %d).", exitError.ExitCode())
		}
		return "", &output.Error{Code: "AUTH_TOKEN_COMMAND_FAILED", Message: message, ExitCode: 3}
	}
	token := stdout.data.String()
	if line, ok := strings.CutSuffix(token, "\n"); ok {
		token = strings.TrimSuffix(line, "\r")
	}
	return validateToken(token)
}

type tokenCommandOutput struct {
	data      strings.Builder
	oversized bool
}

func (w *tokenCommandOutput) Write(p []byte) (int, error) {
	if len(p) > maxTokenSize-w.data.Len() {
		w.oversized = true
		return 0, io.ErrShortBuffer
	}
	return w.data.Write(p)
}

func validateToken(token string) (string, error) {
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", &output.Error{Code: "AUTH_TOKEN_INVALID", Message: "Supply a nonempty token without whitespace or control characters.", ExitCode: 3}
	}
	return token, nil
}
