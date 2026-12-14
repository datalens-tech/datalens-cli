package api

import (
	"context"
	"io"
	"net/http"

	"github.com/datalens-tech/datalens-cli/internal/config"
)

type Client struct {
	Profile   config.Profile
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

// NewClient resolves one credential for the lifetime of a command.
func NewClient(ctx context.Context, opts ClientOptions) (Client, error) {
	profile, err := normalizeRPCProfile(opts.Profile)
	if err != nil {
		return Client{}, err
	}
	opts.Profile = profile
	token, err := opts.resolveToken(ctx)
	if err != nil {
		return Client{}, err
	}
	return Client{Profile: profile, Transport: opts.Transport, token: token}, nil
}
