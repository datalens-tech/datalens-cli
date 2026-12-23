package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cloudauth"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const loginTimeout = 5 * time.Minute

func (a *app) cloudClient(profile profileContext) *cloudauth.Client {
	cloud := cloudauth.New(config.Store{Dir: profile.dir}, profile.name, profile.Profile, a.options.Transport)
	cloud.OpenBrowser = a.options.OpenBrowser
	cloud.ConfirmFileStorage = a.confirmFileStorage
	return cloud
}

func (a *app) canPromptForSignIn() bool {
	return !a.nonInteractive && a.format != "json" && a.options.OutputsAreTerminals && !a.inCI()
}

func (a *app) confirmFileStorage(ctx context.Context) error {
	if a.allowFileStorage {
		return nil
	}
	required := &output.Error{
		Code: "CONFIRMATION_REQUIRED", ExitCode: 2,
		Message: "The system keyring is unavailable. Retry in an interactive terminal or pass --confirm-weak-credentials-storage to allow encrypted files for all Cloud OAuth profiles in this configuration.",
	}
	if !a.canPromptForSignIn() {
		return required
	}

	const prompt = "The system keyring is unavailable.\n" +
		"The CLI can use encrypted files instead, but this is less secure.\n\n" +
		"Use encrypted file storage for all Cloud OAuth profiles? [y/N] "
	if _, err := fmt.Fprint(a.options.Err, prompt); err != nil {
		return err
	}

	scanner := bufio.NewScanner(a.options.In)
	scanned := make(chan bool, 1)
	go func() { scanned <- scanner.Scan() }()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case ok := <-scanned:
		if !ok {
			return required
		}
	}

	switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
	case "y", "yes":
		return nil
	default:
		return &output.Error{Code: "CONFIRMATION_DECLINED", ExitCode: 1, Message: "Sign-in cancelled. Enable the system keyring or retry sign-in to allow encrypted files."}
	}
}

func (a *app) oauthProfile() (profileContext, error) {
	profile, err := a.selectedProfile()
	if err != nil {
		return profileContext{}, err
	}
	if profile.Installation != "cloud" {
		return profileContext{}, &output.Error{
			Code:     "UNSUPPORTED_INSTALLATION",
			ExitCode: 2,
			Message:  fmt.Sprintf("Select a Cloud profile with --profile. The selected profile uses %s.", profile.Installation),
		}
	}
	if profile.AuthType != config.AuthOAuth {
		return profileContext{}, usageError("Select a Cloud profile configured with --auth-type=oauth.")
	}
	return profile, nil
}

func (a *app) authCommand() *cobra.Command {
	auth := &cobra.Command{
		Use:   "auth",
		Short: "Manage local Yandex Cloud sessions",
		Args:  groupArgs,
		RunE:  showHelp,
	}
	auth.AddCommand(
		a.loginCommand(),
		a.logoutCommand(),
		a.createTokenCommand(),
	)
	return auth
}

func (a *app) loginCommand() *cobra.Command {
	login := &cobra.Command{
		Use:     "login",
		Short:   "Sign in to Yandex Cloud in a browser",
		Args:    exactArgs(0),
		Long:    "Sign in on this computer and save a Cloud session for the selected profile.",
		Example: "  datalens auth login --profile=work",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if a.nonInteractive || a.format != "text" {
				return usageError("Run 'datalens auth login' in an interactive terminal with text output.")
			}

			profile, err := a.oauthProfile()
			if err != nil {
				return err
			}
			return a.login(cmd.Context(), profile)
		},
	}
	login.Flags().Duration("timeout", loginTimeout, "Time limit for browser sign-in and token exchange")
	return login
}

func (a *app) logoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove the local Cloud session",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			profile, err := a.oauthProfile()
			if err != nil {
				return err
			}

			store := config.Store{Dir: profile.dir}
			if err := store.DeleteSession(cmd.Context(), profile.name); err != nil {
				return err
			}
			return a.writer.Result(
				map[string]string{"name": profile.name},
				fmt.Sprintf("Cleared the local Cloud session for profile %s.\n", profile.name),
			)
		},
	}
}

func (a *app) createTokenCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "create-token",
		Short:   "Print an IAM token from the selected Cloud OAuth session",
		Args:    exactArgs(0),
		Long:    "Print the cached IAM token or refresh it when needed. Uses only the Cloud OAuth session. With --format=json, prints accessToken and expiresAt. Keep the output private.",
		Example: "  datalens auth create-token --profile=work --format=json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			profile, err := a.oauthProfile()
			if err != nil {
				return err
			}

			token, err := a.sessionToken(cmd, profile)
			if err != nil {
				return err
			}
			return a.writer.Result(token, token.Value+"\n")
		},
	}
}

func signInDetails(profile profileContext) string {
	message := fmt.Sprintf("Sign in to Yandex Cloud for profile '%s'.\n", profile.name)
	if profile.SubjectID != "" {
		message += "Subject ID: " + profile.SubjectID + "\n"
	}
	return message + "OAuth endpoint: " + profile.OAuthEndpoint + "\n"
}

func (a *app) login(ctx context.Context, profile profileContext) error {
	cloud := a.cloudClient(profile)
	if _, err := fmt.Fprint(a.options.Err, signInDetails(profile)); err != nil {
		return err
	}
	if err := cloud.Login(ctx, a.options.Err); err != nil {
		return err
	}
	return a.writer.Result(
		map[string]string{"name": profile.name},
		fmt.Sprintf("Successfully signed in to Yandex Cloud for profile '%s'.\n", profile.name),
	)
}

func (a *app) sessionToken(cmd *cobra.Command, profile profileContext) (cloudauth.AccessToken, error) {
	cloud := a.cloudClient(profile)
	token, err := cloud.Token(cmd.Context())

	var problem *output.Error
	if !errors.As(err, &problem) || problem.Code != "AUTH_LOGIN_REQUIRED" || !a.canPromptForSignIn() {
		return token, err
	}

	err = a.withExtraTime(cmd, loginTimeout, func(parent context.Context) error {
		signIn, cancel := context.WithTimeout(parent, loginTimeout)
		defer cancel()

		if _, err := fmt.Fprint(cmd.ErrOrStderr(), signInDetails(profile), "\nPress Enter to open your browser..."); err != nil {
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

		if err := cloud.Login(signIn, cmd.ErrOrStderr()); err != nil {
			return err
		}
		token, err = cloud.Token(signIn)
		return err
	})
	return token, err
}
