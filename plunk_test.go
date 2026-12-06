package plunk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

	var lastPath, lastAuth, lastIdem string
	var lastPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastIdem = r.Header.Get("Idempotency-Key")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastPayload = body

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
	if lastPath != "/v1/send" || lastAuth != "Bearer sk_test_plunk_123" || lastIdem == "" {
		t.Fatalf("unexpected request metadata: path=%q auth=%q idem=%q", lastPath, lastAuth, lastIdem)
	}
	fromObj, ok := lastPayload["from"].(map[string]any)
	if !ok || fromObj["email"] != "hello@flavors.design" || fromObj["name"] != "Flavors" {
		t.Fatalf("expected structured from object, got %#v", lastPayload["from"])
	}
	if lastPayload["reply"] != "support@flavors.design" || lastPayload["subscribed"] != false {
		t.Fatalf("unexpected payload fields: %#v", lastPayload)
	}

	// 2. Plain text only wraps safely in HTML-escaped <pre>.
	err = mail.To(mail.Addr("bob@example.com")).Send(ctx, mail.Message{
		Subject: "Plain Only",
		Text:    "Hello <script>x</script>",
	})
	if err != nil {
		t.Fatalf("plain-text mail.Send failed: %v", err)
	}
	if bodyStr, _ := lastPayload["body"].(string); !strings.Contains(bodyStr, "&lt;script&gt;") {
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
