package cloudauth

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"sync/atomic"
	"time"
)

func openBrowser(ctx context.Context, address string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", address)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", address)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", address)
	}
	return cmd.Run()
}

type callback struct {
	code string
	err  error
}

func (c Client) authorize(ctx context.Context, key *rsa.PublicKey, subjectID string, out io.Writer) (url.Values, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, failure("Cannot listen on 127.0.0.1 for the Cloud sign-in callback.")
	}
	host := listener.Addr().String()
	redirect := "http://" + host + "/auth/callback"

	state, verifier := randomValue(), randomValue()
	challenge := sha256.Sum256([]byte(verifier))

	params := url.Values{
		"client_id":             {clientID},
		"response_type":         {"code"},
		"scope":                 {"openid offline_access"},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge":        {encode(challenge[:])},
		"code_challenge_method": {"S256"},
		"dpop_jkt":              {thumbprint(key)},
	}
	if subjectID == "" {
		params.Set("prompt", "select_account")
	} else {
		params.Set("yc_sub_hint", subjectID)
	}
	address := c.issuer + "/oauth/authorize?" + params.Encode()

	var accepted atomic.Bool
	done := make(chan callback, 1)

	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")

		q := r.URL.Query()
		if r.Method != http.MethodGet || r.Host != host || r.URL.Path != "/auth/callback" ||
			len(q["state"]) != 1 || q.Get("state") != state {
			http.NotFound(w, r)
			return
		}

		result := callback{code: q.Get("code")}
		message := "You can close this tab and return to the terminal."
		if q.Has("error") || len(q["code"]) != 1 || result.code == "" {
			result.err = failure("Cloud sign-in was cancelled or the authorization response was invalid.")
			message = "Sign-in failed. Return to the terminal."
		}

		if !accepted.CompareAndSwap(false, true) {
			http.Error(w, "Sign-in already completed.", http.StatusGone)
			return
		}

		io.WriteString(w, message)
		done <- result
	})

	defer server.Close()
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			if accepted.CompareAndSwap(false, true) {
				done <- callback{err: failure("The Cloud sign-in callback server stopped.")}
			}
		}
	}()

	open := c.OpenBrowser
	if open == nil {
		open = openBrowser
	}

	browserCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	opened := make(chan error, 1)
	go func() { opened <- open(browserCtx, address) }()

	fmt.Fprintln(out, "Waiting for authentication...")
	for {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)

		case err := <-opened:
			if err != nil {
				fmt.Fprintln(out, "Open this URL in a browser on this computer to sign in:\n"+address)
			}

		case response := <-done:
			// Finish the browser response before closing the loopback server.
			drain, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			server.Shutdown(drain)

			if response.err != nil {
				return nil, response.err
			}

			return url.Values{
				"grant_type":    {"authorization_code"},
				"redirect_uri":  {redirect},
				"code":          {response.code},
				"code_verifier": {verifier},
			}, nil
		}
	}
}
