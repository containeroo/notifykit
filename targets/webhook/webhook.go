package webhook

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/containeroo/notifykit/internal/header"
	"github.com/containeroo/notifykit/notify"
	"github.com/containeroo/notifykit/response"
	"github.com/containeroo/notifykit/templates"
	"golang.org/x/net/http/httpguts"
)

// LogResponse controls how much webhook response information is logged.
type LogResponse string

const (
	// LogResponseSummary logs only status, status code, duration, and truncation state.
	LogResponseSummary LogResponse = "summary"

	// LogResponseBody logs status fields and response body, but not response headers.
	LogResponseBody LogResponse = "body"

	// LogResponseFull logs status fields, response body, and response headers.
	LogResponseFull LogResponse = "full"

	// LogResponseNone suppresses successful webhook response logs.
	//
	// Error responses are still logged with summary fields, but without response
	// bodies or headers.
	LogResponseNone LogResponse = "none"
)

// Option configures a webhook target.
type Option func(*Target)

// ClientOption configures the HTTP client created by NewClient.
type ClientOption func(*clientOptions)

type clientOptions struct {
	proxyFromEnvironment bool
	skipTLSVerify        bool
}

// Target delivers templated notifications or pre-rendered bodies to a webhook endpoint.
// Keep configuration immutable during concurrent delivery.
type Target struct {
	// Name is an optional human-readable target name used in logs.
	//
	// When Name is empty, logs and delivery errors use a generic target label.
	//
	// The raw URL is intentionally not used as a fallback because webhook URLs
	// commonly contain secrets.
	Name string

	// URL is the webhook endpoint URL.
	URL string

	// Method is the HTTP method used for webhook requests.
	//
	// New defaults Method to POST when unset.
	Method string

	// Headers contains additional HTTP request headers.
	//
	// Headers are set after the default Content-Type header, so callers may
	// override Content-Type when needed.
	Headers map[string]string

	// Template renders the HTTP request body.
	Template *templates.Template

	// TitleTmpl renders the notification title.
	//
	// The rendered title is passed back into the body template data so body
	// templates can use it as .Title.
	TitleTmpl *templates.StringTemplate

	// Client sends HTTP webhook requests.
	//
	// New defaults Client to NewClient with a 10 second timeout when unset.
	// Provide a custom client for custom transports, proxies, tracing, mTLS,
	// test servers, or different timeout behavior.
	Client *http.Client

	// Logger receives webhook-specific request, response, and error logs.
	//
	// New defaults Logger to a discard logger when unset.
	Logger *slog.Logger

	// ValidateJSON requires rendered and pre-rendered request bodies to be valid JSON.
	//
	// This is useful for JSON webhook integrations such as Slack, Discord, or
	// custom HTTP APIs. When enabled, Render returns an error before sending if
	// the template output is not valid JSON.
	ValidateJSON bool

	// RequestBodyLimit rejects request bodies larger than this many bytes.
	// Nonpositive values disable the limit. This checks the final body size,
	// not the memory used by template rendering.
	RequestBodyLimit int

	// LogResponse controls how much response information is logged.
	//
	// New defaults LogResponse to LogResponseSummary when unset. Error responses
	// are logged with summary fields by default; response bodies and headers are
	// only logged when LogResponseBody or LogResponseFull is configured.
	LogResponse LogResponse

	// ResponseRule optionally validates the status and body of delivered responses.
	// When nil, historical behavior accepts HTTP 2xx without inspecting the body.
	ResponseRule *response.Rule

	// ResponseBodyLimit limits how many response-body bytes are read and logged.
	//
	// New defaults ResponseBodyLimit to 4096 when unset. Values less than or
	// equal to zero are treated as the default by response-body reading.
	ResponseBodyLimit int

	// DiscardResponseBody omits response-body capture from results and logs.
	// The body is read only when a response rule requires a body matcher.
	DiscardResponseBody bool
}

// New constructs a webhook target from options.
//
// It applies defaults for optional fields:
//
//   - Method defaults to POST.
//   - Client defaults to NewClient with a 10 second timeout and no proxy.
//   - Logger defaults to a discard logger.
//   - LogResponse defaults to LogResponseSummary.
//   - ResponseBodyLimit defaults to 4096 bytes.
//
// Template and TitleTmpl are not validated by New. They are rendered by
// Render, Validate, Send, or SendResult, which return errors for incomplete
// configuration. SendBody and ValidateBody do not require templates.
//
// The returned target is safe to pass to notify.Receiver.Targets.
func New(opts ...Option) *Target {
	target := Target{}
	for _, opt := range opts {
		if opt != nil {
			opt(&target)
		}
	}
	applyDefaults(&target)
	return &target
}

// NewFromTarget constructs a webhook target from an existing Target value.
//
// Additional options are applied after the initial target value, then defaults
// are filled in the same way as New.
func NewFromTarget(target Target, opts ...Option) *Target {
	target.Headers = header.Merge(target.Headers)
	if target.ResponseRule != nil {
		target.ResponseRule = new(target.ResponseRule.Clone())
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&target)
		}
	}
	applyDefaults(&target)
	return &target
}

func applyDefaults(target *Target) {
	target.Method = cmp.Or(target.Method, http.MethodPost)
	if target.Client == nil {
		target.Client = NewClient(10 * time.Second)
	}
	if target.Logger == nil {
		target.Logger = slog.New(slog.DiscardHandler)
	}
	target.LogResponse = cmp.Or(target.LogResponse, LogResponseSummary)
	target.ResponseBodyLimit = cmp.Or(target.ResponseBodyLimit, 4096)
}

// WithName configures the human-readable target name used in logs.
func WithName(name string) Option {
	return func(target *Target) { target.Name = name }
}

// WithURL configures the webhook endpoint URL.
func WithURL(url string) Option {
	return func(target *Target) { target.URL = url }
}

// WithMethod configures the HTTP method used for webhook requests.
func WithMethod(method string) Option {
	return func(target *Target) { target.Method = method }
}

// WithUserAgent sets the User-Agent header on webhook requests.
func WithUserAgent(agent string) Option {
	return WithHeader("User-Agent", agent)
}

// WithHeader configures one additional HTTP request header.
func WithHeader(name, value string) Option {
	return WithHeaders(map[string]string{name: value})
}

// WithHeaders configures additional HTTP request headers.
// Names are canonicalized; later options win regardless of casing.
// Within one map canonical spelling wins, otherwise the lexically last spelling wins.
func WithHeaders(headers map[string]string) Option {
	return func(target *Target) {
		if len(headers) == 0 {
			return
		}
		target.Headers = header.Merge(target.Headers, headers)
	}
}

// WithTemplate configures the HTTP request body template.
func WithTemplate(tmpl *templates.Template) Option {
	return func(target *Target) { target.Template = tmpl }
}

// WithTitleTemplate configures the notification title template.
func WithTitleTemplate(tmpl *templates.StringTemplate) Option {
	return func(target *Target) { target.TitleTmpl = tmpl }
}

// WithClient configures the HTTP client used to send webhook requests.
func WithClient(client *http.Client) Option {
	return func(target *Target) { target.Client = client }
}

// WithLogger configures the target-specific logger.
func WithLogger(logger *slog.Logger) Option {
	return func(target *Target) { target.Logger = logger }
}

// WithValidateJSON enables validation of rendered and pre-rendered bodies as JSON.
func WithValidateJSON() Option {
	return func(target *Target) { target.ValidateJSON = true }
}

// WithRequestBodyLimit rejects request bodies larger than limit bytes.
// Nonpositive values disable the limit.
func WithRequestBodyLimit(limit int) Option {
	return func(target *Target) { target.RequestBodyLimit = limit }
}

// WithLogResponse configures how much webhook response information is logged.
func WithLogResponse(mode LogResponse) Option {
	return func(target *Target) { target.LogResponse = mode }
}

// WithResponseRule opts into validating the HTTP status and response body.
// Without this option, existing HTTP 2xx behavior is unchanged.
// The rule is copied at option creation and again for each target.
func WithResponseRule(rule response.Rule) Option {
	snapshot := rule.Clone()
	return func(target *Target) {
		target.ResponseRule = new(snapshot.Clone())
	}
}

// WithResponseBodyLimit configures how many response-body bytes are read and logged.
func WithResponseBodyLimit(limit int) Option {
	return func(target *Target) { target.ResponseBodyLimit = limit }
}

// WithDiscardResponseBody omits response-body capture from results and logs.
// Body matchers still read and validate a bounded response. Without a matcher,
// the response body is closed without reading it. Explicitly configured error
// extraction and response-header logging still apply.
func WithDiscardResponseBody() Option {
	return func(target *Target) { target.DiscardResponseBody = true }
}

// Type returns the target type name.
func (t *Target) Type() string { return "webhook" }

// Send renders and posts a webhook notification.
func (t *Target) Send(ctx context.Context, payload notify.Payload) (notify.DeliveryResult, error) {
	return t.SendResult(ctx, payload)
}

// SendResult renders and posts a webhook notification with response details.
func (t *Target) SendResult(ctx context.Context, payload notify.Payload) (notify.DeliveryResult, error) {
	if t == nil {
		return notify.DeliveryResult{}, notify.Permanent(errors.New("webhook target is nil"))
	}
	if ctx == nil {
		return notify.DeliveryResult{}, notify.Permanent(errors.New("context is nil"))
	}

	body, err := t.Render(payload)
	if err != nil {
		return notify.DeliveryResult{}, notify.Permanent(safeWebhookError(err))
	}
	return t.sendBody(ctx, body)
}

// SendBody sends an already-rendered body synchronously without rendering templates.
// It performs one HTTP client call, with no Notifykit routing, queueing or retries.
// The client's own redirect and transport policies still apply. The body is sent
// unchanged and must not be mutated until SendBody returns.
func (t *Target) SendBody(ctx context.Context, body []byte) (notify.DeliveryResult, error) {
	if t == nil {
		return notify.DeliveryResult{}, notify.Permanent(errors.New("webhook target is nil"))
	}
	if ctx == nil {
		return notify.DeliveryResult{}, notify.Permanent(errors.New("context is nil"))
	}
	if err := t.validateBody(body); err != nil {
		return notify.DeliveryResult{}, notify.Permanent(err)
	}
	return t.sendBody(ctx, body)
}

// sendBody validates request settings and delivers a body that has passed body validation.
func (t *Target) sendBody(ctx context.Context, body []byte) (notify.DeliveryResult, error) {
	if err := t.validateRequest(); err != nil {
		return notify.DeliveryResult{}, notify.Permanent(safeWebhookError(err))
	}

	target := *t
	applyDefaults(&target)

	status, statusCode, responseBody, retryAfter, err := target.post(ctx, body)
	result := notify.DeliveryResult{
		Status:     status,
		StatusCode: statusCode,
		Response:   truncateBody(responseBody, target.ResponseBodyLimit),
		RetryAfter: retryAfter,
	}
	return result, err
}

// Validate renders the target and validates request settings without sending it.
func (t *Target) Validate(payload notify.Payload) error {
	if _, err := t.Render(payload); err != nil {
		return err
	}
	return t.validateRequest()
}

// ValidateBody validates an already-rendered body and request settings without sending it.
// Neither a body template nor a title template is required.
func (t *Target) ValidateBody(body []byte) error {
	if t == nil {
		return errors.New("webhook target is nil")
	}
	if err := t.validateBody(body); err != nil {
		return err
	}
	return t.validateRequest()
}

// validateRequest checks HTTP request settings and the optional response rule.
func (t *Target) validateRequest() error {
	if err := validateHeaders(t.Headers); err != nil {
		return err
	}
	if err := validateEndpoint(cmp.Or(t.Method, http.MethodPost), t.URL); err != nil {
		return err
	}
	if t.ResponseRule != nil {
		if err := t.ResponseRule.Validate(); err != nil {
			return fmt.Errorf("invalid webhook response rule: %w", err)
		}
	}
	return nil
}

// validateBody checks the optional size and JSON requirements.
func (t *Target) validateBody(body []byte) error {
	if t.RequestBodyLimit > 0 && len(body) > t.RequestBodyLimit {
		return fmt.Errorf("body exceeds %d-byte request limit", t.RequestBodyLimit)
	}
	if t.ValidateJSON && !json.Valid(body) {
		return errors.New("result is not valid JSON")
	}
	return nil
}

// Render renders the configured title and body templates.
func (t *Target) Render(payload notify.Payload) ([]byte, error) {
	if t == nil {
		return nil, errors.New("webhook target is nil")
	}
	if t.Template == nil {
		return nil, errors.New("webhook template is nil")
	}
	if t.TitleTmpl == nil {
		return nil, errors.New("webhook title template is nil")
	}

	title, err := t.TitleTmpl.Render(payload.Data(""))
	if err != nil {
		return nil, fmt.Errorf("render webhook title: %w", err)
	}

	body, err := t.Template.Render(payload.Data(title))
	if err != nil {
		return nil, fmt.Errorf("render webhook template: %w", err)
	}
	body = bytes.TrimSpace(body)
	if err := t.validateBody(body); err != nil {
		return nil, fmt.Errorf("render webhook template: %w", err)
	}
	return body, nil
}

// post sends a validated body to the configured webhook endpoint.
func (t *Target) post(ctx context.Context, body []byte) (status string, statusCode int, response string, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, t.Method, t.URL, bytes.NewReader(body))
	if err != nil {
		return "", 0, "", 0, notify.Permanent(safeWebhookError(err))
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	for name, value := range t.Headers {
		req.Header.Set(name, value)
	}

	start := time.Now()
	resp, err := t.Client.Do(req)
	duration := time.Since(start)
	if err != nil {
		t.Logger.Error(
			"webhook request failed",
			"duration", duration.Round(time.Millisecond).String(),
			"error", safeWebhookError(err),
		)
		return "", 0, "", 0, notify.Transport(safeWebhookError(err))
	}
	defer resp.Body.Close() // nolint:errcheck

	status = safeResponseStatus(resp.StatusCode)
	retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	var rawResponseBody string
	var truncated bool
	if !t.DiscardResponseBody || (t.ResponseRule != nil && t.ResponseRule.HasBodyMatcher()) {
		rawResponseBody, truncated, err = readResponseBodyRaw(resp.Body, t.ResponseBodyLimit)
		if err != nil {
			safeErr := redactedError{
				cause:   err,
				message: "webhook response read failed",
			}
			t.Logger.Error(
				"webhook response read failed",
				"status", status,
				"statusCode", resp.StatusCode,
				"duration", duration.Round(time.Millisecond).String(),
				"error", safeErr,
			)
			return status, resp.StatusCode, "", retryAfter, notify.Transport(safeErr)
		}
	}

	responseBody := ""
	if !t.DiscardResponseBody {
		responseBody = strings.TrimSpace(rawResponseBody)
	}

	if t.ResponseRule != nil {
		// A truncated body cannot safely satisfy an opt-in body matcher.
		if truncated && t.ResponseRule.HasBodyMatcher() {
			limit := t.ResponseBodyLimit
			if limit <= 0 {
				limit = 4096
			}
			err := fmt.Errorf("webhook HTTP %d: response exceeds %d-byte validation limit", resp.StatusCode, limit)
			t.logFailedResponse(resp, responseBody, truncated, duration, err)
			return status, resp.StatusCode, responseBody, retryAfter, err
		}
		if err := t.ResponseRule.Evaluate(resp.StatusCode, []byte(rawResponseBody)); err != nil {
			t.logFailedResponse(resp, responseBody, truncated, duration, err)
			return status, resp.StatusCode, responseBody, retryAfter, err
		}
		t.logSuccessfulResponse(resp, responseBody, truncated, duration)
		return status, resp.StatusCode, responseBody, retryAfter, nil
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		err := responseError(t.label(), status)
		t.logFailedResponse(resp, responseBody, truncated, duration, err)
		return status, resp.StatusCode, responseBody, retryAfter, err
	}

	t.logSuccessfulResponse(resp, responseBody, truncated, duration)
	return status, resp.StatusCode, responseBody, retryAfter, nil
}

// validateEndpoint validates the HTTP method and endpoint URL without sending a request.
func validateEndpoint(method, endpoint string) error {
	request, err := http.NewRequest(method, endpoint, http.NoBody)
	if err != nil {
		return safeWebhookError(err)
	}
	return validateRequestURL(request)
}

// validateRequestURL reports whether request targets an absolute HTTP(S) endpoint.
func validateRequestURL(request *http.Request) error {
	switch strings.ToLower(request.URL.Scheme) {
	case "http", "https":
	default:
		return errors.New("webhook URL must use http or https")
	}
	if request.URL.Host == "" {
		return errors.New("webhook URL host is required")
	}
	return nil
}

// parseRetryAfter parses HTTP Retry-After as delay-seconds or an HTTP date.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}

	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		const maxDuration time.Duration = math.MaxInt64
		if seconds > int64(maxDuration/time.Second) {
			return maxDuration
		}
		return time.Duration(seconds) * time.Second
	}

	retryAt, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	wait := retryAt.Sub(now)
	if wait <= 0 {
		return 0
	}
	return wait
}

// validateHeaders validates custom HTTP request headers.
func validateHeaders(headers map[string]string) error {
	for name, value := range headers {
		if err := validateHeaderName(name); err != nil {
			return err
		}
		if err := validateHeaderValue(name, value); err != nil {
			return err
		}
	}
	return header.ValidateUnique(headers)
}

// validateHeaderName reports whether name is safe for use as an HTTP header field name.
func validateHeaderName(name string) error {
	if name == "" {
		return errors.New("webhook header name must not be empty")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("webhook header %q must not have leading or trailing whitespace", name)
	}
	if !httpguts.ValidHeaderFieldName(name) {
		return fmt.Errorf("webhook header %q contains invalid character", name)
	}
	return nil
}

// validateHeaderValue reports whether value is safe for use as an HTTP header value.
func validateHeaderValue(name, value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("webhook header %q value must not contain newline characters", name)
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return fmt.Errorf("webhook header %q value contains invalid control character", name)
	}
	return nil
}

// logSuccessfulResponse writes a successful webhook response according to LogResponse.
func (t *Target) logSuccessfulResponse(resp *http.Response, body string, truncated bool, duration time.Duration) {
	switch t.LogResponse {
	case LogResponseNone:
		return
	case LogResponseBody, LogResponseFull:
		t.Logger.Info("webhook delivered", t.responseLogFields(resp, body, truncated, duration, t.LogResponse)...)
	default:
		t.Logger.Info("webhook delivered", t.responseLogFields(resp, body, truncated, duration, LogResponseSummary)...)
	}
}

// logFailedResponse writes a failed webhook response without body or header details unless explicitly enabled.
func (t *Target) logFailedResponse(resp *http.Response, body string, truncated bool, duration time.Duration, err error) {
	mode := t.LogResponse
	switch mode {
	case LogResponseBody, LogResponseFull:
	default:
		mode = LogResponseSummary
	}

	t.Logger.Error("webhook delivery failed", append(t.responseLogFields(resp, body, truncated, duration, mode), "error", err)...)
}

// responseLogFields returns structured fields for webhook response logging.
func (t *Target) responseLogFields(resp *http.Response, body string, truncated bool, duration time.Duration, mode LogResponse) []any {
	fields := []any{
		"target", t.label(),
		"status", safeResponseStatus(resp.StatusCode),
		"statusCode", resp.StatusCode,
		"duration", duration.Round(time.Millisecond).String(),
		"responseTruncated", truncated,
	}
	if !t.DiscardResponseBody && (mode == LogResponseBody || mode == LogResponseFull) {
		fields = append(fields, "responseBody", body)
	}
	if mode == LogResponseFull {
		fields = append(fields, "responseHeaders", resp.Header)
	}
	return fields
}

// label returns the configured target name or a secret-safe fallback.
func (t *Target) label() string {
	return cmp.Or(t.Name, "webhook")
}

// NewClient constructs an HTTP client for webhook delivery.
//
// Timeout values less than or equal to zero default to 10 seconds. The returned
// client does not use proxy environment variables unless WithProxyFromEnvironment
// is provided. Use WithSkipTLSVerify to disable TLS certificate verification.
func NewClient(timeout time.Duration, opts ...ClientOption) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	cfg := clientOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.skipTLSVerify, // nolint:gosec // Explicitly controlled by caller configuration.
		},
	}
	if cfg.proxyFromEnvironment {
		transport.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

// WithProxyFromEnvironment makes a NewClient-created client honor proxy environment variables.
func WithProxyFromEnvironment() ClientOption {
	return func(cfg *clientOptions) { cfg.proxyFromEnvironment = true }
}

// WithSkipTLSVerify disables TLS certificate verification for a NewClient-created client.
//
// This should only be used for local development or trusted private endpoints
// with self-signed certificates.
func WithSkipTLSVerify() ClientOption {
	return func(cfg *clientOptions) { cfg.skipTLSVerify = true }
}

// readResponseBody trims the bounded response body for historical callers.
func readResponseBody(body io.Reader, limit int) (text string, truncated bool, err error) {
	text, truncated, err = readResponseBodyRaw(body, limit)
	return strings.TrimSpace(text), truncated, err
}

// readResponseBodyRaw reads a bounded response body without changing its contents.
func readResponseBodyRaw(body io.Reader, limit int) (text string, truncated bool, err error) {
	if limit <= 0 {
		limit = 4096
	}
	// Saturate the lookahead size rather than overflowing at the largest int.
	readLimit := int64(limit)
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	reader := io.LimitReader(body, readLimit)
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", false, err
	}
	truncated = len(data) > limit
	if truncated {
		data = data[:limit]
	}
	return string(data), truncated, nil
}

// safeResponseStatus formats the HTTP code without trusting the remote reason phrase.
func safeResponseStatus(code int) string {
	return strings.TrimSpace(fmt.Sprintf("%d %s", code, http.StatusText(code)))
}

// responseError returns a secret-safe delivery error.
func responseError(target, status string) error {
	return fmt.Errorf("webhook %q delivery failed: %s", target, status)
}

// truncateBody shortens a response body to the configured limit.
func truncateBody(body string, limit int) string {
	if limit <= 0 || len(body) <= limit {
		return body
	}
	return body[:limit] + "..."
}

// redactedError preserves error identity without formatting secret-bearing causes.
type redactedError struct {
	cause   error
	message string
}

func (e redactedError) Error() string { return e.message }
func (e redactedError) Unwrap() error { return e.cause }
func safeWebhookError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[redactedError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return redactedError{cause: err, message: "webhook URL or request failed"}
	}
	return err
}
