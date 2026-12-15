package api

import (
	"net/http"

	"github.com/datalens-tech/datalens-cli/internal/config"
)

type Client struct {
	Profile   config.Profile
	Transport http.RoundTripper
	Token     string `json:"-"`
}
