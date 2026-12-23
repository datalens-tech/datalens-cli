package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const gatewayUploadDetail = "type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.FileUploadsRequired"

func TestLakehouseOperationSanitizesErrorMessage(t *testing.T) {
	client := LakehouseClient{Token: "sensitive-token"}
	for _, tc := range []struct{ message, want string }{
		{"Bearer sensitive-token", ""},
		{"Job   failed", "Job failed"},
	} {
		raw := json.RawMessage(`{"id":"op","done":true,"error":{"code":7,"message":"` + tc.message + `"}}`)
		op, err := client.decodeJobOperation(raw, "getLakehouseOperation")
		if err != nil || op.Error == nil || op.Error.Code == nil || *op.Error.Code != 7 || op.Error.Message != tc.want {
			t.Fatalf("unexpected operation error: %+v, %v", op.Error, err)
		}
	}
}

func TestLakehouseOperationReadsMixedCaseFields(t *testing.T) {
	client := LakehouseClient{Token: "test-token"}
	operation, err := client.decodeJobOperation(json.RawMessage(`{
		"ID": "operation",
		"Done": true,
		"Metadata": {"metadata": {"id": "job-instance"}},
		"Response": {"id": "created-job"}
	}`), "getLakehouseOperation")
	if err != nil {
		t.Fatal(err)
	}
	if operation.ID != "operation" || !operation.Done ||
		operation.JobInstanceID() != "job-instance" || operation.CreatedJobID() != "created-job" {
		t.Fatalf("unexpected operation: %+v", operation)
	}
}

func TestLakehouseRequestTimeoutDuringResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := exchangeTransport(func(r *http.Request) (*http.Response, error) {
			body := responseReaderFunc(func([]byte) (int, error) {
				<-r.Context().Done()
				return 0, r.Context().Err()
			})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		})
		client := LakehouseClient{
			Profile:        testRPCProfile(t, config.Profile{Installation: "cloud", OrganizationID: "org"}),
			Transport:      transport,
			Token:          "fake-token",
			RequestTimeout: time.Second,
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := client.GetJob(ctx, "job")
		requireCode(t, err, "API_REQUEST_TIMEOUT", 1)
		_, err = client.ExecuteJob(ctx, ExecuteJobRequest{JobID: "job"})
		requireCode(t, err, "API_REQUEST_TIMEOUT", 1)
		if ctx.Err() != nil {
			t.Fatal("request timeout cancelled the command")
		}
	})
}

func TestLakehouseUploadRequirementsAreLimitedToCreateJob(t *testing.T) {
	const key = "test-creation-key"
	const uploadDetails = `"details":{"details":[{"@type":"` + gatewayUploadDetail + `","fileUploads":[{"sha256":"file-hash","presignedUrl":"https://storage.example/file"}]}]}`
	const uploadCode = `"code":"GATEWAY_REQUEST_ERROR"`
	profile := testRPCProfile(t, config.Profile{Installation: "cloud", OrganizationID: "org"})
	for _, test := range []struct {
		name          string
		status        int
		body          string
		create        bool
		uploads       bool
		wantCode      string
		wantAPICode   string
		wantRequestID string
	}{
		{
			name:    "create reads upload requirements beyond the diagnostic limit",
			body:    "{" + uploadCode + "," + uploadDetails + ",\"padding\":\"" + strings.Repeat("x", 64<<10) + "\"}",
			create:  true,
			uploads: true,
		},
		{
			name:          "ordinary RPC returns diagnostics",
			body:          "{" + uploadCode + "," + uploadDetails + "}",
			wantCode:      "API_ERROR",
			wantAPICode:   "GATEWAY_REQUEST_ERROR",
			wantRequestID: "request-id",
		},
		{
			name:          "ordinary bad requests return diagnostics",
			body:          `{"code":"CLOUD_ENV_NOT_READY","message":"Cloud environment is not ready"}`,
			create:        true,
			wantCode:      "API_ERROR",
			wantAPICode:   "CLOUD_ENV_NOT_READY",
			wantRequestID: "request-id",
		},
		{
			name:          "ignores upload fields in an unrelated typed detail",
			body:          `{"code":"GATEWAY_REQUEST_ERROR","details":{"details":[{"@type":"type.googleapis.com/google.rpc.BadRequest","fileUploads":[]}]}}`,
			create:        true,
			wantCode:      "API_ERROR",
			wantAPICode:   "GATEWAY_REQUEST_ERROR",
			wantRequestID: "request-id",
		},
		{
			name:          "does not recognize upload requirements with the old HTTP status",
			status:        http.StatusPreconditionFailed,
			body:          "{" + uploadCode + "," + uploadDetails + "}",
			create:        true,
			wantCode:      "API_ERROR",
			wantAPICode:   "GATEWAY_REQUEST_ERROR",
			wantRequestID: "request-id",
		},
		{
			name:          "empty upload instructions retain HTTP status and header request ID",
			body:          `{"code":"GATEWAY_REQUEST_ERROR","details":{"details":[{"@type":"` + gatewayUploadDetail + `","fileUploads":[]}]}}`,
			create:        true,
			wantCode:      "API_INVALID_RESPONSE",
			wantRequestID: "request-id",
		},
		{
			name:          "malformed upload instructions retain HTTP status and body request ID",
			body:          `{"code":"GATEWAY_REQUEST_ERROR","requestId":"body-id","details":{"details":[{"@type":"` + gatewayUploadDetail + `","fileUploads":"invalid"}]}}`,
			create:        true,
			wantCode:      "API_INVALID_RESPONSE",
			wantRequestID: "body-id",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := test.status
			if status == 0 {
				status = http.StatusBadRequest
			}
			transport := exchangeTransport(func(request *http.Request) (*http.Response, error) {
				var payload struct {
					IdempotencyKey string `json:"idempotencyKey"`
				}
				if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if got := payload.IdempotencyKey; (test.create && got != key) || (!test.create && got != "") {
					t.Errorf("unexpected idempotency key %q", got)
				}
				if keyHeader := request.Header.Get("Idempotency-Key"); keyHeader != "" {
					t.Errorf("unexpected Idempotency-Key header %q", keyHeader)
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"X-Request-Id": {"request-id"}},
					Body:       io.NopCloser(strings.NewReader(test.body)),
				}, nil
			})
			var err error
			if test.create {
				client := LakehouseClient{Profile: profile, Transport: transport, Token: "test-token"}
				_, err = client.CreateJob(t.Context(), CreateJobRequest{IdempotencyKey: key})
			} else {
				_, err = Call(t.Context(), transport, profile, "createLakehouseJob", json.RawMessage("{}"), "test-token")
			}
			if test.uploads {
				var pending *UploadsRequired
				if !errors.As(err, &pending) || len(pending.FileUploads) != 1 || pending.FileUploads[0].SHA256 != "file-hash" {
					t.Fatalf("expected file upload instructions, got %v", err)
				}
				return
			}
			var failure *output.Error
			if !errors.As(err, &failure) || failure.Code != test.wantCode || failure.HTTPStatus != status ||
				failure.APICode != test.wantAPICode || failure.RequestID != test.wantRequestID {
				t.Fatalf("expected ordinary HTTP diagnostics, got %#v", err)
			}
		})
	}
}

func TestLakehouseCreateKeepsReadingUploadRequirementsWhileDataArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		transport := exchangeTransport(func(request *http.Request) (*http.Response, error) {
			body, writer := io.Pipe()
			go func() {
				defer writer.Close()
				for _, chunk := range []string{
					`{"code":"GATEWAY_REQUEST_ERROR","details":{"grpcCode":9,`,
					`"details":[{"@type":"` + gatewayUploadDetail + `","fileUploads":[{"sha256":"file-hash","presignedUrl":"https://storage.example/file"}]}]}}`,
				} {
					select {
					case <-request.Context().Done():
						_ = writer.CloseWithError(context.Cause(request.Context()))
						return
					case <-time.After(600 * time.Millisecond):
					}
					if _, err := io.WriteString(writer, chunk); err != nil {
						return
					}
				}
			}()
			return &http.Response{StatusCode: http.StatusBadRequest, Body: body, ContentLength: -1}, nil
		})
		profile := testRPCProfile(t, config.Profile{Installation: "cloud", OrganizationID: "org"})
		client := LakehouseClient{Profile: profile, Transport: transport, Token: "test-token"}
		_, err := client.CreateJob(ctx, CreateJobRequest{IdempotencyKey: "test-creation-key"})
		var uploads *UploadsRequired
		if !errors.As(err, &uploads) || len(uploads.FileUploads) != 1 || uploads.FileUploads[0].SHA256 != "file-hash" {
			t.Fatalf("expected the complete upload instructions, got %v", err)
		}
	})
}

func TestLakehouseCreateStalledBadRequestKeepsHTTPError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Request-Id", "request-id")
		writer.WriteHeader(http.StatusBadRequest)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	profile := config.Profile{Installation: "cloud", OrganizationID: "org", APIEndpoint: server.URL}
	client := LakehouseClient{Profile: profile, Transport: server.Client().Transport, Token: "test-token"}
	_, err := client.CreateJob(ctx, CreateJobRequest{IdempotencyKey: "test-creation-key"})
	var failure *output.Error
	if !errors.As(err, &failure) || failure.Code != "API_ERROR" ||
		failure.HTTPStatus != http.StatusBadRequest || failure.RequestID != "request-id" {
		t.Fatalf("expected HTTP 400 with request ID before the command timeout, got %v", err)
	}
}
