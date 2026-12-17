package mlflow

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultCallTimeout       = 15 * time.Second
	defaultMaxResponseBytes  = 4 << 20 // 4 MiB
	defaultMaxErrorBodyBytes = 4 << 10 // 4 KiB
	defaultMaxDrainBytes     = 64 << 10
	defaultMaxRetries        = 3
	defaultBaseRetryDelay    = 200 * time.Millisecond
	defaultMaxRetryDelay     = 5 * time.Second
	defaultMaxPages          = 100
)

// AuthCredentials supplies optional HTTP authentication for MLflow API calls.
type AuthCredentials struct {
	Username    string
	Password    string
	BearerToken string
}

// ClientOptions configures a hardened MLflow REST API client.
type ClientOptions struct {
	BaseURL          string
	Auth             *AuthCredentials
	CAPEM            []byte
	Timeout          time.Duration
	MaxResponseBytes int64
	MaxRetries       int
	RetryBaseDelay   time.Duration
	MaxPages         int
	Transport        *http.Transport
}

// Client is a hardened HTTP client for the MLflow 2.0 Tracking & Model Registry REST API.
type Client struct {
	httpClient       *http.Client
	baseURL          string
	auth             *AuthCredentials
	callTimeout      time.Duration
	maxResponseBytes int64
	maxRetries       int
	retryBaseDelay   time.Duration
	maxPages         int
}

// RegisteredModelsResponse models GET /api/2.0/mlflow/registered-models/search.
type RegisteredModelsResponse struct {
	NextPageToken    *string           `json:"next_page_token,omitempty"`
	RegisteredModels []RegisteredModel `json:"registered_models,omitempty"`
}

// RegisteredModel models a single MLflow registered model entry (MLflow 2.x/3.x REST API).
type RegisteredModel struct {
	Name                 string               `json:"name"`
	CreationTimestamp    int64                `json:"creation_timestamp,omitempty"`
	LastUpdatedTimestamp int64                `json:"last_updated_timestamp,omitempty"`
	UserID               string               `json:"user_id,omitempty"`
	Description          string               `json:"description,omitempty"`
	LatestVersions       []ModelVersionDetail `json:"latest_versions,omitempty"`
	Tags                 []ModelVersionTag    `json:"tags,omitempty"`
	Aliases              []ModelAlias         `json:"aliases,omitempty"`
	DeploymentJobID      string               `json:"deployment_job_id,omitempty"`
	DeploymentJobState   string               `json:"deployment_job_state,omitempty"`
}

// ModelAlias models an alias mapping on a registered model.
type ModelAlias struct {
	Alias   string `json:"alias"`
	Version string `json:"version"`
}

// ModelVersionsResponse models GET /api/2.0/mlflow/model-versions/search.
type ModelVersionsResponse struct {
	NextPageToken *string              `json:"next_page_token,omitempty"`
	ModelVersions []ModelVersionDetail `json:"model_versions,omitempty"`
}

// ModelVersionDetailResponse models GET /api/2.0/mlflow/model-versions/get.
type ModelVersionDetailResponse struct {
	ModelVersion ModelVersionDetail `json:"model_version"`
}

// ModelVersionDetail models an MLflow model version object (MLflow 2.x/3.x REST API).
type ModelVersionDetail struct {
	Name                 string               `json:"name"`
	Version              string               `json:"version"`
	CreationTimestamp    int64                `json:"creation_timestamp,omitempty"`
	LastUpdatedTimestamp int64                `json:"last_updated_timestamp,omitempty"`
	UserID               string               `json:"user_id,omitempty"`
	CurrentStage         string               `json:"current_stage,omitempty"`
	Description          string               `json:"description,omitempty"`
	Source               string               `json:"source,omitempty"`
	RunID                string               `json:"run_id,omitempty"`
	Status               string               `json:"status,omitempty"`
	StatusMessage        string               `json:"status_message,omitempty"`
	Tags                 []ModelVersionTag    `json:"tags,omitempty"`
	RunLink              string               `json:"run_link,omitempty"`
	Aliases              []string             `json:"aliases,omitempty"`
	ModelID              string               `json:"model_id,omitempty"`
	StorageLocation      string               `json:"storage_location,omitempty"`
	DeploymentJobState   *DeploymentJobState  `json:"deployment_job_state,omitempty"`
	ModelParams          []ModelVersionTag    `json:"model_params,omitempty"`
	ModelMetrics         []ModelVersionMetric `json:"model_metrics,omitempty"`
}

// DeploymentJobState models optional MLflow deployment job metadata on model versions.
type DeploymentJobState struct {
	JobID                 string `json:"job_id,omitempty"`
	RunID                 string `json:"run_id,omitempty"`
	JobState              string `json:"job_state,omitempty"`
	RunState              string `json:"run_state,omitempty"`
	CurrentTaskName       string `json:"current_task_name,omitempty"`
	JobDeploymentState    string `json:"job_deployment_state,omitempty"`
	DeploymentJobConState string `json:"deployment_job_connection_state,omitempty"`
}

// ModelVersionMetric models optional metric entries returned on MLflow 3.x model versions.
type ModelVersionMetric struct {
	Key       string  `json:"key,omitempty"`
	Value     float64 `json:"value,omitempty"`
	Timestamp int64   `json:"timestamp,omitempty"`
	Step      int64   `json:"step,omitempty"`
}

// ModelVersionTag models a key/value tag on an MLflow model or model version.
type ModelVersionTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// UpdateDescriptionResponse models PATCH /api/2.0/mlflow/registered-models/update.
type UpdateDescriptionResponse struct {
	RegisteredModel RegisteredModel `json:"registered_model"`
}

// NewPooledTransport constructs a hardened, connection-pooled HTTP transport.
func NewPooledTransport(caPEM []byte) (*http.Transport, error) {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if len(caPEM) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, NewNonRetryableError("InvalidTLSCertificate", errors.New("failed to parse CA certificate PEM"))
		}
		tlsConfig.RootCAs = pool
	}

	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsConfig,
	}, nil
}

// NewClient constructs a hardened MLflow REST API client.
func NewClient(opts ClientOptions) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		return nil, NewNonRetryableError("InvalidBaseURL", errors.New("mlflow base URL must not be empty"))
	}

	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, NewNonRetryableError("InvalidBaseURL", fmt.Errorf("invalid mlflow base URL %q", base))
	}

	transport := opts.Transport
	if transport == nil {
		transport, err = NewPooledTransport(opts.CAPEM)
		if err != nil {
			return nil, err
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}

	maxResp := opts.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = defaultMaxResponseBytes
	}

	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultMaxRetries
	}

	retryDelay := opts.RetryBaseDelay
	if retryDelay <= 0 {
		retryDelay = defaultBaseRetryDelay
	}

	maxPages := opts.MaxPages
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}

	return &Client{
		httpClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseURL:          base,
		auth:             opts.Auth,
		callTimeout:      timeout,
		maxResponseBytes: maxResp,
		maxRetries:       maxRetries,
		retryBaseDelay:   retryDelay,
		maxPages:         maxPages,
	}, nil
}

// CloseIdleConnections releases idle connections held by the underlying HTTP transport.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

// ListModelVersions queries MLflow for registered models and their versions with tag details.
// When allowedNames is non-empty, only matching registered models are queried to avoid N+1 API calls.
func (c *Client) ListModelVersions(ctx context.Context, allowedNames ...string) ([]Model, error) {
	registeredModels, err := c.listRegisteredModels(ctx)
	if err != nil {
		return nil, err
	}

	nameFilter := makeStringSet(allowedNames)
	var result []Model
	for _, rm := range registeredModels {
		if len(nameFilter) > 0 {
			if _, ok := nameFilter[rm.Name]; !ok {
				continue
			}
		}

		versions, err := c.listModelVersionsForModel(ctx, rm.Name)
		if err != nil {
			return nil, err
		}

		for _, v := range versions {
			detail, err := c.GetModelVersionDetail(ctx, rm.Name, v.Version)
			if err != nil {
				// Skip versions deleted concurrently between search and get.
				var statusErr *APIStatusError
				if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
					continue
				}
				return nil, err
			}
			result = append(result, Model{
				Name:    detail.ModelVersion.Name,
				Version: detail.ModelVersion.Version,
				Stage:   detail.ModelVersion.CurrentStage,
				Source:  detail.ModelVersion.Source,
				RunID:   detail.ModelVersion.RunID,
				Tags:    detail.ModelVersion.Tags,
			})
		}
	}

	return result, nil
}

// GetModelVersionDetail fetches metadata and tags for a specific registered model version.
func (c *Client) GetModelVersionDetail(ctx context.Context, name, version string) (*ModelVersionDetailResponse, error) {
	query := url.Values{}
	query.Set("name", name)
	query.Set("version", version)

	var resp ModelVersionDetailResponse
	if err := c.doJSON(ctx, http.MethodGet, "/model-versions/get", query, nil, &resp); err != nil {
		return nil, err
	}
	if resp.ModelVersion.Name == "" {
		resp.ModelVersion.Name = name
	}
	if resp.ModelVersion.Version == "" {
		resp.ModelVersion.Version = version
	}
	return &resp, nil
}

// UpdateRegisteredModelDescription updates the description on an MLflow registered model.
func (c *Client) UpdateRegisteredModelDescription(ctx context.Context, name, description string) error {
	payload := map[string]string{
		"name":        name,
		"description": description,
	}

	var resp UpdateDescriptionResponse
	return c.doJSON(ctx, http.MethodPatch, "/registered-models/update", nil, payload, &resp)
}

func (c *Client) listRegisteredModels(ctx context.Context) ([]RegisteredModel, error) {
	var (
		models        []RegisteredModel
		nextPageToken string
	)

	for page := range c.maxPages {
		query := url.Values{}
		if nextPageToken != "" {
			query.Set("page_token", nextPageToken)
		}

		var resp RegisteredModelsResponse
		if err := c.doJSON(ctx, http.MethodGet, "/registered-models/search", query, nil, &resp); err != nil {
			return nil, err
		}

		models = append(models, resp.RegisteredModels...)

		if resp.NextPageToken == nil || *resp.NextPageToken == "" {
			return models, nil
		}
		if *resp.NextPageToken == nextPageToken {
			return nil, NewNonRetryableError("PaginationLoop", fmt.Errorf("mlflow server repeated page_token %q", nextPageToken))
		}
		nextPageToken = *resp.NextPageToken

		if page == c.maxPages-1 {
			return nil, NewNonRetryableError(
				"PaginationLimitExceeded",
				fmt.Errorf("exceeded max pages (%d) listing registered models", c.maxPages),
			)
		}
	}

	return models, nil
}

func (c *Client) listModelVersionsForModel(ctx context.Context, modelName string) ([]ModelVersionDetail, error) {
	var (
		versions      []ModelVersionDetail
		nextPageToken string
	)

	// MLflow's sqlparse filter tokenizer rejects backslash-escaped single quotes.
	// Use server-side filter when safe; otherwise list unfiltered and filter strictly client-side.
	useServerFilter := !strings.ContainsAny(modelName, `'\`)
	var filter string
	if useServerFilter {
		filter = fmt.Sprintf("name='%s'", modelName)
	}

	for page := range c.maxPages {
		query := url.Values{}
		if useServerFilter {
			query.Set("filter", filter)
		}
		if nextPageToken != "" {
			query.Set("page_token", nextPageToken)
		}

		var resp ModelVersionsResponse
		if err := c.doJSON(ctx, http.MethodGet, "/model-versions/search", query, nil, &resp); err != nil {
			return nil, err
		}

		for _, mv := range resp.ModelVersions {
			if mv.Name == "" || mv.Name == modelName {
				versions = append(versions, mv)
			}
		}

		if resp.NextPageToken == nil || *resp.NextPageToken == "" {
			return versions, nil
		}
		if *resp.NextPageToken == nextPageToken {
			return nil, NewNonRetryableError("PaginationLoop", fmt.Errorf("mlflow server repeated page_token %q", nextPageToken))
		}
		nextPageToken = *resp.NextPageToken

		if page == c.maxPages-1 {
			return nil, NewNonRetryableError(
				"PaginationLimitExceeded",
				fmt.Errorf("exceeded max pages (%d) listing model versions", c.maxPages),
			)
		}
	}

	return versions, nil
}

func (c *Client) doJSON(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	reqBody any,
	out any,
) error {
	var encodedBody []byte
	if reqBody != nil {
		var err error
		encodedBody, err = json.Marshal(reqBody)
		if err != nil {
			return NewNonRetryableError("MarshalError", fmt.Errorf("marshal request body: %w", err))
		}
	}

	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			shift := min(attempt-1, 10)
			delay := min(c.retryBaseDelay<<shift, defaultMaxRetryDelay)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}

		err := c.doSingleJSON(ctx, method, path, fullURL, encodedBody, out)
		if err == nil {
			return nil
		}
		lastErr = err

		if errors.Is(err, context.Canceled) || IsNonRetryable(err) {
			return err
		}

		var statusErr *APIStatusError
		if errors.As(err, &statusErr) && !statusErr.IsRetryable() {
			return err
		}
	}

	return lastErr
}

func (c *Client) doSingleJSON(
	ctx context.Context,
	method string,
	path string,
	fullURL string,
	encodedBody []byte,
	out any,
) error {
	callCtx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()

	var bodyReader io.Reader
	if len(encodedBody) > 0 {
		bodyReader = bytes.NewReader(encodedBody)
	}

	req, err := http.NewRequestWithContext(callCtx, method, fullURL, bodyReader)
	if err != nil {
		return NewNonRetryableError("RequestBuildError", err)
	}

	req.Header.Set("Accept", "application/json")
	if len(encodedBody) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.auth != nil {
		switch {
		case c.auth.BearerToken != "":
			req.Header.Set("Authorization", "Bearer "+c.auth.BearerToken)
		case c.auth.Username != "" || c.auth.Password != "":
			req.SetBasicAuth(c.auth.Username, c.auth.Password)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultMaxDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, defaultMaxErrorBodyBytes))
		return &APIStatusError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       path,
			Body:       strings.TrimSpace(string(errSnippet)),
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read mlflow API response body: %w", err)
	}
	if int64(len(raw)) > c.maxResponseBytes {
		return NewNonRetryableError(
			"ResponseTooLarge",
			fmt.Errorf("mlflow API %s %s response exceeded %d bytes", method, path, c.maxResponseBytes),
		)
	}

	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return NewNonRetryableError("DecodeError", fmt.Errorf("strict JSON decode for %s %s: %w", method, path, err))
	}

	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return NewNonRetryableError("DecodeError", fmt.Errorf("unexpected trailing JSON data for %s %s", method, path))
	}

	return nil
}
