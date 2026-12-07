package plunk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.laravel.com/config"
	"go.laravel.com/mail"

	mailkit "github.com/kitze/laravel-go-mail-kit"
	"github.com/kitze/laravel-go-plunk"
)

func TestPlunkToleratesSuccessWithoutDataOrNullData(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var respStatus int
	var respBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, body := respStatus, respBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = srv.URL
	cfg.AllowInsecureAPIURL = true
	client := plunk.NewClient(cfg)

	for _, body := range []string{
		`{"success":true}`,
		`{"success":true,"data":null}`,
	} {
		mu.Lock()
		respStatus = http.StatusOK
		respBody = body
		mu.Unlock()

		res, err := client.SendEmail(context.Background(), plunk.SendRequest{
			To:      []string{"alice@example.com"},
			Subject: "Hello",
			Body:    "<p>Hi</p>",
		})
		if err != nil {
			t.Fatalf("SendEmail(%s) failed: %v", body, err)
		}
		if res.FirstMessageID() != "" {
			t.Fatalf("SendEmail(%s) expected empty message ID, got %q", body, res.FirstMessageID())
		}

		mkRes, err := client.Send(context.Background(), mailkit.Message{
			From:    mailkit.Addr("noreply@example.com"),
			To:      []mailkit.Address{mailkit.Addr("alice@example.com")},
			Subject: "Hello",
			HTML:    "<p>Hi</p>",
		})
		if err != nil || mkRes.Provider != "plunk" {
			t.Fatalf("Client.Send(%s) = (%+v, %v)", body, mkRes, err)
		}

		if err := client.Transport().Send(context.Background(), &mail.Email{
			From:    mail.Addr("noreply@example.com"),
			To:      []mail.Address{mail.Addr("alice@example.com")},
			Subject: "Hello",
			HTML:    "<p>Hi</p>",
		}); err != nil {
			t.Fatalf("Transport.Send(%s) failed: %v", body, err)
		}

		if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{
			Event: "user.signed_up",
			Email: "alice@example.com",
		}); err != nil {
			t.Fatalf("TrackEvent(%s) failed: %v", body, err)
		}

		if _, err := client.UpsertContact(context.Background(), plunk.ContactRequest{
			Email:      "alice@example.com",
			Subscribed: true,
		}); err != nil {
			t.Fatalf("UpsertContact(%s) failed: %v", body, err)
		}
	}

	// Non-2xx with {"success":true} must still fail!
	mu.Lock()
	respStatus = http.StatusInternalServerError
	respBody = `{"success":true}`
	mu.Unlock()
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To: []string{"alice@example.com"}, Subject: "Fail", Body: "<p>x</p>",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("expected ErrAPI on HTTP 500 with success=true, got %v", err)
	}
	if _, err := client.TrackEvent(context.Background(), plunk.TrackEventRequest{
		Event: "ev", Email: "alice@example.com",
	}); !errors.Is(err, plunk.ErrAPI) {
		t.Fatalf("expected ErrAPI on HTTP 500 TrackEvent, got %v", err)
	}
}

func TestPlunkAutoUUIDIdempotencyKeyFallback(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var keys []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(srv.Close)

	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = srv.URL
	cfg.AllowInsecureAPIURL = true
	client := plunk.NewClient(cfg)

	// 1. Omitted key auto-generates unique valid UUIDs on SendEmail, Client.Send, and Transport.Send.
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To: []string{"a@example.com"}, Subject: "1", Body: "<p>1</p>",
	}); err != nil {
		t.Fatalf("SendEmail 1: %v", err)
	}
	if _, err := client.Send(context.Background(), mailkit.Message{
		To: []mailkit.Address{mailkit.Addr("a@example.com")}, Subject: "2", HTML: "<p>2</p>",
	}); err != nil {
		t.Fatalf("Client.Send 2: %v", err)
	}
	if err := client.Transport().Send(context.Background(), &mail.Email{
		To: []mail.Address{mail.Addr("a@example.com")}, Subject: "3", HTML: "<p>3</p>",
	}); err != nil {
		t.Fatalf("Transport.Send 3: %v", err)
	}

	// 2. Explicit key is preserved verbatim.
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To:             []string{"a@example.com"},
		Subject:        "4",
		Body:           "<p>4</p>",
		IdempotencyKey: "  explicit-order-42  ",
	}); err != nil {
		t.Fatalf("SendEmail 4: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(keys))
	}
	seen := map[string]bool{}
	for i := range 3 {
		if _, err := uuid.Parse(keys[i]); err != nil {
			t.Fatalf("call %d Idempotency-Key %q is not a valid UUID: %v", i, keys[i], err)
		}
		if seen[keys[i]] {
			t.Fatalf("duplicate auto-generated UUID %q", keys[i])
		}
		seen[keys[i]] = true
	}
	if keys[3] != "explicit-order-42" {
		t.Fatalf("explicit Idempotency-Key = %q, want %q", keys[3], "explicit-order-42")
	}
}

func TestPlunkFromDefaultsAndDisplayNameNormalization(t *testing.T) {
	t.Parallel()

	// 1. Env precedence: PLUNK_FROM_ADDRESS > PLUNK_FROM > EMAIL_FROM > MAIL_FROM_ADDRESS.
	env1 := config.NewEnv(map[string]string{
		"MAIL_FROM_ADDRESS": "mail@example.com",
		"MAIL_FROM_NAME":    "Mail Name",
		"PLUNK_FROM":        "Plunk Brand <plunk@example.com>",
	})
	cfg1 := plunk.ConfigFromEnv(env1)
	from1 := cfg1.DefaultFrom()
	if from1.Email != "plunk@example.com" || from1.Name != "Plunk Brand" {
		t.Fatalf("cfg1.DefaultFrom() = %+v, want {Name:Plunk Brand Email:plunk@example.com}", from1)
	}

	env2 := config.NewEnv(map[string]string{
		"MAIL_FROM_ADDRESS": "hello@example.com",
		"MAIL_FROM_NAME":    "Separate Name",
	})
	cfg2 := plunk.ConfigFromEnv(env2)
	from2 := cfg2.DefaultFrom()
	if from2.Email != "hello@example.com" || from2.Name != "Separate Name" {
		t.Fatalf("cfg2.DefaultFrom() = %+v, want {Name:Separate Name Email:hello@example.com}", from2)
	}

	// 2. Direct Sender{Email: "Name <addr>"} marshals as object (never RFC 5322 string).
	raw, err := json.Marshal(plunk.Sender{Email: "Sizzy <contact@sizzy.co>"})
	if err != nil {
		t.Fatalf("marshal Sender: %v", err)
	}
	if string(raw) != `{"email":"contact@sizzy.co","name":"Sizzy"}` {
		t.Fatalf("normalized Sender JSON = %s", raw)
	}

	// 3. End-to-end send tests: default applied when omitted, embedded display name normalized on Client.Send & SendEmail & Transport.Send.
	var mu sync.Mutex
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(srv.Close)

	cfg := plunk.DefaultConfig("sk_test_123")
	cfg.APIURL = srv.URL
	cfg.AllowInsecureAPIURL = true
	cfg.FromAddress = "hello@kaching.app"
	cfg.FromName = "Kaching"
	client := plunk.NewClient(cfg)

	// (a) SendEmail with nil From uses Config default.
	if _, err := client.SendEmail(context.Background(), plunk.SendRequest{
		To: []string{"u@example.com"}, Subject: "Default", Body: "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("SendEmail default from: %v", err)
	}

	// (b) Client.Send with embedded display name inside mailkit.Addr(...).
	if _, err := client.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr(`"Perkz Team" <hi@perkz.to>`),
		To:      []mailkit.Address{mailkit.Addr("u@example.com")},
		Subject: "Embedded",
		HTML:    "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("Client.Send embedded from: %v", err)
	}

	// (c) Transport.Send with zero email.From uses Config default.
	if err := client.Transport().Send(context.Background(), &mail.Email{
		To:      []mail.Address{mail.Addr("u@example.com")},
		Subject: "Transport default",
		HTML:    "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("Transport.Send default from: %v", err)
	}

	// (d) Client with NO default From omits "from" field completely.
	noDefCfg := plunk.DefaultConfig("sk_test_123")
	noDefCfg.APIURL = srv.URL
	noDefCfg.AllowInsecureAPIURL = true
	noDefClient := plunk.NewClient(noDefCfg)
	if err := noDefClient.Transport().Send(context.Background(), &mail.Email{
		To:      []mail.Address{mail.Addr("u@example.com")},
		Subject: "No default",
		HTML:    "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("Transport.Send no default from: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 4 {
		t.Fatalf("expected 4 payloads, got %d", len(payloads))
	}

	checkFromObj := func(idx int, wantEmail, wantName string) {
		t.Helper()
		obj, ok := payloads[idx]["from"].(map[string]any)
		if !ok || obj["email"] != wantEmail || obj["name"] != wantName {
			t.Fatalf("payload[%d].from = %#v, want {email:%q name:%q}", idx, payloads[idx]["from"], wantEmail, wantName)
		}
	}
	checkFromObj(0, "hello@kaching.app", "Kaching")
	checkFromObj(1, "hi@perkz.to", "Perkz Team")
	checkFromObj(2, "hello@kaching.app", "Kaching")
	if _, exists := payloads[3]["from"]; exists {
		t.Fatalf("payload[3] expected omitted from, got %#v", payloads[3]["from"])
	}
}
