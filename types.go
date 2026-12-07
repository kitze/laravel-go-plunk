package plunk

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.laravel.com/mail"

	"github.com/kitze/laravel-go-mail-kit"
)

// Sentinel errors returned by plunk.
var (
	ErrInvalidConfig      = errors.New("plunk: invalid configuration")
	ErrInvalidRequest     = errors.New("plunk: invalid request")
	ErrUnsupportedFeature = errors.New("plunk: unsupported feature")
	ErrAPI                = errors.New("plunk: API error")
	ErrHTTP               = errors.New("plunk: HTTP request failed")
)

// FieldError describes a single validation error returned by the Plunk API.
type FieldError struct {
	Code    string `json:"code,omitempty"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// APIError represents an error response returned by the Plunk Next API.
type APIError struct {
	HTTPStatus  int          `json:"statusCode"`
	Code        string       `json:"code"`
	Message     string       `json:"message"`
	RequestID   string       `json:"requestId,omitempty"`
	Suggestion  string       `json:"suggestion,omitempty"`
	FieldErrors []FieldError `json:"errors,omitempty"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("plunk: API error (%d, %s): %s", e.HTTPStatus, e.Code, e.Message)
}

func (e *APIError) Unwrap() error { return ErrAPI }

// StatusCode returns the HTTP status code for Laravel error rendering.
func (e *APIError) StatusCode() int { return http.StatusBadGateway }

// Permanent reports whether retrying this API rejection cannot succeed (4xx except 408/409/429).
func (e *APIError) Permanent() bool {
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
		e.HTTPStatus != http.StatusConflict &&
		e.HTTPStatus != http.StatusTooManyRequests
}

// Sender represents the Plunk Next `from` field.
//
// Plunk Next rejects RFC 5322 `"Display Name <email@domain>"` strings with HTTP 422,
// requiring either a bare email string or `{"email":"...","name":"..."}`.
type Sender struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// IsZero reports whether the sender has no email set.
func (s Sender) IsZero() bool {
	return strings.TrimSpace(s.Email) == ""
}

// Normalize separates embedded RFC 5322 `"Display Name <email@domain>"` values
// and trims display names so Plunk Next never receives invalid from strings.
func (s Sender) Normalize() Sender {
	return NormalizeSender(s.Email, s.Name)
}

// MarshalJSON encodes Sender as a bare JSON string when Name is empty, or an
// object `{"email":"...","name":"..."}` when Name is set.
func (s Sender) MarshalJSON() ([]byte, error) {
	norm := s.Normalize()
	if norm.Name == "" {
		return json.Marshal(norm.Email)
	}
	return json.Marshal(struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}{Email: norm.Email, Name: norm.Name})
}

// UnmarshalJSON accepts either a bare email string or `{"email":"...","name":"..."}`.
func (s *Sender) UnmarshalJSON(data []byte) error {
	var bare string
	if err := json.Unmarshal(data, &bare); err == nil {
		*s = ParseSender(bare)
		return nil
	}
	var obj struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	*s = NormalizeSender(obj.Email, obj.Name)
	return nil
}

// NormalizeSender normalizes an address (bare email or `"Display Name <email>"`)
// and fallback display name into a Plunk Sender.
func NormalizeSender(address, name string) Sender {
	addr := mailkit.NormalizeFrom(address, name)
	return Sender{Email: addr.Email, Name: addr.Name}
}

// ParseSender parses a plain email or RFC 5322 display-name address into Sender.
func ParseSender(raw string) Sender {
	return NormalizeSender(raw, "")
}

// SenderFromAddress builds a normalized Sender from a mailkit.Address.
func SenderFromAddress(addr mailkit.Address) Sender {
	return NormalizeSender(addr.Email, addr.Name)
}

// SenderFromLaravelAddress builds a normalized Sender from a go.laravel.com/mail.Address.
func SenderFromLaravelAddress(addr mail.Address) Sender {
	return NormalizeSender(addr.Email, addr.Name)
}

// SubscribedOption is a go.laravel.com/mail.TransportOption controlling Plunk
// contact subscription status for a single Laravel email.
type SubscribedOption struct {
	Subscribed bool `json:"subscribed"`
}

// TransportOption implements go.laravel.com/mail.TransportOption.
func (SubscribedOption) TransportOption() string { return "plunk.subscribed" }

// SendRequest is the payload for Plunk Next POST /v1/send.
type SendRequest struct {
	To             []string          `json:"to"`
	Subject        string            `json:"subject"`
	Body           string            `json:"body"`
	From           *Sender           `json:"from,omitempty"`
	Reply          string            `json:"reply,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Subscribed     *bool             `json:"subscribed,omitempty"`
	IdempotencyKey string            `json:"-"`
}

// SentContact represents the contact portion of a Plunk send response item.
type SentContact struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// SentEmail represents a delivered email item returned by POST /v1/send.
type SentEmail struct {
	Contact SentContact `json:"contact"`
	Email   string      `json:"email"`
}

// SendResult is the successful data payload returned by POST /v1/send.
type SendResult struct {
	Emails    []SentEmail `json:"emails"`
	Timestamp string      `json:"timestamp"`
}

// FirstMessageID returns the first provider message ID returned by Plunk, or "".
func (r SendResult) FirstMessageID() string {
	if len(r.Emails) == 0 {
		return ""
	}
	return strings.TrimSpace(r.Emails[0].Email)
}

// TrackEventRequest is the payload for POST /v1/track.
type TrackEventRequest struct {
	Event      string         `json:"event"`
	Email      string         `json:"email"`
	Subscribed *bool          `json:"subscribed,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

// TrackEventResult is the response returned by POST /v1/track.
type TrackEventResult struct {
	Contact   string `json:"contact,omitempty"`
	Event     string `json:"event,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

// ContactRequest is the payload for POST /v1/contacts.
type ContactRequest struct {
	Email      string         `json:"email"`
	Subscribed bool           `json:"subscribed"`
	Data       map[string]any `json:"data,omitempty"`
}

// Contact is returned by Plunk contact endpoints.
type Contact struct {
	ID         string         `json:"id"`
	Email      string         `json:"email"`
	Subscribed bool           `json:"subscribed"`
	Data       map[string]any `json:"data,omitempty"`
}

var _ mail.TransportOption = SubscribedOption{}
