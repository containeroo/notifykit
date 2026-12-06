package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/containeroo/notifykit/notify"
	"github.com/containeroo/notifykit/response"
	"github.com/containeroo/notifykit/templates"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testNotification is a small notify.Notification implementation for tests.
type testNotification struct{}

// ID returns a static notification id.
func (testNotification) ID() string { return "notification-1" }

// Data returns webhook render data.
func (testNotification) Data(receiver string, customData map[string]any, title string) any {
	return map[string]any{
		"Receiver":   receiver,
		"Title":      title,
		"CustomData": customData,
	}
}

// errReader always fails reads.
type errReader struct{}

// Read returns the configured read error.
func (errReader) Read(p []byte) (int, error) { return 0, errors.New("read failed") }

// roundTripFunc adapts a function to http.RoundTripper for delivery classification tests.
type roundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip executes the configured function.
func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// TestNew tests expected behavior.
func TestNew(t *testing.T) {
	t.Parallel()

	t.Run("applies defaults", func(t *testing.T) {
		t.Parallel()

		target := New()
		require.NotNil(t, target)
		assert.Equal(t, http.MethodPost, target.Method)
		assert.NotNil(t, target.Client)
		assert.NotNil(t, target.Logger)
		assert.Equal(t, LogResponseSummary, target.LogResponse)
		assert.Equal(t, 4096, target.ResponseBodyLimit)
	})

	t.Run("preserves custom dependencies", func(t *testing.T) {
		t.Parallel()

		client := &http.Client{Timeout: time.Second}
		logger := slog.New(slog.DiscardHandler)

		target := New(WithClient(client), WithLogger(logger))

		assert.True(t, target.Client == client)
		assert.True(t, target.Logger == logger)
	})
}

// TestTargetType tests expected behavior.
func TestTargetType(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "webhook", (&Target{}).Type())
}

// TestTargetSend tests expected behavior.
func TestTargetSend(t *testing.T) {
	t.Parallel()

	t.Run("returns send result error", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.URL = "://bad-url"
		_, err := target.Send(context.Background(), payload())
		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
	})

	t.Run("returns header validation error", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Headers = map[string]string{"": "value"}

		_, err := target.Send(context.Background(), payload())
		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Contains(t, err.Error(), "webhook header name must not be empty")
	})

	t.Run("sends successfully", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		_, err := target.Send(context.Background(), payload())
		require.NoError(t, err)
	})
}

// TestTargetSendResult tests expected behavior.
func TestTargetSendResult(t *testing.T) {
	t.Parallel()

	t.Run("nil target errors", func(t *testing.T) {
		t.Parallel()

		var target *Target
		result, err := target.SendResult(context.Background(), payload())
		require.Error(t, err)
		assert.Empty(t, result)
	})

	t.Run("nil context errors", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		result, err := target.SendResult(nil, payload())

		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("returns render error", func(t *testing.T) {
		t.Parallel()

		target := &Target{}
		result, err := target.SendResult(context.Background(), payload())
		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result)
	})

	t.Run("returns header validation error", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Headers = map[string]string{"X-Test": "ok\nInjected: yes"}

		result, err := target.SendResult(context.Background(), payload())

		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Empty(t, result.Status)
		assert.Equal(t, 0, result.StatusCode)
		assert.Empty(t, result.Response)
		assert.Contains(t, err.Error(), "value must not contain newline characters")
	})

	t.Run("classifies request failure as transport", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection failed")
		})}

		result, err := target.SendResult(context.Background(), payload())

		require.Error(t, err)
		assert.True(t, notify.IsTransport(err))
		assert.False(t, notify.IsPermanent(err))
		assert.True(t, notify.DefaultRetryPolicy(result, err))
	})

	t.Run("classifies response read failure as transport", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(errReader{}),
			}, nil
		})}

		result, err := target.SendResult(context.Background(), payload())

		require.Error(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.True(t, notify.IsTransport(err))
		assert.False(t, notify.IsPermanent(err))
		assert.True(t, notify.DefaultRetryPolicy(result, err))
	})

	t.Run("applies delivery defaults at public boundary", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			_, _ = w.Write([]byte("ok"))
		}))
		defer server.Close()

		target := &Target{
			URL:       server.URL,
			Template:  bodyTemplate(t, `{"text":{{ .Title | json }}}`),
			TitleTmpl: titleTemplate(t),
		}

		result, err := target.SendResult(context.Background(), payload())

		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.Nil(t, target.Client)
		assert.Nil(t, target.Logger)
		assert.Empty(t, target.Method)
	})

	t.Run("returns response details on success", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("response-body"))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		target.ResponseBodyLimit = 8
		result, err := target.SendResult(context.Background(), payload())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.Equal(t, "response", result.Response)
	})

	t.Run("returns response details on http error without leaking them through error", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "secret-response-token", http.StatusBadGateway)
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL + "?token=secret-url-token"
		result, err := target.SendResult(context.Background(), payload())
		require.Error(t, err)
		assert.Equal(t, http.StatusBadGateway, result.StatusCode)
		assert.False(t, notify.IsPermanent(err))
		assert.False(t, notify.IsTransport(err))
		assert.True(t, notify.DefaultRetryPolicy(result, err))
		assert.Contains(t, result.Response, "secret-response-token")
		assert.NotContains(t, err.Error(), "secret-response-token")
		assert.NotContains(t, err.Error(), "secret-url-token")
	})

	t.Run("returns retry after from response", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "slow down", http.StatusTooManyRequests)
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		result, err := target.SendResult(context.Background(), payload())

		require.Error(t, err)
		assert.Equal(t, http.StatusTooManyRequests, result.StatusCode)
		assert.Equal(t, 5*time.Second, result.RetryAfter)
	})
}

// TestTargetValidate tests expected behavior.
func TestTargetValidate(t *testing.T) {
	t.Parallel()

	t.Run("returns nil for renderable target", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		err := target.Validate(payload())
		require.NoError(t, err)
	})

	t.Run("returns render error", func(t *testing.T) {
		t.Parallel()

		target := &Target{}
		err := target.Validate(payload())
		require.Error(t, err)
	})

	t.Run("returns header validation error", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Headers = map[string]string{" X-Test": "value"}

		err := target.Validate(payload())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not have leading or trailing whitespace")
	})

	t.Run("returns endpoint validation error", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.URL = "ftp://example.test/hook"

		err := target.Validate(payload())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https")
	})
}

// TestTargetRender tests expected behavior.
func TestTargetRender(t *testing.T) {
	t.Parallel()

	t.Run("nil target errors", func(t *testing.T) {
		t.Parallel()

		var target *Target
		body, err := target.Render(payload())
		require.Error(t, err)
		assert.Nil(t, body)
	})

	t.Run("requires body template", func(t *testing.T) {
		t.Parallel()

		target := &Target{TitleTmpl: titleTemplate(t)}
		body, err := target.Render(payload())
		require.Error(t, err)
		assert.Nil(t, body)
	})

	t.Run("requires title template", func(t *testing.T) {
		t.Parallel()

		target := &Target{Template: bodyTemplate(t, `{"text":"ok"}`)}
		body, err := target.Render(payload())
		require.Error(t, err)
		assert.Nil(t, body)
	})

	t.Run("renders title into body", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		body, err := target.Render(payload())
		require.NoError(t, err)
		assert.JSONEq(t, `{"text":"title ops"}`, string(body))
	})

	t.Run("validates json when enabled", func(t *testing.T) {
		t.Parallel()

		target := validTarget(t)
		target.Template = bodyTemplate(t, `not-json`)
		body, err := target.Render(payload())
		require.Error(t, err)
		assert.Nil(t, body)
	})
}

// TestTargetPost tests expected behavior with prepared target dependencies.
func TestTargetPost(t *testing.T) {
	t.Parallel()

	t.Run("posts body and headers", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "token", r.Header.Get("X-Token"))
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"ok":true}`, string(data))
			_, _ = w.Write([]byte("ok"))
		}))
		defer server.Close()

		target := New(WithURL(server.URL), WithHeader("X-Token", "token"))
		status, code, body, _, err := target.post(context.Background(), []byte(`{"ok":true}`))
		require.NoError(t, err)
		assert.Equal(t, "200 OK", status)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "ok", body)
	})

	t.Run("allows overriding content type", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "application/cloudevents+json", r.Header.Get("Content-Type"))
			_, _ = w.Write([]byte("ok"))
		}))
		defer server.Close()

		target := New(
			WithURL(server.URL),
			WithHeader("Content-Type", "application/cloudevents+json"),
		)
		_, _, _, _, err := target.post(context.Background(), []byte(`{"ok":true}`))
		require.NoError(t, err)
	})
}

// TestParseRetryAfter tests expected behavior.
func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.September, 11, 8, 30, 0, 0, time.UTC)

	t.Run("parses delay seconds", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, 30*time.Second, parseRetryAfter("30", now))
	})

	t.Run("parses http date", func(t *testing.T) {
		t.Parallel()

		retryAt := now.Add(45 * time.Second).Format(http.TimeFormat)
		assert.Equal(t, 45*time.Second, parseRetryAfter(retryAt, now))
	})

	t.Run("ignores past http date", func(t *testing.T) {
		t.Parallel()

		retryAt := now.Add(-time.Minute).Format(http.TimeFormat)
		assert.Equal(t, time.Duration(0), parseRetryAfter(retryAt, now))
	})

	t.Run("ignores invalid value", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, time.Duration(0), parseRetryAfter("later", now))
	})

	t.Run("ignores negative delay", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, time.Duration(0), parseRetryAfter("-1", now))
	})
}

// TestValidateHeaders tests expected behavior.
func TestValidateHeaders(t *testing.T) {
	t.Parallel()

	t.Run("accepts empty headers", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(nil)
		require.NoError(t, err)
	})

	t.Run("accepts custom headers", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{
			"X-Trace-ID": "",
			"X-Service":  "notifykit",
		})
		require.NoError(t, err)
	})

	t.Run("accepts content type override", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{
			"Content-Type": "application/cloudevents+json",
		})
		require.NoError(t, err)
	})

	t.Run("rejects empty custom header name", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"": "value"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "webhook header name must not be empty")
	})

	t.Run("rejects custom header name with leading whitespace", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{" X-Test": "value"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not have leading or trailing whitespace")
	})

	t.Run("rejects custom header name with trailing whitespace", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test ": "value"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not have leading or trailing whitespace")
	})

	t.Run("rejects custom header name with colon", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test:Bad": "value"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "contains invalid character")
	})

	t.Run("rejects custom header name with non-ascii character", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Ä": "value"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "contains invalid character")
	})

	t.Run("rejects custom header value with carriage return", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test": "ok\rInjected: yes"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "value must not contain newline characters")
	})

	t.Run("accepts horizontal tab in a header value", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test": "one\ttwo"})
		require.NoError(t, err)
	})

	t.Run("rejects custom header value with NUL", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test": "secret\x00"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "value contains invalid control character")
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("rejects custom header value with DEL", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test": "secret\x7f"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "value contains invalid control character")
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("rejects custom header value with line feed", func(t *testing.T) {
		t.Parallel()

		err := validateHeaders(map[string]string{"X-Test": "ok\nInjected: yes"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "value must not contain newline characters")
	})
}

// TestTargetLogSuccessfulResponse tests expected behavior.
func TestTargetLogSuccessfulResponse(t *testing.T) {
	t.Parallel()

	resp := &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Header: http.Header{"X-Test": []string{"yes"}}}
	target := &Target{Logger: slog.New(slog.DiscardHandler)}
	target.logSuccessfulResponse(resp, "body", false, time.Millisecond)
	target.LogResponse = LogResponseNone
	target.logSuccessfulResponse(resp, "body", false, time.Millisecond)
	target.LogResponse = LogResponseFull
	target.logSuccessfulResponse(resp, "body", false, time.Millisecond)
}

// TestTargetResponseLogFields tests expected behavior.
func TestTargetResponseLogFields(t *testing.T) {
	t.Parallel()

	resp := &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Header: http.Header{"X-Test": []string{"yes"}}}
	target := &Target{Name: "ops"}

	summary := target.responseLogFields(resp, "body", true, time.Millisecond, LogResponseSummary)
	assert.NotContains(t, summary, "responseBody")

	body := target.responseLogFields(resp, "body", true, time.Millisecond, LogResponseBody)
	assert.Contains(t, body, "responseBody")

	full := target.responseLogFields(resp, "body", true, time.Millisecond, LogResponseFull)
	assert.Contains(t, full, "responseHeaders")
}

// TestTargetLogFailedResponse tests expected behavior.
func TestTargetLogFailedResponse(t *testing.T) {
	t.Parallel()

	resp := &http.Response{Status: "502 Bad Gateway", StatusCode: http.StatusBadGateway, Header: http.Header{"X-Token": []string{"secret-header-token"}}}
	err := responseError("webhook", resp.Status)

	t.Run("uses summary fields by default", func(t *testing.T) {
		t.Parallel()

		var logs bytes.Buffer
		target := &Target{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
		target.logFailedResponse(resp, "secret-response-token", false, time.Millisecond, err)

		assert.Contains(t, logs.String(), "webhook delivery failed")
		assert.NotContains(t, logs.String(), "secret-response-token")
		assert.NotContains(t, logs.String(), "secret-header-token")
	})

	t.Run("logs body only when explicitly configured", func(t *testing.T) {
		t.Parallel()

		var logs bytes.Buffer
		target := &Target{Logger: slog.New(slog.NewTextHandler(&logs, nil)), LogResponse: LogResponseBody}
		target.logFailedResponse(resp, "secret-response-token", false, time.Millisecond, err)

		assert.Contains(t, logs.String(), "secret-response-token")
		assert.NotContains(t, logs.String(), "secret-header-token")
	})
}

// TestTargetLabel tests expected behavior.
func TestTargetLabel(t *testing.T) {
	t.Parallel()

	t.Run("uses name", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "ops", (&Target{Name: "ops", URL: "http://example.com"}).label())
	})

	t.Run("uses secret-safe fallback", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "webhook", (&Target{URL: "http://example.com/secret"}).label())
	})
}

// TestNewClient tests expected behavior.
func TestNewClient(t *testing.T) {
	t.Parallel()

	client := NewClient(0, WithSkipTLSVerify(), WithProxyFromEnvironment())
	require.NotNil(t, client)
	assert.Equal(t, 10*time.Second, client.Timeout)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.TLSClientConfig)
	assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
	assert.NotNil(t, transport.Proxy)
}

// TestReadResponseBody tests expected behavior.
func TestReadResponseBody(t *testing.T) {
	t.Parallel()

	t.Run("largest limit does not overflow", func(t *testing.T) {
		t.Parallel()

		text, truncated, err := readResponseBody(strings.NewReader("response"), math.MaxInt)
		require.NoError(t, err)
		assert.False(t, truncated)
		assert.Equal(t, "response", text)
	})

	t.Run("reads and trims response", func(t *testing.T) {
		t.Parallel()

		text, truncated, err := readResponseBody(strings.NewReader(" hello \n"), 10)
		require.NoError(t, err)
		assert.False(t, truncated)
		assert.Equal(t, "hello", text)
	})

	t.Run("truncates response", func(t *testing.T) {
		t.Parallel()

		text, truncated, err := readResponseBody(strings.NewReader("abcdef"), 3)
		require.NoError(t, err)
		assert.True(t, truncated)
		assert.Equal(t, "abc", text)
	})

	t.Run("returns read error", func(t *testing.T) {
		t.Parallel()

		text, truncated, err := readResponseBody(errReader{}, 3)
		require.Error(t, err)
		assert.False(t, truncated)
		assert.Empty(t, text)
	})
}

// TestResponseError tests expected behavior.
func TestResponseError(t *testing.T) {
	t.Parallel()

	err := responseError("ops", "500")
	assert.EqualError(t, err, `webhook "ops" delivery failed: 500`)
}

// TestTruncateBody tests expected behavior.
func TestTruncateBody(t *testing.T) {
	t.Parallel()

	t.Run("returns unchanged when limit disabled", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "abcdef", truncateBody("abcdef", 0))
	})

	t.Run("returns unchanged when below limit", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "abc", truncateBody("abc", 10))
	})

	t.Run("truncates above limit", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "abc...", truncateBody("abcdef", 3))
	})
}

// payload supports tests.
func payload() notify.Payload {
	return notify.Payload{Notification: testNotification{}, Receiver: "ops", CustomData: map[string]any{"team": "platform"}}
}

// validTarget supports tests.
func validTarget(t *testing.T) *Target {
	t.Helper()
	return New(
		WithURL("http://127.0.0.1/unused"),
		WithTemplate(bodyTemplate(t, `{"text":{{ .Title | json }}}`)),
		WithTitleTemplate(titleTemplate(t)),
		WithValidateJSON(),
	)
}

// titleTemplate supports tests.
func titleTemplate(t *testing.T) *templates.StringTemplate {
	t.Helper()
	tmpl, err := templates.ParseStringTemplate("title", `title {{ .Receiver }}`)
	require.NoError(t, err)
	return tmpl
}

// bodyTemplate supports tests.
func bodyTemplate(t *testing.T, value string) *templates.Template {
	t.Helper()
	tmpl, err := templates.ParseTemplate("body", value, templates.WithDefaultFuncs())
	require.NoError(t, err)
	return tmpl
}

// TestTargetResponseRule checks opt-in acceptance while retaining legacy behavior.
func TestTargetResponseRule(t *testing.T) {
	t.Parallel()

	t.Run("default keeps accepting 2xx without validating a JSON body", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		result, err := target.SendResult(t.Context(), payload())

		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
	})

	t.Run("opt in rejects Slack HTTP 200 with ok false", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found","token":"private"}`))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		WithResponseRule(response.Rule{JSON: &response.JSON{
			Pointer:      "/ok",
			Equals:       json.RawMessage(`true`),
			ErrorPointer: "/error",
		}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.Error(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.ErrorContains(t, err, "channel_not_found")
		assert.NotContains(t, err.Error(), "private")
		assert.False(t, notify.IsPermanent(err))
		assert.False(t, notify.IsTransport(err))
	})

	t.Run("opt in accepts Slack HTTP 200 with ok true", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"channel":"C123"}`))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		WithResponseRule(response.Rule{JSON: &response.JSON{
			Pointer: "/ok",
			Equals:  json.RawMessage(`true`),
		}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
	})

	t.Run("opt in accepts configured non 2xx status", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		WithResponseRule(response.Rule{StatusCodes: []int{http.StatusTeapot}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.NoError(t, err)
		assert.Equal(t, http.StatusTeapot, result.StatusCode)
	})

	t.Run("opt in rejects other 2xx when restricted", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		WithResponseRule(response.Rule{StatusCodes: []int{http.StatusCreated}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.Error(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.ErrorContains(t, err, "unexpected HTTP status")
	})

	t.Run("opt in exact text match preserves whitespace", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok\n"))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		expected := "ok"
		WithResponseRule(response.Rule{Text: &response.Text{Equals: &expected}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.Error(t, err)
		assert.Equal(t, "ok", result.Response)
		assert.ErrorContains(t, err, "response did not match")
	})

	t.Run("invalid response rule rejects before making request", func(t *testing.T) {
		t.Parallel()

		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		WithResponseRule(response.Rule{StatusCodes: []int{999}})(target)

		err := target.Validate(payload())
		require.ErrorContains(t, err, "invalid HTTP status code")

		_, err = target.SendResult(t.Context(), payload())
		require.Error(t, err)
		assert.True(t, notify.IsPermanent(err))
		assert.Zero(t, requests)
	})

	t.Run("oversized response fails safely with a body rule", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"padding":"` + strings.Repeat("x", 256) + `"}`))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		target.ResponseBodyLimit = 32
		WithResponseRule(response.Rule{JSON: &response.JSON{
			Pointer: "/ok",
			Equals:  json.RawMessage(`true`),
		}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.Error(t, err)
		assert.ErrorContains(t, err, "32-byte validation limit")
		assert.LessOrEqual(t, len(result.Response), 32)
	})

	t.Run("status only rule accepts truncated 2xx body", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", 256)))
		}))
		defer server.Close()

		target := validTarget(t)
		target.URL = server.URL
		target.ResponseBodyLimit = 32
		WithResponseRule(response.Rule{StatusCodes: []int{http.StatusOK}})(target)

		result, err := target.SendResult(t.Context(), payload())

		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.StatusCode)
		assert.Len(t, result.Response, 32)
	})

	t.Run("rule option copies its input", func(t *testing.T) {
		t.Parallel()

		codes := []int{http.StatusCreated}
		rule := response.Rule{StatusCodes: codes}
		option := WithResponseRule(rule)
		codes[0] = http.StatusOK
		target := New(option)

		require.NotNil(t, target.ResponseRule)
		assert.Equal(t, []int{http.StatusCreated}, target.ResponseRule.StatusCodes)
	})

	t.Run("reusing the option creates independent rules", func(t *testing.T) {
		t.Parallel()

		option := WithResponseRule(response.Rule{
			StatusCodes: []int{http.StatusCreated},
			JSON: &response.JSON{
				Pointer: "/ok",
				Equals:  json.RawMessage(`true`),
			},
		})
		first := New(option)
		second := New(option)
		first.ResponseRule.StatusCodes[0] = http.StatusOK
		first.ResponseRule.JSON.Equals[0] = 'f'

		assert.Equal(t, []int{http.StatusCreated}, second.ResponseRule.StatusCodes)
		assert.Equal(t, json.RawMessage(`true`), second.ResponseRule.JSON.Equals)
	})

	t.Run("NewFromTarget copies the rule", func(t *testing.T) {
		t.Parallel()

		original := New(WithResponseRule(response.Rule{StatusCodes: []int{http.StatusCreated}}))
		copy := NewFromTarget(*original)
		original.ResponseRule.StatusCodes[0] = http.StatusOK

		require.NotNil(t, copy.ResponseRule)
		assert.Equal(t, []int{http.StatusCreated}, copy.ResponseRule.StatusCodes)
	})
}

// TestWithUserAgent verifies option precedence and the actual outgoing header.
func TestWithUserAgent(t *testing.T) {
	t.Parallel()
	t.Run("dedicated option wins after generic headers", func(t *testing.T) {
		t.Parallel()
		target := New(WithHeaders(map[string]string{"uSeR-aGeNt": "custom", "x-custom": "value"}), WithUserAgent("echo/1.2.3"))
		assert.Equal(t, map[string]string{"User-Agent": "echo/1.2.3", "X-Custom": "value"}, target.Headers)
	})
	t.Run("later generic option wins", func(t *testing.T) {
		t.Parallel()
		target := New(WithUserAgent("echo/1.2.3"), WithHeader("user-agent", "custom"))
		assert.Equal(t, map[string]string{"User-Agent": "custom"}, target.Headers)
	})
	t.Run("normalizes and copies existing target headers", func(t *testing.T) {
		t.Parallel()
		original := Target{Headers: map[string]string{"user-agent": "custom", "x-custom": "value"}}
		target := NewFromTarget(original, WithUserAgent("echo/1.2.3"))
		assert.Equal(t, map[string]string{"User-Agent": "echo/1.2.3", "X-Custom": "value"}, target.Headers)
		assert.Equal(t, map[string]string{"user-agent": "custom", "x-custom": "value"}, original.Headers)
	})
	t.Run("sends one authoritative header for raw and templated requests", func(t *testing.T) {
		t.Parallel()
		received := make(chan http.Header, 2)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		target := NewFromTarget(*validTarget(t), WithURL(server.URL), WithHeader("user-agent", "custom"), WithUserAgent("echo/1.2.3"))
		_, err := target.SendBody(t.Context(), []byte(`{"ok":true}`))
		require.NoError(t, err)
		_, err = target.Send(t.Context(), payload())
		require.NoError(t, err)
		require.Len(t, received, 2)
		assert.Equal(t, []string{"echo/1.2.3"}, (<-received).Values("User-Agent"))
		assert.Equal(t, []string{"echo/1.2.3"}, (<-received).Values("User-Agent"))
	})
	t.Run("rejects ambiguous directly assigned headers", func(t *testing.T) {
		t.Parallel()
		target := New(WithURL("https://example.org"))
		target.Headers = map[string]string{"User-Agent": "first", "user-agent": "second"}
		require.ErrorContains(t, target.ValidateBody(nil), "duplicate header")
	})
}
