// Package plunk provides a Plunk Next HTTP API client, mailkit.Mailer,
// go.laravel.com/mail.Transport, event/contact helpers, and Laravel package.
package plunk

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"go.laravel.com/config"
)

const (
	DefaultAPIURL     = "https://next-api.useplunk.com"
	DefaultTimeout    = 15 * time.Second
	MinTimeout        = 1 * time.Second
	MaxTimeout        = 120 * time.Second
	DefaultMailerName = "plunk"
)

// Config holds settings for the Plunk Next client and Laravel package.
type Config struct {
	// SecretKey is the Plunk secret API key (PLUNK_SECRET_KEY), sent as
	// Authorization: Bearer <key> and always redacted in String/LogValue.
	SecretKey string
	// APIURL is the Plunk Next API base URL (PLUNK_API_URL).
	APIURL string
	// AllowInsecureAPIURL allows plain http:// ONLY for loopback hosts
	// (localhost, 127.0.0.1, ::1) during local development or testing.
	AllowInsecureAPIURL bool
	// Timeout is the HTTP request timeout clamped to 1s..=120s (default 15s).
	Timeout time.Duration
	// MailerName is the mailer name registered with Laravel (default "plunk").
	MailerName string
	// HTTPClient optionally overrides the HTTP client used for requests.
	HTTPClient *http.Client
}

// DefaultConfig returns a Config initialized with defaults and secretKey.
func DefaultConfig(secretKey string) Config {
	return Config{
		SecretKey:  secretKey,
		APIURL:     DefaultAPIURL,
		Timeout:    DefaultTimeout,
		MailerName: DefaultMailerName,
	}
}

// ConfigFromEnv populates Config from a Laravel *config.Env.
func ConfigFromEnv(env *config.Env) Config {
	cfg := DefaultConfig("")
	if env == nil {
		return cfg
	}
	cfg.SecretKey = env.String("PLUNK_SECRET_KEY", "")
	cfg.APIURL = env.String("PLUNK_API_URL", DefaultAPIURL)
	cfg.AllowInsecureAPIURL = env.Bool("PLUNK_ALLOW_INSECURE_API_URL", false)
	cfg.Timeout = time.Duration(env.Int("PLUNK_TIMEOUT_SECS", int(DefaultTimeout/time.Second))) * time.Second
	cfg.MailerName = env.String("PLUNK_MAILER_NAME", DefaultMailerName)
	return cfg
}

// String returns a safe debug summary with SecretKey and URL credentials redacted.
func (c Config) String() string {
	key := ""
	if strings.TrimSpace(c.SecretKey) != "" {
		key = "[REDACTED]"
	}
	return fmt.Sprintf("Config{SecretKey:%q, APIURL:%q, AllowInsecureAPIURL:%t, Timeout:%s, MailerName:%q}",
		key, sanitizeURLForDebug(c.APIURL), c.AllowInsecureAPIURL, c.Timeout, c.MailerName)
}

// GoString implements fmt.GoStringer with SecretKey redacted.
func (c Config) GoString() string { return c.String() }

// LogValue implements slog.LogValuer with SecretKey redacted.
func (c Config) LogValue() slog.Value {
	key := ""
	if strings.TrimSpace(c.SecretKey) != "" {
		key = "[REDACTED]"
	}
	return slog.GroupValue(
		slog.String("secret_key", key),
		slog.String("api_url", sanitizeURLForDebug(c.APIURL)),
		slog.Bool("allow_insecure_api_url", c.AllowInsecureAPIURL),
		slog.Duration("timeout", c.Timeout),
		slog.String("mailer_name", c.MailerName),
	)
}

// ValidateSecretKey returns the trimmed secret key or ErrInvalidConfig.
func (c Config) ValidateSecretKey() (string, error) {
	key := strings.TrimSpace(c.SecretKey)
	if key == "" {
		return "", fmt.Errorf("%w: PLUNK_SECRET_KEY is not configured", ErrInvalidConfig)
	}
	if strings.ContainsFunc(key, unicode.IsControl) {
		return "", fmt.Errorf("%w: PLUNK_SECRET_KEY must not contain control characters", ErrInvalidConfig)
	}
	return key, nil
}

// ValidateAPIURL validates and normalizes APIURL (without trailing slash).
func (c Config) ValidateAPIURL() (string, error) {
	raw := strings.TrimSpace(c.APIURL)
	if raw == "" {
		raw = DefaultAPIURL
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return "", fmt.Errorf("%w: PLUNK_API_URL must not contain control characters or whitespace", ErrInvalidConfig)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid PLUNK_API_URL: %v", ErrInvalidConfig, err)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w: PLUNK_API_URL must not contain embedded credentials", ErrInvalidConfig)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: PLUNK_API_URL must not contain a query string or fragment", ErrInvalidConfig)
	}
	host := parsed.Hostname()
	if host == "" {
		return "", fmt.Errorf("%w: PLUNK_API_URL must include a host", ErrInvalidConfig)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !c.AllowInsecureAPIURL || !isLoopbackHost(host) {
			return "", fmt.Errorf("%w: PLUNK_API_URL must use https:// (plain http:// is only allowed for loopback hosts when PLUNK_ALLOW_INSECURE_API_URL=true)", ErrInvalidConfig)
		}
	default:
		return "", fmt.Errorf("%w: PLUNK_API_URL scheme %q is not allowed; expected https", ErrInvalidConfig, parsed.Scheme)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

// EffectiveTimeout returns Timeout clamped to 1s..=120s.
func (c Config) EffectiveTimeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	if c.Timeout < MinTimeout {
		return MinTimeout
	}
	if c.Timeout > MaxTimeout {
		return MaxTimeout
	}
	return c.Timeout
}

// NormalizedMailerName returns the validated mailer name (falling back to "plunk").
func (c Config) NormalizedMailerName() string {
	trimmed := strings.TrimSpace(c.MailerName)
	if trimmed == "" || len(trimmed) > 64 {
		return DefaultMailerName
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return DefaultMailerName
		}
	}
	return trimmed
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sanitizeURLForDebug(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "[INVALID_URL]"
	}
	if parsed.User != nil {
		parsed.User = url.User("[REDACTED]")
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery = "[REDACTED]"
	}
	parsed.Fragment = ""
	return parsed.String()
}
