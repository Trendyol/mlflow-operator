package mlflow

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientListModelVersionsPaginationAndAuth(t *testing.T) {
	t.Parallel()

	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/2.0/mlflow/registered-models/search":
			switch r.URL.Query().Get("page_token") {
			case "":
				next := "page-2"
				_ = json.NewEncoder(w).Encode(RegisteredModelsResponse{
					RegisteredModels: []RegisteredModel{{Name: "Model'A"}},
					NextPageToken:    &next,
				})
			case "page-2":
				empty := ""
				_ = json.NewEncoder(w).Encode(RegisteredModelsResponse{
					RegisteredModels: []RegisteredModel{{Name: "ModelB"}},
					NextPageToken:    &empty,
				})
			default:
				http.Error(w, "unexpected page token", http.StatusBadRequest)
			}
		case "/api/2.0/mlflow/model-versions/search":
			filter := r.URL.Query().Get("filter")
			if filter == "" {
				// Quoted model names use unfiltered search + client-side exact matching to avoid sqlparse escaping bugs.
				_ = json.NewEncoder(w).Encode(ModelVersionsResponse{
					ModelVersions: []ModelVersionDetail{
						{Name: "Model'A", Version: "1"},
						{Name: "OtherModel", Version: "9"},
					},
				})
				return
			}
			if filter == `name='ModelB'` {
				_ = json.NewEncoder(w).Encode(ModelVersionsResponse{
					ModelVersions: []ModelVersionDetail{
						{Name: "ModelB", Version: "2"},
						{Name: "ModelB", Version: "3"}, // Simulates concurrently deleted version returning 404 on get.
					},
				})
				return
			}
			http.Error(w, "unexpected filter: "+filter, http.StatusBadRequest)
		case "/api/2.0/mlflow/model-versions/get":
			name := r.URL.Query().Get("name")
			ver := r.URL.Query().Get("version")
			if name == "ModelB" && ver == "3" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(ModelVersionDetailResponse{
				ModelVersion: ModelVersionDetail{
					Name:            name,
					Version:         ver,
					CurrentStage:    "Production",
					ModelID:         "m-123",
					StorageLocation: "s3://bucket/models",
					Tags:            []ModelVersionTag{{Key: cpuRequestTagName, Value: "100m"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(ClientOptions{
		BaseURL: srv.URL + "/api/2.0/mlflow",
		Auth:    &AuthCredentials{BearerToken: "secret-token"},
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	models, err := c.ListModelVersions(context.Background())
	if err != nil {
		t.Fatalf("ListModelVersions() error = %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if authHeader != "Bearer secret-token" {
		t.Fatalf("expected Bearer auth header, got %q", authHeader)
	}
	if models[0].Name != "Model'A" || models[0].Version != "1" || len(models[0].Tags) != 1 {
		t.Fatalf("unexpected first model: %+v", models[0])
	}
}

func TestClientRetryAndPermanentStatusErrors(t *testing.T) {
	t.Parallel()

	t.Run("retries transient 503 then succeeds", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) < 3 {
				http.Error(w, "temporary overload", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(RegisteredModelsResponse{})
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{
			BaseURL:        srv.URL,
			MaxRetries:     3,
			RetryBaseDelay: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		if _, err := c.ListModelVersions(context.Background()); err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts.Load())
		}
	})

	t.Run("401 is permanent and never retried", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{
			BaseURL:        srv.URL,
			MaxRetries:     3,
			RetryBaseDelay: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		_, err = c.ListModelVersions(context.Background())
		if err == nil {
			t.Fatal("expected error for 401")
		}
		if !IsNonRetryable(err) {
			t.Fatalf("expected non-retryable error, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt without retries, got %d", attempts.Load())
		}
		var statusErr *APIStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected APIStatusError 401, got %v", err)
		}
	})
}

func TestClientStrictDecodingAndSizeLimit(t *testing.T) {
	t.Parallel()

	t.Run("rejects unknown JSON fields", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"registered_models":[],"unexpected_field":123}`))
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{BaseURL: srv.URL, RetryBaseDelay: 5 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		_, err = c.ListModelVersions(context.Background())
		if !IsNonRetryable(err) {
			t.Fatalf("expected non-retryable decode error, got %v", err)
		}
	})

	t.Run("rejects trailing JSON payload", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"registered_models":[]}{"extra":true}`))
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{BaseURL: srv.URL})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		_, err = c.ListModelVersions(context.Background())
		if !IsNonRetryable(err) {
			t.Fatalf("expected non-retryable decode error for trailing JSON, got %v", err)
		}
	})

	t.Run("rejects oversized responses", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"registered_models":[{"name":"` + strings.Repeat("a", 512) + `"}]}`))
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{
			BaseURL:          srv.URL,
			MaxResponseBytes: 128,
		})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		_, err = c.ListModelVersions(context.Background())
		if !IsNonRetryable(err) || NonRetryableReason(err) != "ResponseTooLarge" {
			t.Fatalf("expected ResponseTooLarge non-retryable error, got %v", err)
		}
	})

	t.Run("detects repeated pagination token loop", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok := "stuck-token"
			_ = json.NewEncoder(w).Encode(RegisteredModelsResponse{NextPageToken: &tok})
		}))
		defer srv.Close()

		c, err := NewClient(ClientOptions{BaseURL: srv.URL})
		if err != nil {
			t.Fatalf("NewClient() error = %v", err)
		}
		_, err = c.ListModelVersions(context.Background())
		if !IsNonRetryable(err) || NonRetryableReason(err) != "PaginationLoop" {
			t.Fatalf("expected PaginationLoop error, got %v", err)
		}
	})
}

func TestClientUpdateDescriptionAndCustomTLS(t *testing.T) {
	t.Parallel()

	var gotMethod, gotContentType, gotUser, gotPass string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		gotUser, gotPass, _ = r.BasicAuth()
		_ = json.NewEncoder(w).Encode(UpdateDescriptionResponse{
			RegisteredModel: RegisteredModel{Name: "fraud"},
		})
	}))
	defer srv.Close()

	caPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	})

	c, err := NewClient(ClientOptions{
		BaseURL: srv.URL,
		CAPEM:   caPEM,
		Auth:    &AuthCredentials{Username: "alice", Password: "s3cr3t"},
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	if err := c.UpdateRegisteredModelDescription(context.Background(), "fraud", "deployed"); err != nil {
		t.Fatalf("UpdateRegisteredModelDescription() error = %v", err)
	}
	if gotMethod != http.MethodPatch || gotContentType != "application/json" {
		t.Fatalf("unexpected method/content-type: %s / %s", gotMethod, gotContentType)
	}
	if gotUser != "alice" || gotPass != "s3cr3t" {
		t.Fatalf("unexpected basic auth: %s / %s", gotUser, gotPass)
	}
}

func TestClientRejectsHTTPRedirects(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	c, err := NewClient(ClientOptions{BaseURL: srv.URL, MaxRetries: 2, RetryBaseDelay: 5 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.ListModelVersions(context.Background())
	if !IsNonRetryable(err) {
		t.Fatalf("expected non-retryable redirect error, got %v", err)
	}
	var statusErr *APIStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusFound {
		t.Fatalf("expected APIStatusError 302, got %v", err)
	}
}
