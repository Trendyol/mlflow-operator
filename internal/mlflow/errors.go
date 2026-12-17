package mlflow

import (
	"errors"
	"fmt"
	"net/http"
)

// NonRetryableError wraps a permanent configuration, validation, or HTTP 4xx error
// that will not succeed on blind retries without a spec or external state change.
type NonRetryableError struct {
	Reason string
	Err    error
}

func (e *NonRetryableError) Error() string {
	if e.Reason == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s: %v", e.Reason, e.Err)
}

func (e *NonRetryableError) Unwrap() error {
	return e.Err
}

// NewNonRetryableError constructs a NonRetryableError with a machine-readable reason.
func NewNonRetryableError(reason string, err error) error {
	return &NonRetryableError{
		Reason: reason,
		Err:    err,
	}
}

// IsNonRetryable reports whether err (or any wrapped error) is permanent and should not be retried.
func IsNonRetryable(err error) bool {
	var nonRetryable *NonRetryableError
	if errors.As(err, &nonRetryable) {
		return true
	}

	var statusErr *APIStatusError
	if errors.As(err, &statusErr) {
		return statusErr.IsPermanent()
	}

	return false
}

// NonRetryableReason returns the reason attached to a NonRetryableError or a default reason.
func NonRetryableReason(err error) string {
	var nonRetryable *NonRetryableError
	if errors.As(err, &nonRetryable) && nonRetryable.Reason != "" {
		return nonRetryable.Reason
	}

	var statusErr *APIStatusError
	if errors.As(err, &statusErr) {
		return fmt.Sprintf("HTTPStatus%d", statusErr.StatusCode)
	}

	return "InvalidConfiguration"
}

// APIStatusError represents a non-2xx HTTP response returned by the MLflow REST API.
type APIStatusError struct {
	Method     string
	Path       string
	Body       string
	StatusCode int
}

func (e *APIStatusError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("mlflow API %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
	}
	return fmt.Sprintf("mlflow API %s %s returned HTTP %d", e.Method, e.Path, e.StatusCode)
}

// IsRetryable reports whether the HTTP status code represents a transient failure.
func (e *APIStatusError) IsRetryable() bool {
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode >= http.StatusInternalServerError
}

// IsPermanent reports whether the HTTP status code represents a non-retryable redirect or client error.
func (e *APIStatusError) IsPermanent() bool {
	return e.StatusCode >= http.StatusMultipleChoices && e.StatusCode < http.StatusInternalServerError && !e.IsRetryable()
}
