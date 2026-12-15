package api

import (
	"context"
	"io"
	"net/http"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

type Client struct {
	profile   config.Profile
	Transport http.RoundTripper
	token     string
}

type ClientOptions struct {
	Profile       config.Profile
	Transport     http.RoundTripper
	ExplicitToken *string
	LookupEnv     func(string) string
	HelperStderr  io.Writer
	CloudToken    func(context.Context) (string, error)
}

func NewClient(ctx context.Context, opts ClientOptions) (Client, error) {
	profile, err := config.NormalizeProfile(opts.Profile)
	if err != nil {
		return Client{}, err
	}
	if profile.RequiresOrganization() && profile.OrganizationID == "" {
		return Client{}, &output.Error{Code: "ORGANIZATION_REQUIRED", Message: "Set DATALENS_ORG_ID or specify --organization=ID when creating the profile.", ExitCode: 2}
	}
	opts.Profile = profile
	token, err := opts.resolveToken(ctx)
	if err != nil {
		return Client{}, err
	}
	return Client{profile: profile, Transport: opts.Transport, token: token}, nil
}
