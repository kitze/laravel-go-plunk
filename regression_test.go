package plunk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"go.laravel.com/mail"

	mailkit "github.com/kitze/laravel-go-mail-kit"
	"github.com/kitze/laravel-go-plunk"
)

func newTestServerClient(t *testing.T, handler http.HandlerFunc) *plunk.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = srv.URL
	cfg.AllowInsecureAPIURL = true
	return plunk.NewClient(cfg)
}

func TestFlatAndEnvelopedContactDecoding(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want plunk.Contact
	}{
		{
			name: "flat-with-metadata",
			body: `{"id":"cnt_123","email":"alice@example.com","subscribed":true,"data":{"plan":"pro","seats":5}}`,
			want: plunk.Contact{
				ID:         "cnt_123",
				Email:      "alice@example.com",
				Subscribed: true,
				Data:       map[string]any{"plan": "pro", "seats": float64(5)},
			},
		},
		{
			name: "flat-with-empty-metadata",
			body: `{"id":"cnt_124","email":"bob@example.com","subscribed":false,"data":{}}`,
			want: plunk.Contact{
				ID:         "cnt_124",
				Email:      "bob@example.com",
				Subscribed: false,
				Data:       map[string]any{},
			},
		},
		{
			name: "flat-with-success-and-metadata",
			body: `{"success":true,"id":"cnt_125","email":"carol@example.com","subscribed":true,"data":{"tier":"gold"}}`,
			want: plunk.Contact{
				ID:         "cnt_125",
				Email:      "carol@example.com",
				Subscribed: true,
				Data:       map[string]any{"tier": "gold"},
			},
		},
		{
			name: "enveloped-with-metadata",
			body: `{"success":true,"data":{"id":"cnt_126","email":"dave@example.com","subscribed":true,"data":{"plan":"enterprise"}}}`,
			want: plunk.Contact{
				ID:         "cnt_126",
				Email:      "dave@example.com",
				Subscribed: true,
				Data:       map[string]any{"plan": "enterprise"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			got, err := client.UpsertContact(context.Background(), plunk.ContactRequest{
				Email:      tc.want.Email,
				Subscribed: tc.want.Subscribed,
			})
			if err != nil {
				t.Fatalf("UpsertContact: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UpsertContact = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestFlexibleResponseRejectsMalformedErrorsTypeErrorsAndUnrecognizedBodies(t *testing.T) {
	t.Parallel()

	malformedErrorBodies := []struct {
		name string
		body string
	}{
		{"string-error", `{"success":false,"error":"Contact update failed"}`},
		{"array-error", `{"success":false,"error":["bad request"]}`},
		{"numeric-error", `{"success":false,"error":500}`},
		{"malformed-object-error", `{"success":false,"error":{"code":123,"message":["nope"]}}`},
		{"error-without-success", `{"error":"something broke"}`},
		{"non-bool-success", `{"success":"true","id":"cnt_1","email":"a@example.com"}`},
		{"null-success", `{"success":null,"id":"cnt_1","email":"a@example.com"}`},
	}

	for _, tc := range malformedErrorBodies {
		t.Run("error/"+tc.name, func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			})
			if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{Event: "ev", Email: "a@example.com"}); !errors.Is(err, plunk.ErrAPI) {
				t.Fatalf("TrackEvent(%s) err=%v, want ErrAPI", tc.body, err)
			}
			if _, err := client.UpsertContact(context.Background(), plunk.ContactRequest{Email: "a@example.com"}); !errors.Is(err, plunk.ErrAPI) {
				t.Fatalf("UpsertContact(%s) err=%v, want ErrAPI", tc.body, err)
			}
		})
	}

	typeErrorTrack := []string{
		`{"success":true,"contact":123,"event":"signup"}`,
		`{"success":true,"contact":"cnt_1","event":456}`,
		`{"contact":123,"event":"signup"}`,
	}
	for i, body := range typeErrorTrack {
		t.Run(fmt.Sprintf("track-type-error/%d", i), func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			})
			_, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{Event: "ev", Email: "a@example.com"})
			var apiErr *plunk.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "UNEXPECTED_RESPONSE" {
				t.Fatalf("TrackEvent(%s) err=%v, want APIError(UNEXPECTED_RESPONSE)", body, err)
			}
		})
	}

	typeErrorContact := []string{
		`{"success":true,"email":123}`,
		`{"success":true,"subscribed":"yes"}`,
		`{"id":"cnt_1","email":"a@example.com","subscribed":"yes"}`,
	}
	for i, body := range typeErrorContact {
		t.Run(fmt.Sprintf("contact-type-error/%d", i), func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			})
			_, err := client.UpsertContact(context.Background(), plunk.ContactRequest{Email: "a@example.com"})
			var apiErr *plunk.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "UNEXPECTED_RESPONSE" {
				t.Fatalf("UpsertContact(%s) err=%v, want APIError(UNEXPECTED_RESPONSE)", body, err)
			}
		})
	}

	unrecognizedBodies := []string{
		`{}`,
		`null`,
		`{"message":"Service temporarily unavailable"}`,
		`{"data":{"unrelated":"value"}}`,
	}
	for i, body := range unrecognizedBodies {
		t.Run(fmt.Sprintf("unrecognized/%d", i), func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			})
			if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{Event: "ev", Email: "a@example.com"}); !errors.Is(err, plunk.ErrAPI) {
				t.Fatalf("TrackEvent(%s) err=%v, want ErrAPI", body, err)
			}
			if _, err := client.UpsertContact(context.Background(), plunk.ContactRequest{Email: "a@example.com"}); !errors.Is(err, plunk.ErrAPI) {
				t.Fatalf("UpsertContact(%s) err=%v, want ErrAPI", body, err)
			}
		})
	}
}

func TestSendPrioritizesExplicitErrorOverSuccessTrue(t *testing.T) {
	t.Parallel()

	client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"error":{"code":"RATE_LIMITED","message":"Quota exceeded","statusCode":429}}`))
	})

	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To: []string{"alice@example.com"}, Subject: "Hi", Body: "<p>Hi</p>",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("SendEmail err=%v, want ErrAPI", err)
	}
	if _, err := client.Send(context.Background(), mailkit.Message{
		From: mailkit.Addr("from@example.com"), To: []mailkit.Address{mailkit.Addr("alice@example.com")}, Subject: "Hi", HTML: "<p>Hi</p>",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("Client.Send err=%v, want ErrAPI", err)
	}
	if err := client.Transport().Send(context.Background(), &mail.Email{
		From: mail.Addr("from@example.com"), To: []mail.Address{mail.Addr("alice@example.com")}, Subject: "Hi", HTML: "<p>Hi</p>",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("Transport.Send err=%v, want ErrAPI", err)
	}
}

func TestHTTPStatusPrecedenceAndPermanentClassification(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		httpStatus    int
		bodyStatus    int
		wantStatus    int
		wantPermanent bool
	}{
		{"503-with-422-body", http.StatusServiceUnavailable, http.StatusUnprocessableEntity, http.StatusServiceUnavailable, false},
		{"422-with-500-body", http.StatusUnprocessableEntity, http.StatusInternalServerError, http.StatusUnprocessableEntity, true},
		{"429-with-400-body", http.StatusTooManyRequests, http.StatusBadRequest, http.StatusTooManyRequests, false},
		{"200-with-422-body", http.StatusOK, http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, true},
		{"200-with-out-of-range-body", http.StatusOK, 999, http.StatusOK, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.httpStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"error": map[string]any{
						"code":       "TEST_ERROR",
						"message":    "boom",
						"statusCode": tc.bodyStatus,
					},
				})
			})
			_, err := client.SendEmail(context.Background(), plunk.SendRequest{
				To: []string{"alice@example.com"}, Subject: "Hi", Body: "<p>Hi</p>",
			})
			var apiErr *plunk.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %v", err)
			}
			if apiErr.HTTPStatus != tc.wantStatus {
				t.Fatalf("HTTPStatus = %d, want %d", apiErr.HTTPStatus, tc.wantStatus)
			}
			if apiErr.Permanent() != tc.wantPermanent {
				t.Fatalf("Permanent() = %t, want %t", apiErr.Permanent(), tc.wantPermanent)
			}
		})
	}
}

func TestValidateAPIURLRejectsTrailingEmptyQueryAndAllowsPathPrefix(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"https://api.example.com?",
		"https://api.example.com/base?",
		"https://api.example.com?foo=bar",
		"https://api.example.com#frag",
	} {
		cfg := plunk.DefaultConfig("sk_test_123")
		cfg.APIURL = bad
		if got, err := cfg.ValidateAPIURL(); !errors.Is(err, plunk.ErrInvalidConfig) {
			t.Fatalf("ValidateAPIURL(%q) = (%q, %v), want ErrInvalidConfig", bad, got, err)
		}
	}

	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = "https://api.example.com/base/"
	got, err := cfg.ValidateAPIURL()
	if err != nil || got != "https://api.example.com/base" {
		t.Fatalf("ValidateAPIURL(path prefix) = (%q, %v), want (%q, nil)", got, err, "https://api.example.com/base")
	}
}

func TestDirectMethodsNormalizeTrimmedInputsWithoutMutatingCallerSlice(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var payloads []map[string]any
	client := newTestServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	})

	callerTo := []string{" alice@example.com ", "\tbob@example.com\n"}
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To:      callerTo,
		Reply:   " reply@example.com ",
		Subject: "Trim",
		Body:    "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("SendEmail: %v", err)
	}
	if callerTo[0] != " alice@example.com " || callerTo[1] != "\tbob@example.com\n" {
		t.Fatalf("SendEmail mutated caller-owned To slice: %#v", callerTo)
	}

	if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{
		Event: "  user.signup  ",
		Email: "  alice@example.com  ",
	}); err != nil {
		t.Fatalf("TrackEvent: %v", err)
	}

	if _, err := client.UpsertContact(context.Background(), plunk.ContactRequest{
		Email:      "  alice@example.com  ",
		Subscribed: true,
	}); err != nil {
		t.Fatalf("UpsertContact: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 3 {
		t.Fatalf("expected 3 payloads, got %d", len(payloads))
	}
	wantTo := []any{"alice@example.com", "bob@example.com"}
	if !reflect.DeepEqual(payloads[0]["to"], wantTo) || payloads[0]["reply"] != "reply@example.com" {
		t.Fatalf("SendEmail payload = %#v", payloads[0])
	}
	if payloads[1]["event"] != "user.signup" || payloads[1]["email"] != "alice@example.com" {
		t.Fatalf("TrackEvent payload = %#v", payloads[1])
	}
	if payloads[2]["email"] != "alice@example.com" {
		t.Fatalf("UpsertContact payload = %#v", payloads[2])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingReader struct {
	prefix []byte
	read   bool
	err    error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.read && len(f.prefix) > 0 {
		f.read = true
		n := copy(p, f.prefix)
		return n, nil
	}
	return 0, f.err
}

func (f *failingReader) Close() error { return nil }

func TestResponseReadFailurePreservesHTTPStatus(t *testing.T) {
	t.Parallel()

	sentinelReadErr := errors.New("connection reset mid-body")

	t.Run("non-2xx-preserves-status-and-read-error", func(t *testing.T) {
		cfg := plunk.DefaultConfig("sk_test_123")
		cfg.APIURL = "https://api.example.com"
		cfg.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnprocessableEntity,
					Body:       &failingReader{prefix: []byte(`{"error":`), err: sentinelReadErr},
					Header:     make(http.Header),
				}, nil
			}),
		}
		client := plunk.NewClient(cfg)
		_, err := client.SendEmail(context.Background(), plunk.SendRequest{
			To: []string{"alice@example.com"}, Subject: "Hi", Body: "<p>Hi</p>",
		})
		var apiErr *plunk.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError for 422 read failure, got %v", err)
		}
		if apiErr.HTTPStatus != http.StatusUnprocessableEntity || apiErr.Code != "RESPONSE_READ_FAILED" || !apiErr.Permanent() {
			t.Fatalf("unexpected APIError: %#v", apiErr)
		}
		if !errors.Is(err, plunk.ErrAPI) || !errors.Is(err, plunk.ErrHTTP) || !errors.Is(err, sentinelReadErr) {
			t.Fatalf("expected ErrAPI, ErrHTTP, and underlying read error, got %v", err)
		}
	})

	t.Run("non-2xx-oversized-body-preserves-status", func(t *testing.T) {
		cfg := plunk.DefaultConfig("sk_test_123")
		cfg.APIURL = "https://api.example.com"
		cfg.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), (4<<20)+16))),
					Header:     make(http.Header),
				}, nil
			}),
		}
		client := plunk.NewClient(cfg)
		_, err := client.SendEmail(context.Background(), plunk.SendRequest{
			To: []string{"alice@example.com"}, Subject: "Hi", Body: "<p>Hi</p>",
		})
		var apiErr *plunk.APIError
		if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusBadRequest || !apiErr.Permanent() {
			t.Fatalf("expected permanent 400 APIError, got %#v (err=%v)", apiErr, err)
		}
		if !errors.Is(err, plunk.ErrHTTP) {
			t.Fatalf("expected ErrHTTP wrapped, got %v", err)
		}
	})

	t.Run("2xx-read-failure-remains-transport-error", func(t *testing.T) {
		cfg := plunk.DefaultConfig("sk_test_123")
		cfg.APIURL = "https://api.example.com"
		cfg.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       &failingReader{prefix: []byte(`{"success":`), err: sentinelReadErr},
					Header:     make(http.Header),
				}, nil
			}),
		}
		client := plunk.NewClient(cfg)
		_, err := client.SendEmail(context.Background(), plunk.SendRequest{
			To: []string{"alice@example.com"}, Subject: "Hi", Body: "<p>Hi</p>",
		})
		if errors.Is(err, plunk.ErrAPI) {
			t.Fatalf("2xx read failure should not be classified as ErrAPI, got %v", err)
		}
		if !errors.Is(err, plunk.ErrHTTP) || !errors.Is(err, sentinelReadErr) {
			t.Fatalf("expected ErrHTTP wrapping read error, got %v", err)
		}
	})
}
