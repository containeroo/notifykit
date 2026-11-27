package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containeroo/notifykit/notify"
	"github.com/containeroo/notifykit/response"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTargetSendBody(t *testing.T) {
	t.Parallel()

	t.Run("sends exact bytes without templates", func(t *testing.T) {
		t.Parallel()

		body := []byte(" \n{\"ok\":true}\n")
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			assert.Equal(t, "test-token", r.Header.Get("Authorization"))
			got, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, body, got)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("accepted"))
		}))
		t.Cleanup(server.Close)

		target := New(
			WithURL(server.URL),
			WithMethod(http.MethodPut),
			WithHeaders(map[string]string{
				"Content-Type":  "application/json",
				"Authorization": "test-token",
			}),
			WithValidateJSON(),
			WithRequestBodyLimit(len(body)),
		)

		result, err := target.SendBody(t.Context(), body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusCreated, result.StatusCode)
		assert.Equal(t, "accepted", result.Response)
		assert.EqualValues(t, 1, requests.Load())
	})

	t.Run("does not retry a rejected response", func(t *testing.T) {
		t.Parallel()

		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(server.Close)

		target := New(WithURL(server.URL))
		result, err := target.SendBody(t.Context(), []byte("message"))

		require.Error(t, err)
		assert.Equal(t, http.StatusTooManyRequests, result.StatusCode)
		assert.Equal(t, 5*time.Second, result.RetryAfter)
		assert.True(t, notify.DefaultRetryPolicy(result, err))
		assert.EqualValues(t, 1, requests.Load())
	})

	t.Run("rejects invalid JSON before sending", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"), WithValidateJSON(), WithClient(rejectUnexpectedRequest(t)))
		result, err := target.SendBody(t.Context(), []byte("not-json"))

		require.ErrorContains(t, err, "not valid JSON")
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("rejects oversized body before sending", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"), WithRequestBodyLimit(2), WithClient(rejectUnexpectedRequest(t)))
		result, err := target.SendBody(t.Context(), []byte("123"))

		require.ErrorContains(t, err, "2-byte request limit")
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("rejects invalid response rule before sending", func(t *testing.T) {
		t.Parallel()

		target := New(
			WithURL("https://example.test"),
			WithResponseRule(response.Rule{StatusCodes: []int{999}}),
			WithClient(rejectUnexpectedRequest(t)),
		)
		result, err := target.SendBody(t.Context(), []byte("message"))

		require.ErrorContains(t, err, "invalid HTTP status code")
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("rejects nil target", func(t *testing.T) {
		t.Parallel()

		var target *Target
		result, err := target.SendBody(t.Context(), nil)

		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("rejects nil context", func(t *testing.T) {
		t.Parallel()

		result, err := New().SendBody(nil, nil)

		require.ErrorContains(t, err, "context is nil")
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("preserves cancellation and hides the endpoint", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		target := New(
			WithURL("https://example.test/secret"),
			WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, r.Context().Err()
			})}),
		)

		_, err := target.SendBody(ctx, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), "secret")
		assert.True(t, notify.IsTransport(err))
	})

	t.Run("honors a client that disables redirects", func(t *testing.T) {
		t.Parallel()

		var redirected atomic.Int32
		destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirected.Add(1)
		}))
		t.Cleanup(destination.Close)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(server.Close)

		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		target := New(WithURL(server.URL), WithClient(client))
		result, err := target.SendBody(t.Context(), []byte("message"))

		require.Error(t, err)
		assert.Equal(t, http.StatusTemporaryRedirect, result.StatusCode)
		assert.Zero(t, redirected.Load())
	})

	t.Run("omits remote reason phrases from errors and logs", func(t *testing.T) {
		t.Parallel()

		var logs bytes.Buffer
		target := New(
			WithURL("https://example.test"),
			WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
			WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     "500 secret-reason",
					StatusCode: http.StatusInternalServerError,
					Header:     make(http.Header),
					Body:       http.NoBody,
				}, nil
			})}),
		)
		result, err := target.SendBody(t.Context(), nil)

		require.Error(t, err)
		assert.Equal(t, "500 Internal Server Error", result.Status)
		assert.NotContains(t, err.Error(), "secret-reason")
		assert.NotContains(t, logs.String(), "secret-reason")
	})
}

func TestTargetValidateBody(t *testing.T) {
	t.Parallel()

	t.Run("validates without templates or network", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"), WithValidateJSON(), WithClient(rejectUnexpectedRequest(t)))
		require.NoError(t, target.ValidateBody([]byte(`{"ok":true}`)))
	})

	t.Run("rejects invalid endpoint", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("ftp://example.test"))
		require.ErrorContains(t, target.ValidateBody(nil), "must use http or https")
	})

	t.Run("rejects invalid header", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"), WithHeader("X-Test", "value\r\nInjected: yes"))
		require.ErrorContains(t, target.ValidateBody(nil), "newline")
	})

	t.Run("rejects invalid JSON", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"), WithValidateJSON())
		require.ErrorContains(t, target.ValidateBody(nil), "not valid JSON")
	})

	t.Run("rejects nil target", func(t *testing.T) {
		t.Parallel()

		var target *Target
		require.Error(t, target.ValidateBody(nil))
	})
}

func TestRequestBodyLimit(t *testing.T) {
	t.Parallel()

	t.Run("also applies to rendered bodies", func(t *testing.T) {
		t.Parallel()

		target := NewFromTarget(*validTarget(t), WithRequestBodyLimit(1), WithClient(rejectUnexpectedRequest(t)))
		_, err := target.Render(payload())
		require.ErrorContains(t, err, "1-byte request limit")

		require.ErrorContains(t, target.Validate(payload()), "1-byte request limit")
		_, err = target.SendResult(t.Context(), payload())
		require.ErrorContains(t, err, "1-byte request limit")
		assert.True(t, notify.IsPermanent(err))
	})

	t.Run("is disabled by default", func(t *testing.T) {
		t.Parallel()

		target := New(WithURL("https://example.test"))
		require.NoError(t, target.ValidateBody(bytes.Repeat([]byte("x"), (64<<10)+1)))
	})
}

func TestDiscardResponseBody(t *testing.T) {
	t.Parallel()

	t.Run("does not read status only responses", func(t *testing.T) {
		t.Parallel()

		body := &trackedResponseBody{Reader: errReader{}}
		target := New(
			WithURL("https://example.test"),
			WithDiscardResponseBody(),
			WithResponseRule(response.Rule{StatusCodes: []int{http.StatusAccepted}}),
			WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusAccepted,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			})}),
		)
		result, err := target.SendBody(t.Context(), nil)

		require.NoError(t, err)
		assert.Empty(t, result.Response)
		assert.True(t, body.closed)
		assert.Zero(t, body.reads)
	})

	t.Run("still evaluates body matchers without capturing the body", func(t *testing.T) {
		t.Parallel()

		var logs bytes.Buffer
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"denied","private":"secret-value"}`))
		}))
		t.Cleanup(server.Close)

		target := New(
			WithURL(server.URL),
			WithDiscardResponseBody(),
			WithLogResponse(LogResponseFull),
			WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
			WithResponseRule(response.Rule{JSON: &response.JSON{
				Pointer:      "/ok",
				Equals:       json.RawMessage(`true`),
				ErrorPointer: "/error",
			}}),
		)
		result, err := target.SendBody(t.Context(), nil)

		require.ErrorContains(t, err, "denied")
		assert.Empty(t, result.Response)
		assert.NotContains(t, err.Error(), "secret-value")
		assert.NotContains(t, logs.String(), "secret-value")
		assert.NotContains(t, logs.String(), "responseBody=")
	})

	t.Run("rejects truncated responses when matching", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok" + strings.Repeat("x", 16)))
		}))
		t.Cleanup(server.Close)

		expected := "ok"
		target := New(
			WithURL(server.URL),
			WithDiscardResponseBody(),
			WithResponseBodyLimit(2),
			WithResponseRule(response.Rule{Text: &response.Text{Equals: &expected}}),
		)
		result, err := target.SendBody(t.Context(), nil)

		require.ErrorContains(t, err, "2-byte validation limit")
		assert.Empty(t, result.Response)
	})
}

// rejectUnexpectedRequest fails the test if validation reaches the transport.
func rejectUnexpectedRequest(t *testing.T) *http.Client {
	t.Helper()

	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected HTTP request")
		return nil, errors.New("unexpected HTTP request")
	})}
}

// trackedResponseBody records response reads and closure.
type trackedResponseBody struct {
	// Reader supplies the response data.
	io.Reader
	// reads counts calls to Read.
	reads int
	// closed reports whether Close was called.
	closed bool
}

// Read records the call and reads from the underlying reader.
func (b *trackedResponseBody) Read(p []byte) (int, error) {
	b.reads++
	return b.Reader.Read(p)
}

// Close records closure of the response body.
func (b *trackedResponseBody) Close() error {
	b.closed = true
	return nil
}
