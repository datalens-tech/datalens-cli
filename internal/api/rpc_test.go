package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func testRPCClient(t *testing.T, profile config.Profile, transport http.RoundTripper, token string) Client {
	t.Helper()
	profile, err := config.NormalizeProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	return Client{Profile: profile, Transport: transport, Token: token}
}

func TestRPCInstallationHeadersAndPayload(t *testing.T) {
	for _, test := range []struct{ installation, scheme, org string }{
		{"cloud", "Bearer", "test-org"},
		{"yateam", "OAuth", ""},
		{"on-premises", "Bearer", ""},
		{"stackland", "Bearer", "test-org"},
	} {
		t.Run(test.installation, func(t *testing.T) {
			const args = `{"id":9007199254740993}`
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RequestURI() != "/custom/api/rpc/getDetails" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if got := r.Header.Get("Authorization"); got != test.scheme+" fake-token" {
					t.Error("unexpected auth header")
				}
				if r.Header.Get("x-dl-org-id") != test.org || r.Header.Get("x-dl-api-version") != "3" ||
					r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" ||
					!strings.HasPrefix(r.UserAgent(), "datalens-cli/") {
					t.Error("unexpected request headers")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != args {
					t.Errorf("unexpected arguments: %s %v", body, err)
				}
				io.WriteString(w, "[9007199254740993]")
			}))
			defer srv.Close()
			p := config.Profile{Installation: test.installation, APIEndpoint: srv.URL + "/custom/api/", Endpoint: srv.URL, OrganizationID: test.org}
			client := testRPCClient(t, p, srv.Client().Transport, "fake-token")
			res, err := client.Call(t.Context(), "getDetails", json.RawMessage(args))
			if err != nil || string(res) != "[9007199254740993]" {
				t.Fatalf("got %s, %v", res, err)
			}
		})
	}
}

func TestValidateRPC(t *testing.T) {
	for _, tc := range []struct{ action, args string }{
		{"getTenantDetails", "[]"}, {"getTenantDetails", "null"}, {"getTenantDetails", "{} {}"},
		{"getTenantDetails", "\u00a0{}"},
		{"getTenantDetails", "{\"label\":\"\xff\"}"},
		{"../settings", "{}"}, {"path/action", "{}"}, {"get?query=1", "{}"}, {"get%2Faction", "{}"},
	} {
		requireCode(t, ValidateRPC(tc.action, json.RawMessage(tc.args)), "INVALID_USAGE", 2)
	}
}

func TestRPCErrorHandling(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		code, body   string
	}{
		{401, 3, "AUTH_REJECTED", "server-only-detail"},
		{403, 1, "API_ERROR", "server-only-detail"},
		{500, 1, "API_ERROR", "server-only-detail"},
		{307, 1, "API_ERROR", "server-only-detail"},
		{200, 1, "API_INVALID_RESPONSE", "server-only-detail"},
		{200, 1, "API_INVALID_RESPONSE", "{\"label\":\"\xff\"}"},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rpc/test" {
				t.Error("followed a redirect")
			}
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		p := config.Profile{Installation: "on-premises", Endpoint: srv.URL, APIEndpoint: srv.URL}
		client := testRPCClient(t, p, srv.Client().Transport, "fake-token")
		_, err := client.Call(t.Context(), "test", json.RawMessage("{}"))
		srv.Close()
		requireCode(t, err, tc.code, tc.exit)
		if strings.Contains(err.Error(), "server-only-detail") {
			t.Fatal("exposed the error body")
		}
	}
}

func TestPermanentTransportError(t *testing.T) {
	for _, test := range []struct {
		err       error
		permanent bool
	}{
		{&tls.CertificateVerificationError{Err: errors.New("certificate rejected")}, true},
		{x509.HostnameError{}, true},
		{x509.CertificateInvalidError{}, true},
		{x509.UnknownAuthorityError{}, true},
		{x509.SystemRootsError{}, true},
		{http.ErrSchemeMismatch, true},
		{&net.AddrError{Err: "missing port"}, true},
		{&net.DNSError{IsNotFound: true}, true},
		{&net.DNSError{IsTemporary: true}, false},
		{errors.New("connection dropped"), false},
	} {
		wrapped := &url.Error{Op: http.MethodPost, Err: test.err}
		if got := IsPermanentTransportError(wrapped); got != test.permanent {
			t.Errorf("%T: permanent=%t, want %t", test.err, got, test.permanent)
		}
	}
}

func TestRPCRequestTimeoutDuringResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := exchangeTransport(func(r *http.Request) (*http.Response, error) {
			body := responseReaderFunc(func([]byte) (int, error) {
				<-r.Context().Done()
				return 0, r.Context().Err()
			})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		})
		client := testRPCClient(t, config.Profile{Installation: "yateam"}, transport, "fake-token")
		client.RequestTimeout = time.Second
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := client.Call(ctx, "getDetails", json.RawMessage("{}"))
		requireCode(t, err, "API_REQUEST_TIMEOUT", 1)
		if ctx.Err() != nil {
			t.Fatal("request timeout cancelled the command")
		}
	})
}

func TestRPCCancelDuringResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	p := config.Profile{Installation: "on-premises", Endpoint: srv.URL, APIEndpoint: srv.URL}
	client := testRPCClient(t, p, srv.Client().Transport, "fake-token")
	done := make(chan error, 1)
	go func() {
		_, err := client.Call(ctx, "test", json.RawMessage("{}"))
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case err := <-done:
		t.Fatalf("call failed before reaching server: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server never received the request")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v; want cancellation", err)
	}
}

func TestRPCCancelAtResponseEOF(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("stop reading the response")
	body := responseReaderFunc(func(p []byte) (int, error) {
		cancel(cause)
		// The transport can complete the body before delivering the cancellation.
		return copy(p, "{}"), io.EOF
	})
	transport := exchangeTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})
	client := testRPCClient(t, config.Profile{Installation: "yateam"}, transport, "fake-token")
	result, err := client.Call(ctx, "test", json.RawMessage("{}"))
	if result != nil || !errors.Is(err, cause) {
		t.Fatalf("got %s, %v; want cancellation cause %v", result, err, cause)
	}
}

type responseReaderFunc func([]byte) (int, error)

func (read responseReaderFunc) Read(p []byte) (int, error) { return read(p) }

func requireCode(t *testing.T, err error, code string, exit int) {
	t.Helper()
	var failure *output.Error
	if !errors.As(err, &failure) || failure.Code != code || failure.ExitCode != exit {
		t.Fatalf("got %v; want %s and exit %d", err, code, exit)
	}
}
