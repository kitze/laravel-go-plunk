package plunk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/mail"

	"github.com/kitze/laravel-go-mail-kit"
)

// TextToHTML wraps plain text in an HTML-escaped <pre> block for Plunk Next,
// which requires an HTML body.
func TextToHTML(text string) string {
	return `<pre style="font-family:inherit;white-space:pre-wrap">` + html.EscapeString(text) + `</pre>`
}

// Client is an HTTP client for Plunk Next (POST /v1/send, /v1/track, /v1/contacts*).
// It implements mailkit.Mailer directly and provides Transport() for go.laravel.com/mail.Transport.
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// NewClient creates a Plunk Next HTTP Client from cfg.
func NewClient(cfg Config) *Client {
	var hc *http.Client
	if cfg.HTTPClient == nil {
		hc = &http.Client{
			Timeout: cfg.EffectiveTimeout(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		copied := *cfg.HTTPClient
		if copied.CheckRedirect == nil {
			copied.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
		hc = &copied
	}
	return &Client{
		cfg:        cfg,
		httpClient: hc,
	}
}

// Config returns a copy of the client's Config.
func (c *Client) Config() Config { return c.cfg }

// Transport returns a go.laravel.com/mail.Transport backed by c.
func (c *Client) Transport() *Transport { return NewTransport(c) }

// Send implements mailkit.Mailer, translating msg to Plunk Next's POST /v1/send API.
// Explicitly fails on CC, BCC, Attachments, or multiple Reply-To addresses rather than silently dropping them.
// Note: Plunk /v1/send has no email tags field, so msg.Tags is ignored.
func (c *Client) Send(ctx context.Context, msg mailkit.Message) (mailkit.SendResult, error) {
	if len(msg.CC) > 0 || len(msg.BCC) > 0 {
		return mailkit.SendResult{}, fmt.Errorf("%w: Plunk /v1/send does not support cc or bcc recipients", ErrUnsupportedFeature)
	}
	if len(msg.Attachments) > 0 {
		return mailkit.SendResult{}, fmt.Errorf("%w: Plunk /v1/send does not support binary email attachments", ErrUnsupportedFeature)
	}
	if len(msg.ReplyTo) > 1 {
		return mailkit.SendResult{}, fmt.Errorf("%w: Plunk /v1/send supports at most one reply-to address", ErrUnsupportedFeature)
	}
	if len(msg.To) == 0 {
		return mailkit.SendResult{}, fmt.Errorf("%w: email must have at least one recipient", ErrInvalidRequest)
	}

	resolvedFrom := mailkit.ResolveFrom(msg.From, c.cfg.FromAddress, c.cfg.FromName)
	validateMsg := msg
	if resolvedFrom.IsZero() {
		// Plunk allows omitting from (uses project default sender); validate all other fields via mailkit.
		validateMsg.From = mailkit.Addr("noreply@localhost")
	} else {
		validateMsg.From = resolvedFrom
	}
	if err := mailkit.ValidateMessage(validateMsg); err != nil {
		return mailkit.SendResult{}, err
	}

	to := make([]string, len(msg.To))
	for i, a := range msg.To {
		to[i] = strings.TrimSpace(a.Email)
	}

	body := ""
	switch {
	case strings.TrimSpace(msg.HTML) != "":
		body = msg.HTML
	case strings.TrimSpace(msg.Text) != "":
		body = TextToHTML(msg.Text)
	default:
		return mailkit.SendResult{}, fmt.Errorf("%w: email must have an HTML or plain-text body for Plunk", ErrInvalidRequest)
	}

	headers := sanitizeCustomHeaders(msg.Headers)
	req := SendRequest{
		To:             to,
		Subject:        msg.Subject,
		Body:           body,
		Headers:        headers,
		IdempotencyKey: strings.TrimSpace(msg.IdempotencyKey),
	}
	if !resolvedFrom.IsZero() {
		sender := SenderFromAddress(resolvedFrom)
		req.From = &sender
	}
	if len(msg.ReplyTo) > 0 {
		req.Reply = strings.TrimSpace(msg.ReplyTo[0].Email)
	}

	res, err := c.SendEmail(ctx, req)
	if err != nil {
		return mailkit.SendResult{}, err
	}
	return mailkit.SendResult{
		ID:       res.FirstMessageID(),
		Provider: "plunk",
		SentAt:   time.Now().UTC(),
	}, nil
}

func sanitizeCustomHeaders(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := maps.Clone(in)
	for name := range out {
		switch strings.ToLower(name) {
		case "bcc", "cc", "content-transfer-encoding", "content-type", "date",
			"from", "message-id", "mime-version", "reply-to", "sender", "subject", "to":
			delete(out, name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SendEmail sends a transactional email via Plunk Next POST /v1/send.
// If req.From is nil or empty, Config.DefaultSender() is applied when configured.
// If req.IdempotencyKey is empty, a UUIDv4 Idempotency-Key header is generated automatically.
func (c *Client) SendEmail(ctx context.Context, req SendRequest) (SendResult, error) {
	if len(req.To) == 0 {
		return SendResult{}, fmt.Errorf("%w: at least one non-empty recipient email is required", ErrInvalidRequest)
	}
	to := make([]string, len(req.To))
	for i, addr := range req.To {
		trimmed := strings.TrimSpace(addr)
		if trimmed == "" {
			return SendResult{}, fmt.Errorf("%w: recipient email must not be empty", ErrInvalidRequest)
		}
		to[i] = trimmed
	}
	req.To = to
	req.Reply = strings.TrimSpace(req.Reply)
	if strings.TrimSpace(req.Body) == "" {
		return SendResult{}, fmt.Errorf("%w: email body must not be empty", ErrInvalidRequest)
	}

	if req.From == nil || req.From.IsZero() {
		req.From = c.cfg.DefaultSender()
	} else {
		norm := req.From.Normalize()
		req.From = &norm
	}

	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" {
		idem = uuid.NewString()
	}

	status, body, err := c.postJSON(ctx, "/v1/send", req, idem)
	if err != nil {
		return SendResult{}, err
	}
	return parseEnvelopedResponse[SendResult](status, body)
}

// TrackEvent tracks a Plunk contact event via POST /v1/track.
func (c *Client) TrackEvent(ctx context.Context, req TrackEventRequest) (TrackEventResult, error) {
	req.Event = strings.TrimSpace(req.Event)
	req.Email = strings.TrimSpace(req.Email)
	if req.Event == "" || req.Email == "" {
		return TrackEventResult{}, fmt.Errorf("%w: both event name and email are required", ErrInvalidRequest)
	}
	status, body, err := c.postJSON(ctx, "/v1/track", req, "")
	if err != nil {
		return TrackEventResult{}, err
	}
	return parseFlexibleResponse[TrackEventResult](status, body, isFlatTrackEventResponse)
}

// UpsertContact creates or updates a contact via POST /v1/contacts.
func (c *Client) UpsertContact(ctx context.Context, req ContactRequest) (Contact, error) {
	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" {
		return Contact{}, fmt.Errorf("%w: contact email must not be empty", ErrInvalidRequest)
	}
	status, body, err := c.postJSON(ctx, "/v1/contacts", req, "")
	if err != nil {
		return Contact{}, err
	}
	return parseFlexibleResponse[Contact](status, body, isFlatContactResponse)
}

// Subscribe subscribes an email address via POST /v1/contacts/subscribe.
func (c *Client) Subscribe(ctx context.Context, email string) error {
	return c.updateSubscription(ctx, "/v1/contacts/subscribe", email)
}

// Unsubscribe unsubscribes an email address via POST /v1/contacts/unsubscribe.
func (c *Client) Unsubscribe(ctx context.Context, email string) error {
	return c.updateSubscription(ctx, "/v1/contacts/unsubscribe", email)
}

func (c *Client) updateSubscription(ctx context.Context, path, email string) error {
	trimmed := strings.TrimSpace(email)
	if trimmed == "" {
		return fmt.Errorf("%w: email must not be empty", ErrInvalidRequest)
	}
	status, body, err := c.postJSON(ctx, path, map[string]string{"email": trimmed}, "")
	if err != nil {
		return err
	}
	if status == http.StatusNoContent && len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var env rawEnvelope
	if json.Unmarshal(body, &env) == nil {
		if env.Error != nil {
			return toAPIError(status, env.Error)
		}
		if env.Success != nil {
			if *env.Success && status >= 200 && status < 300 {
				return nil
			}
			return &APIError{
				HTTPStatus: status,
				Code:       "API_FAILURE",
				Message:    truncateBody(body),
			}
		}
	}
	return &APIError{
		HTTPStatus: status,
		Code:       "UNEXPECTED_RESPONSE",
		Message:    truncateBody(body),
	}
}

func (c *Client) postJSON(ctx context.Context, path string, payload any, idempotencyKey string) (int, []byte, error) {
	key, err := c.cfg.ValidateSecretKey()
	if err != nil {
		return 0, nil, err
	}
	baseURL, err := c.cfg.ValidateAPIURL()
	if err != nil {
		return 0, nil, err
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: marshal payload: %v", ErrInvalidRequest, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.EffectiveTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrHTTP, err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrHTTP, err)
	}
	defer resp.Body.Close()

	const maxResponseBody = 4 << 20
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		readErr := fmt.Errorf("%w: read response: %w", ErrHTTP, err)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, nil, errors.Join(&APIError{
				HTTPStatus: resp.StatusCode,
				Code:       "RESPONSE_READ_FAILED",
				Message:    fmt.Sprintf("Plunk returned HTTP %d but reading response body failed: %v", resp.StatusCode, err),
			}, readErr)
		}
		return resp.StatusCode, nil, readErr
	}
	if len(respBody) > maxResponseBody {
		limitErr := fmt.Errorf("%w: response body exceeds %d bytes", ErrHTTP, maxResponseBody)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, nil, errors.Join(&APIError{
				HTTPStatus: resp.StatusCode,
				Code:       "RESPONSE_READ_FAILED",
				Message:    fmt.Sprintf("Plunk returned HTTP %d with response body exceeding %d bytes", resp.StatusCode, maxResponseBody),
			}, limitErr)
		}
		return resp.StatusCode, nil, limitErr
	}
	return resp.StatusCode, respBody, nil
}

type errorBody struct {
	Code       string       `json:"code"`
	Message    string       `json:"message"`
	StatusCode int          `json:"statusCode"`
	RequestID  string       `json:"requestId"`
	Suggestion string       `json:"suggestion"`
	Errors     []FieldError `json:"errors"`
}

type envelope[T any] struct {
	Success bool       `json:"success"`
	Data    *T         `json:"data"`
	Error   *errorBody `json:"error"`
}

func toAPIError(httpStatus int, eb *errorBody) *APIError {
	st := httpStatus
	if httpStatus >= 200 && httpStatus < 300 && eb.StatusCode >= 400 && eb.StatusCode <= 599 {
		st = eb.StatusCode
	}
	code := eb.Code
	if code == "" {
		code = "API_FAILURE"
	}
	return &APIError{
		HTTPStatus:  st,
		Code:        code,
		Message:     eb.Message,
		RequestID:   eb.RequestID,
		Suggestion:  eb.Suggestion,
		FieldErrors: eb.Errors,
	}
}

func parseEnvelopedResponse[T any](status int, body []byte) (T, error) {
	var zero T
	var env envelope[T]
	if err := json.Unmarshal(body, &env); err != nil {
		return zero, &APIError{
			HTTPStatus: status,
			Code:       "UNEXPECTED_RESPONSE",
			Message:    fmt.Sprintf("Plunk returned HTTP %d with an unrecognised body: %s", status, truncateBody(body)),
		}
	}
	if env.Error != nil {
		return zero, toAPIError(status, env.Error)
	}
	if env.Success && status >= 200 && status < 300 {
		if env.Data == nil {
			return zero, nil
		}
		return *env.Data, nil
	}
	return zero, &APIError{
		HTTPStatus: status,
		Code:       "API_FAILURE",
		Message:    truncateBody(body),
	}
}

type rawEnvelope struct {
	Success *bool           `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *errorBody      `json:"error"`
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func hasNonNullField(obj map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		if raw, ok := obj[k]; ok && !isJSONNull(raw) {
			return true
		}
	}
	return false
}

func isFlatContactResponse(obj map[string]json.RawMessage) bool {
	return hasNonNullField(obj, "id", "email")
}

func isFlatTrackEventResponse(obj map[string]json.RawMessage) bool {
	return hasNonNullField(obj, "contact", "event")
}

func parseFlexibleResponse[T any](status int, body []byte, isFlat func(map[string]json.RawMessage) bool) (T, error) {
	var zero T
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return zero, &APIError{
			HTTPStatus: status,
			Code:       "UNEXPECTED_RESPONSE",
			Message:    fmt.Sprintf("Plunk returned HTTP %d with an unrecognised body: %s", status, truncateBody(body)),
		}
	}

	if rawErr, ok := obj["error"]; ok && !isJSONNull(rawErr) {
		trimmedErr := bytes.TrimSpace(rawErr)
		if len(trimmedErr) > 0 && trimmedErr[0] == '{' {
			var eb errorBody
			if err := json.Unmarshal(trimmedErr, &eb); err == nil {
				return zero, toAPIError(status, &eb)
			}
		}
		return zero, &APIError{
			HTTPStatus: status,
			Code:       "API_FAILURE",
			Message:    truncateBody(body),
		}
	}

	hasSuccess := false
	successVal := false
	if rawSuccess, ok := obj["success"]; ok {
		if isJSONNull(rawSuccess) || json.Unmarshal(rawSuccess, &successVal) != nil {
			return zero, &APIError{
				HTTPStatus: status,
				Code:       "UNEXPECTED_RESPONSE",
				Message:    fmt.Sprintf("Plunk returned HTTP %d with an invalid success field: %s", status, truncateBody(body)),
			}
		}
		hasSuccess = true
		if !successVal {
			return zero, &APIError{
				HTTPStatus: status,
				Code:       "API_FAILURE",
				Message:    truncateBody(body),
			}
		}
	}

	if status < 200 || status >= 300 {
		return zero, &APIError{
			HTTPStatus: status,
			Code:       "API_FAILURE",
			Message:    truncateBody(body),
		}
	}

	// Check recognized flat responses before treating "data" as an envelope,
	// because Contact itself carries a "data" metadata field.
	if isFlat != nil && isFlat(obj) {
		var flat T
		if err := json.Unmarshal(body, &flat); err != nil {
			return zero, &APIError{
				HTTPStatus: status,
				Code:       "UNEXPECTED_RESPONSE",
				Message:    fmt.Sprintf("Plunk returned HTTP %d with an invalid flat response payload: %s", status, truncateBody(body)),
			}
		}
		return flat, nil
	}

	if rawData, ok := obj["data"]; ok && !isJSONNull(rawData) {
		if !hasSuccess && isFlat != nil {
			var inner map[string]json.RawMessage
			if err := json.Unmarshal(rawData, &inner); err != nil || inner == nil || !isFlat(inner) {
				return zero, &APIError{
					HTTPStatus: status,
					Code:       "UNEXPECTED_RESPONSE",
					Message:    fmt.Sprintf("Plunk returned HTTP %d with an unrecognised data payload: %s", status, truncateBody(body)),
				}
			}
		}
		var decoded T
		if err := json.Unmarshal(rawData, &decoded); err != nil {
			return zero, &APIError{
				HTTPStatus: status,
				Code:       "UNEXPECTED_RESPONSE",
				Message:    fmt.Sprintf("Plunk returned HTTP %d with an unrecognised data payload: %s", status, truncateBody(body)),
			}
		}
		return decoded, nil
	}

	if hasSuccess && successVal {
		var flat T
		if err := json.Unmarshal(body, &flat); err != nil {
			return zero, &APIError{
				HTTPStatus: status,
				Code:       "UNEXPECTED_RESPONSE",
				Message:    fmt.Sprintf("Plunk returned HTTP %d with an invalid flat response payload: %s", status, truncateBody(body)),
			}
		}
		return flat, nil
	}

	return zero, &APIError{
		HTTPStatus: status,
		Code:       "UNEXPECTED_RESPONSE",
		Message:    fmt.Sprintf("Plunk returned HTTP %d with an unrecognised body: %s", status, truncateBody(body)),
	}
}

func truncateBody(body []byte) string {
	const limit = 240
	s := strings.TrimSpace(string(body))
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

// Transport implements go.laravel.com/mail.Transport backed by *Client.
type Transport struct {
	client *Client
}

// NewTransport constructs a go.laravel.com/mail.Transport backed by client.
func NewTransport(client *Client) *Transport {
	return &Transport{client: client}
}

// Client returns the underlying *Client.
func (t *Transport) Client() *Client { return t.client }

// Send delivers a rendered *mail.Email through Plunk Next POST /v1/send.
func (t *Transport) Send(ctx context.Context, email *mail.Email) error {
	if t == nil || t.client == nil {
		return errors.New("plunk: Transport has nil Client")
	}
	if email == nil {
		return fmt.Errorf("%w: nil email", ErrInvalidRequest)
	}
	if len(email.CC) > 0 || len(email.BCC) > 0 {
		return fmt.Errorf("%w: Plunk /v1/send does not support cc or bcc recipients", ErrUnsupportedFeature)
	}
	if len(email.Attachments) > 0 {
		return fmt.Errorf("%w: Plunk /v1/send does not support binary email attachments", ErrUnsupportedFeature)
	}
	if len(email.ReplyTo) > 1 {
		return fmt.Errorf("%w: Plunk /v1/send supports at most one reply-to address", ErrUnsupportedFeature)
	}
	if len(email.To) == 0 {
		return fmt.Errorf("%w: email must have at least one recipient", ErrInvalidRequest)
	}

	to := make([]string, len(email.To))
	for i, a := range email.To {
		to[i] = strings.TrimSpace(a.Email)
	}

	body := ""
	switch {
	case strings.TrimSpace(email.HTML) != "":
		body = email.HTML
	case strings.TrimSpace(email.Text) != "":
		body = TextToHTML(email.Text)
	default:
		return fmt.Errorf("%w: email must have an HTML or plain-text body for Plunk", ErrInvalidRequest)
	}

	var subscribed *bool
	opt, ok, err := email.Option[SubscribedOption]()
	if err != nil {
		return err
	}
	if ok {
		v := opt.Subscribed
		subscribed = &v
	}

	req := SendRequest{
		To:             to,
		Subject:        email.Subject,
		Body:           body,
		Headers:        maps.Clone(email.Headers),
		Subscribed:     subscribed,
		IdempotencyKey: strings.TrimSpace(email.ID),
	}
	resolvedFrom := mailkit.ResolveFrom(mailkit.Address{Name: email.From.Name, Email: email.From.Email}, t.client.cfg.FromAddress, t.client.cfg.FromName)
	if !resolvedFrom.IsZero() {
		sender := SenderFromAddress(resolvedFrom)
		req.From = &sender
	}
	if len(email.ReplyTo) > 0 {
		req.Reply = strings.TrimSpace(email.ReplyTo[0].Email)
	}

	_, err = t.client.SendEmail(ctx, req)
	return err
}

var (
	_ mailkit.Mailer = (*Client)(nil)
	_ mail.Transport = (*Transport)(nil)
)
