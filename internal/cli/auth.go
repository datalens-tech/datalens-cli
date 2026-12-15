package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cloudauth"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const loginTimeout = 5 * time.Minute

func (a *app) cloudClient(p profileContext) *cloudauth.Client {
	cloud := cloudauth.New(config.Store{Dir: p.dir}, p.name, p.Profile, a.options.Transport)
	if cloud != nil {
		cloud.OpenBrowser = a.options.OpenBrowser
	}
	return cloud
}

func requireBrowserProfile(p profileContext) error {
	if p.Installation != "cloud" {
		return &output.Error{Code: "UNSUPPORTED_INSTALLATION", ExitCode: 2,
			Message: fmt.Sprintf("Select a Cloud profile with --profile. The selected profile uses %s.", p.Installation)}
	}
	if p.AuthType != config.AuthBrowser {
		return usageError("Select a Cloud profile configured with --auth-type=browser.")
	}
	return nil
}

func (a *app) authCommand() *cobra.Command {
	auth := &cobra.Command{Use: "auth", Short: "Manage local Yandex Cloud sessions", Args: groupArgs, RunE: showHelp}
	login := &cobra.Command{
		Use: "login", Short: "Sign in to Yandex Cloud in a browser", Args: exactArgs(0),
		Long:    "Sign in on this computer and save a Cloud session for the selected profile. The CLI uses the system keyring when available. Requires an interactive terminal and text output.",
		Example: "  datalens auth login --profile=work",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if a.nonInteractive || a.format != "text" || cmd.Flags().Changed("auth-token") {
				return usageError("Run 'datalens auth login' in an interactive terminal with text output and without --auth-token.")
			}
			p, err := a.selectedProfile()
			if err != nil {
				return err
			}
			return a.login(cmd.Context(), p)
		},
	}
	login.Flags().Duration("timeout", loginTimeout, "Time limit for browser sign-in and token exchange")
	auth.AddCommand(login, a.createTokenCommand(), &cobra.Command{
		Use: "logout", Short: "Remove the local Cloud session without revoking tokens in IAM", Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("auth-token") {
				return usageError("Omit --auth-token to remove the selected profile's local Cloud session.")
			}
			p, err := a.selectedProfile()
			if err != nil {
				return err
			}
			if err := requireBrowserProfile(p); err != nil {
				return err
			}
			store := config.Store{Dir: p.dir}
			if err := store.DeleteSession(cmd.Context(), p.name); err != nil {
				return err
			}
			return a.writer.Result(map[string]string{"name": p.name}, fmt.Sprintf("Cleared the local Cloud session for profile %s. Other token sources are unchanged.\n", p.name))
		},
	})
	return auth
}

const signInEndpoints = "OAuth endpoint: %s\nDataLens API: %s\n"

func (a *app) login(ctx context.Context, p profileContext) error {
	if err := requireBrowserProfile(p); err != nil {
		return err
	}
	cloud := a.cloudClient(p)
	if _, err := fmt.Fprintf(a.options.Err, signInEndpoints, p.OAuthEndpoint, p.RPCBaseURL()); err != nil {
		return err
	}
	if err := cloud.Login(ctx, a.options.Err); err != nil {
		return err
	}
	return a.writer.Result(map[string]string{"name": p.name}, fmt.Sprintf("Successfully signed in to Yandex Cloud for profile '%s'.\n", p.name))
}

func (a *app) createTokenCommand() *cobra.Command {
	return &cobra.Command{
		Use: "create-token", Short: "Print an IAM token from the selected Cloud browser session", Args: exactArgs(0),
		Long:    "Print the cached IAM token or refresh it when needed. Uses only the Cloud browser session. With --format=json, prints accessToken and expiresAt. Keep the output private.",
		Example: "  datalens auth create-token --profile=work --format=json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("auth-token") {
				return usageError("Omit --auth-token to obtain a token from the Cloud session.")
			}
			p, err := a.selectedProfile()
			if err != nil {
				return err
			}
			if err := requireBrowserProfile(p); err != nil {
				return err
			}
			cloud := a.cloudClient(p)
			token, err := a.sessionToken(cmd.Context(), cmd, p, cloud)
			if err != nil {
				return err
			}
			return a.writer.Result(token, token.Value+"\n")
		},
	}
}

func (a *app) sessionToken(ctx context.Context, cmd *cobra.Command, p profileContext, cloud *cloudauth.Client) (cloudauth.AccessToken, error) {
	token, err := cloud.Token(ctx)
	var problem *output.Error
	if !errors.As(err, &problem) || problem.Code != "AUTH_LOGIN_REQUIRED" ||
		a.nonInteractive || a.format != "text" || !a.options.OutputsAreTerminals || a.inCI() {
		return token, err
	}
	// No request has been sent to DataLens. Never retry a failed RPC.
	err = a.withExtraTime(cmd, loginTimeout, func(parent context.Context) error {
		signIn, cancel := context.WithTimeout(parent, loginTimeout)
		defer cancel()
		const prompt = "Sign in to Yandex Cloud for profile '%s'.\n" +
			signInEndpoints +
			"Your browser will open for authentication.\n" +
			"After signing in, return to the terminal.\n\nPress Enter to continue..."
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), prompt, p.name, p.OAuthEndpoint, p.RPCBaseURL()); err != nil {
			return err
		}
		answer := make(chan bool, 1)
		go func() {
			scanner := bufio.NewScanner(cmd.InOrStdin())
			answer <- scanner.Scan() && scanner.Text() == ""
		}()
		select {
		case <-signIn.Done():
			return context.Cause(signIn)
		case accepted := <-answer:
			if !accepted {
				return problem
			}
		}
		return cloud.Login(signIn, cmd.ErrOrStderr())
	})
	if err != nil {
		return cloudauth.AccessToken{}, err
	}
	return cloud.Token(cmd.Context())
}
