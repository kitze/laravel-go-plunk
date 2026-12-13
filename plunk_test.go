package plunk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/mail"

	"github.com/kitze/laravel-go-mail-kit"
	"github.com/kitze/laravel-go-plunk"
)

func TestSenderSerializationAndTextEscaping(t *testing.T) {
	t.Parallel()

	named := plunk.ParseSender(`"Flavors Team" <hello@flavors.design>`)
	if named.Email != "hello@flavors.design" || named.Name != "Flavors Team" {
		t.Fatalf("unexpected named sender: %+v", named)
	}
	rawNamed, err := json.Marshal(named)
	if err != nil {
		t.Fatalf("marshal named sender: %v", err)
	}
	if string(rawNamed) != `{"email":"hello@flavors.design","name":"Flavors Team"}` {
		t.Fatalf("unexpected named JSON: %s", rawNamed)
	}

	bare := plunk.ParseSender("hello@flavors.design")
	rawBare, err := json.Marshal(bare)
	if err != nil {
		t.Fatalf("marshal bare sender: %v", err)
	}
	if string(rawBare) != `"hello@flavors.design"` {
		t.Fatalf("unexpected bare JSON: %s", rawBare)
	}

	escaped := plunk.TextToHTML(`Hi <script>alert(1)</script> & "friends"`)
	if !strings.HasPrefix(escaped, "<pre ") || !strings.Contains(escaped, "&lt;script&gt;") || strings.Contains(escaped, "<script>") {
		t.Fatalf("unexpected TextToHTML output: %s", escaped)
	}
}

func TestConfigValidationAndRedaction(t *testing.T) {
	t.Parallel()

	cfg := plunk.DefaultConfig("sk_live_super_secret")
	if strings.Contains(cfg.String(), "sk_live_super_secret") || !strings.Contains(cfg.String(), "[REDACTED]") {
		t.Fatalf("secret leaked in Config.String(): %s", cfg.String())
	}

	cfg.APIURL = "http://evil.example.com"
	if _, err := cfg.ValidateAPIURL(); err == nil {
		t.Fatal("expected error for non-loopback http URL")
	}

	cfg.APIURL = "http://127.0.0.1:3005"
	if _, err := cfg.ValidateAPIURL(); err == nil {
		t.Fatal("expected error for loopback http URL without opt-in")
	}
	cfg.AllowInsecureAPIURL = true
	if got, err := cfg.ValidateAPIURL(); err != nil || got != "http://127.0.0.1:3005" {
		t.Fatalf("expected loopback http allowed, got (%q, %v)", got, err)
	}

	cfg.APIURL = "https://user:pass@next-api.useplunk.com"
	if _, err := cfg.ValidateAPIURL(); err == nil {
		t.Fatal("expected error for embedded credentials")
	}
}

func TestLaravelTransportAndClientEndpoints(t *testing.T) {
	t.Parallel()

	type capturedRequest struct {
		path    string
		auth    string
		idem    string
		payload map[string]any
	}
	var reqMu sync.Mutex
	var lastReq capturedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqMu.Lock()
		lastReq = capturedRequest{
			path:    r.URL.Path,
			auth:    r.Header.Get("Authorization"),
			idem:    r.Header.Get("Idempotency-Key"),
			payload: body,
		}
		reqMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/send":
			if to, _ := body["to"].([]any); len(to) > 0 && to[0] == "bad@example.com" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"error": map[string]any{
						"code":       "VALIDATION_ERROR",
						"message":    "Invalid sender domain",
						"statusCode": 422,
						"requestId":  "req_123",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"emails": []map[string]any{{
						"contact": map[string]any{"id": "cnt_1", "email": "alice@example.com"},
						"email":   "eml_plunk_999",
					}},
					"timestamp": "2026-12-05T10:00:00Z",
				},
			})
		case "/v1/track":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":   true,
				"contact":   "cnt_99",
				"event":     "user.upgraded",
				"timestamp": "2026-12-05T10:00:00Z",
			})
		case "/v1/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"id":         "cnt_99",
					"email":      "pro@example.com",
					"subscribed": true,
					"data":       map[string]any{"plan": "pro"},
				},
			})
		case "/v1/contacts/subscribe", "/v1/contacts/unsubscribe":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	env := config.NewEnv(map[string]string{
		"APP_ENV":                      string(config.Testing),
		"APP_KEY":                      "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"APP_NAME":                     "Flavors",
		"CACHE_STORE":                  "memory",
		"SESSION_DRIVER":               "memory",
		"MAIL_MAILER":                  "plunk",
		"MAIL_FROM_ADDRESS":            "hello@flavors.design",
		"MAIL_FROM_NAME":               "Flavors",
		"PLUNK_SECRET_KEY":             "sk_test_plunk_123",
		"PLUNK_API_URL":                srv.URL,
		"PLUNK_ALLOW_INSECURE_API_URL": "true",
	})
	app, err := laravel.New(laravel.Options{
		Config:   config.FromEnv(env),
		Env:      env,
		Packages: []laravel.Package{plunk.New()},
	})
	if err != nil {
		t.Fatalf("laravel.New failed: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	ctx := app.Context(context.Background())

	getLastReq := func() capturedRequest {
		reqMu.Lock()
		defer reqMu.Unlock()
		return lastReq
	}

	// 1. Send through Laravel mail.To(...).Send with Plunk SubscribedOption.
	err = mail.To(mail.Addr("alice@example.com")).Send(ctx, mail.Message{
		Subject: "Welcome to Flavors",
		HTML:    "<h1>Hello</h1>",
		ReplyTo: []mail.Address{mail.Addr("support@flavors.design")},
		Headers: map[string]string{"X-App": "flavors"},
		Options: []mail.TransportOption{plunk.SubscribedOption{Subscribed: false}},
	})
	if err != nil {
		t.Fatalf("mail.Send via plunk failed: %v", err)
	}
	got := getLastReq()
	if got.path != "/v1/send" || got.auth != "Bearer sk_test_plunk_123" || got.idem == "" {
		t.Fatalf("unexpected request metadata: path=%q auth=%q idem=%q", got.path, got.auth, got.idem)
	}
	fromObj, ok := got.payload["from"].(map[string]any)
	if !ok || fromObj["email"] != "hello@flavors.design" || fromObj["name"] != "Flavors" {
		t.Fatalf("expected structured from object, got %#v", got.payload["from"])
	}
	if got.payload["reply"] != "support@flavors.design" || got.payload["subscribed"] != false {
		t.Fatalf("unexpected payload fields: %#v", got.payload)
	}

	// 2. Plain text only wraps safely in HTML-escaped <pre>.
	err = mail.To(mail.Addr("bob@example.com")).Send(ctx, mail.Message{
		Subject: "Plain Only",
		Text:    "Hello <script>x</script>",
	})
	if err != nil {
		t.Fatalf("plain-text mail.Send failed: %v", err)
	}
	got = getLastReq()
	if bodyStr, _ := got.payload["body"].(string); !strings.Contains(bodyStr, "&lt;script&gt;") {
		t.Fatalf("expected escaped HTML pre body, got %q", bodyStr)
	}

	// 3. CC and attachments fail explicitly rather than silently dropping.
	err = mail.To(mail.Addr("bob@example.com")).CC(mail.Addr("cc@example.com")).Send(ctx, mail.Message{
		Subject: "With CC",
		Text:    "hi",
	})
	if !errors.Is(err, plunk.ErrUnsupportedFeature) {
		t.Fatalf("expected ErrUnsupportedFeature for CC, got %v", err)
	}
	err = mail.To(mail.Addr("bob@example.com")).Send(ctx, mail.Message{
		Subject:     "With Attachment",
		Text:        "hi",
		Attachments: []mail.Attachment{mail.AttachData([]byte("pdf"), "a.pdf")},
	})
	if !errors.Is(err, plunk.ErrUnsupportedFeature) {
		t.Fatalf("expected ErrUnsupportedFeature for attachment, got %v", err)
	}

	// 4. Direct mailkit.Mailer usage via plunk.From(ctx).
	client := plunk.From(ctx)
	res, err := client.Send(ctx, mailkit.Message{
		From:    mailkit.Addr("hello@flavors.design"),
		To:      []mailkit.Address{mailkit.Addr("alice@example.com")},
		Subject: "Via mailkit.Mailer",
		HTML:    "<p>Hi</p>",
	})
	if err != nil || res.ID != "eml_plunk_999" || res.Provider != "plunk" {
		t.Fatalf("unexpected mailkit.Mailer Send result: %+v, err=%v", res, err)
	}

	// 5. Error envelope decoding & Permanent() flag.
	_, err = client.SendEmail(ctx, plunk.SendRequest{
		To:      []string{"bad@example.com"},
		Subject: "Bad",
		Body:    "<p>Hi</p>",
	})
	var apiErr *plunk.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != 422 || apiErr.Code != "VALIDATION_ERROR" || apiErr.RequestID != "req_123" || !apiErr.Permanent() {
		t.Fatalf("unexpected APIError: %#v (err=%v)", apiErr, err)
	}

	// 6. TrackEvent, UpsertContact, Subscribe, Unsubscribe.
	sub := true
	tracked, err := client.TrackEvent(ctx, plunk.TrackEventRequest{
		Event:      "user.upgraded",
		Email:      "pro@example.com",
		Subscribed: &sub,
		Data:       map[string]any{"plan": "pro"},
	})
	if err != nil || tracked.Event != "user.upgraded" || tracked.Contact != "cnt_99" {
		t.Fatalf("unexpected TrackEvent result: %+v, err=%v", tracked, err)
	}

	contact, err := client.UpsertContact(ctx, plunk.ContactRequest{
		Email:      "pro@example.com",
		Subscribed: true,
		Data:       map[string]any{"plan": "pro"},
	})
	if err != nil || contact.ID != "cnt_99" || !contact.Subscribed {
		t.Fatalf("unexpected UpsertContact result: %+v, err=%v", contact, err)
	}

	if err := client.Subscribe(ctx, "pro@example.com"); err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	if err := client.Unsubscribe(ctx, "pro@example.com"); err != nil {
		t.Fatalf("Unsubscribe failed: %v", err)
	}
}

func TestHardeningFlexibleErrorsValidationRedirectsTimeoutAndErrorWrap(t *testing.T) {
	t.Parallel()

	var respMu sync.Mutex
	var respBody string
	setRespBody := func(body string) {
		respMu.Lock()
		respBody = body
		respMu.Unlock()
	}
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Idempotency-Key") == "trigger-redirect" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if r.Header.Get("Idempotency-Key") == "stall" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		respMu.Lock()
		body := respBody
		respMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	// Custom HTTPClient with nil CheckRedirect and 0 Timeout must still refuse redirects and enforce cfg.Timeout.
	callerHC := &http.Client{}
	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = srv.URL
	cfg.AllowInsecureAPIURL = true
	cfg.Timeout = time.Second
	cfg.HTTPClient = callerHC
	client := plunk.NewClient(cfg)
	if callerHC.CheckRedirect != nil {
		t.Fatal("NewClient must not mutate caller-supplied http.Client")
	}

	// 1. Custom HTTPClient does not follow 307 redirect.
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To:             []string{"a@example.com"},
		Subject:        "Redir",
		Body:           "<p>Hi</p>",
		IdempotencyKey: "trigger-redirect",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("expected ErrAPI on 307 redirect, got %v", err)
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("expected 0 redirect hops, got %d", redirectHits.Load())
	}

	// 2. HTTP 200 {"success":false}, malformed data, and non-JSON HTML must fail explicitly.
	for _, body := range []string{
		`{"success":false}`,
		`{"success":true,"data":{"contact":123}}`,
		`<html>OK</html>`,
	} {
		setRespBody(body)
		if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{Event: "ev", Email: "a@example.com"}); !errors.Is(err, plunk.ErrAPI) {
			t.Fatalf("TrackEvent(%s) err=%v, want ErrAPI", body, err)
		}
	}
	for _, body := range []string{
		`{"success":false}`,
		`<html>OK</html>`,
	} {
		setRespBody(body)
		if err := client.Unsubscribe(context.Background(), "a@example.com"); !errors.Is(err, plunk.ErrAPI) {
			t.Fatalf("Unsubscribe(%s) err=%v, want ErrAPI", body, err)
		}
	}

	// 3. Client.Send validates Subject/Headers via mailkit and rejects multiple ReplyTo in both adapters.
	if _, err := client.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("from@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Bad\r\nBcc: evil@attacker.example",
		HTML:    "<p>Hi</p>",
	}); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("Client.Send CRLF subject err=%v, want mailkit.ErrInvalidMessage", err)
	}
	if _, err := client.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("from@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		ReplyTo: []mailkit.Address{mailkit.Addr("a@example.com"), mailkit.Addr("b@example.com")},
		Subject: "Multi Reply",
		HTML:    "<p>Hi</p>",
	}); !errors.Is(err, plunk.ErrUnsupportedFeature) {
		t.Fatalf("Client.Send multi ReplyTo err=%v, want ErrUnsupportedFeature", err)
	}
	if err := client.Transport().Send(context.Background(), &mail.Email{
		From:    mail.Addr("from@example.com"),
		To:      []mail.Address{mail.Addr("to@example.com")},
		ReplyTo: []mail.Address{mail.Addr("a@example.com"), mail.Addr("b@example.com")},
		Subject: "Multi Reply",
		HTML:    "<p>Hi</p>",
	}); !errors.Is(err, plunk.ErrUnsupportedFeature) {
		t.Fatalf("Transport.Send multi ReplyTo err=%v, want ErrUnsupportedFeature", err)
	}

	// 4. Context cancellation identity preserved via %w wrapping, and cfg.Timeout caps longer parent deadline.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err := client.SendEmail(canceledCtx, plunk.SendRequest{To: []string{"a@example.com"}, Subject: "X", Body: "Y"})
	if !errors.Is(err, plunk.ErrHTTP) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected both ErrHTTP and context.Canceled, got %v", err)
	}

	longCtx, cancelLong := context.WithTimeout(context.Background(), time.Hour)
	defer cancelLong()
	start := time.Now()
	_, err = client.SendEmail(longCtx, plunk.SendRequest{
		To:             []string{"a@example.com"},
		Subject:        "Stall",
		Body:           "Y",
		IdempotencyKey: "stall",
	})
	if !errors.Is(err, plunk.ErrHTTP) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded bounded by cfg.Timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("request exceeded cfg.Timeout=1s bound: took %s", elapsed)
	}
}
