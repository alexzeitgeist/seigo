package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nuxencs/seigo/internal/auth"
	"github.com/rs/zerolog"
)

const (
	defaultAddress     = "127.0.0.1:7346"
	defaultDatabaseURL = "sqlite://./seigo.db"
	defaultKeyFile     = "./seigo.key"
	defaultSessionTTL  = 7 * 24 * time.Hour
	minimumSessionTTL  = time.Hour
	maximumSessionTTL  = 30 * 24 * time.Hour
)

type Config struct {
	Address         string
	DatabaseURL     string
	SessionTTL      time.Duration
	CookieSecure    bool
	SecretKeyFile   string
	LogLevel        zerolog.Level
	AuthEnvironment *auth.LoginConfig
	// ProgressInterval is how long playback progress webhooks for one item are
	// collected before it is refreshed: zero adapts to the event cadence, a
	// negative value ignores progress events.
	ProgressInterval time.Duration
	// RunRetention is how long finished runs stay in the history; zero keeps them.
	RunRetention time.Duration
}

const (
	minimumProgressInterval = 30 * time.Second
	maximumProgressInterval = time.Hour
	minimumRunRetention     = 24 * time.Hour
)

func Load() (Config, error) {
	databaseURL, _, err := lookupValue("SEIGO_DATABASE_URL")
	if err != nil {
		return Config{}, err
	}
	if databaseURL = strings.TrimSpace(databaseURL); databaseURL == "" {
		databaseURL = defaultDatabaseURL
	}
	config := Config{
		Address:       valueOrDefault("SEIGO_ADDR", defaultAddress),
		DatabaseURL:   databaseURL,
		SessionTTL:    defaultSessionTTL,
		SecretKeyFile: valueOrDefault("SEIGO_SECRET_KEY_FILE", defaultKeyFile),
		LogLevel:      zerolog.InfoLevel,
	}

	if raw := strings.TrimSpace(os.Getenv("SEIGO_LOG_LEVEL")); raw != "" {
		level, err := zerolog.ParseLevel(raw)
		if err != nil {
			return Config{}, fmt.Errorf("parse SEIGO_LOG_LEVEL: %w", err)
		}
		config.LogLevel = level
	}

	if raw := strings.TrimSpace(os.Getenv("SEIGO_SESSION_TTL")); raw != "" {
		ttl, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("parse SEIGO_SESSION_TTL: %w", err)
		}
		if ttl < minimumSessionTTL || ttl > maximumSessionTTL {
			return Config{}, fmt.Errorf("SEIGO_SESSION_TTL must be between %s and %s", minimumSessionTTL, maximumSessionTTL)
		}
		config.SessionTTL = ttl
	}

	if raw := strings.TrimSpace(os.Getenv("SEIGO_COOKIE_SECURE")); raw != "" {
		secure, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("parse SEIGO_COOKIE_SECURE: %w", err)
		}
		config.CookieSecure = secure
	}

	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("SEIGO_PROGRESS_INTERVAL"))); raw != "" {
		if raw == "off" {
			config.ProgressInterval = -1
		} else {
			interval, err := time.ParseDuration(raw)
			if err != nil {
				return Config{}, fmt.Errorf("parse SEIGO_PROGRESS_INTERVAL: %w", err)
			}
			if interval < minimumProgressInterval || interval > maximumProgressInterval {
				return Config{}, fmt.Errorf("SEIGO_PROGRESS_INTERVAL must be off or between %s and %s", minimumProgressInterval, maximumProgressInterval)
			}
			config.ProgressInterval = interval
		}
	}

	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("SEIGO_RUN_RETENTION"))); raw != "" {
		retention, err := parseDays(raw)
		if err != nil {
			return Config{}, fmt.Errorf("parse SEIGO_RUN_RETENTION: %w", err)
		}
		if retention < minimumRunRetention {
			return Config{}, fmt.Errorf("SEIGO_RUN_RETENTION must be at least %s", minimumRunRetention)
		}
		config.RunRetention = retention
	}

	if !strings.HasPrefix(config.DatabaseURL, "sqlite://") &&
		!strings.HasPrefix(config.DatabaseURL, "postgres://") &&
		!strings.HasPrefix(config.DatabaseURL, "postgresql://") {
		return Config{}, fmt.Errorf("SEIGO_DATABASE_URL must use sqlite, postgres, or postgresql scheme")
	}

	authentication, err := loadAuthentication()
	if err != nil {
		return Config{}, err
	}
	config.AuthEnvironment = authentication
	return config, nil
}

// parseDays parses a Go duration, or a whole number of days written as "90d".
func parseDays(raw string) (time.Duration, error) {
	if days, found := strings.CutSuffix(raw, "d"); found {
		count, err := strconv.Atoi(days)
		if err != nil || count < 0 {
			return 0, fmt.Errorf("invalid number of days %q", raw)
		}
		return time.Duration(count) * 24 * time.Hour, nil
	}
	return time.ParseDuration(raw)
}

func loadAuthentication() (*auth.LoginConfig, error) {
	clientSecret, present, err := lookupValue("SEIGO_OIDC_CLIENT_SECRET")
	if err != nil {
		return nil, err
	}
	keys := []string{"SEIGO_OIDC_ISSUER_URL", "SEIGO_OIDC_CLIENT_ID", "SEIGO_OIDC_SUBJECT", "SEIGO_OIDC_PUBLIC_URL", "SEIGO_OIDC_NAME", "SEIGO_PASSWORD_LOGIN_ENABLED"}
	for _, key := range keys {
		if _, exists := os.LookupEnv(key); exists {
			present = true
		}
	}
	if !present {
		return nil, nil
	}
	config := &auth.LoginConfig{PasswordEnabled: true, OIDC: &auth.OIDCConfig{
		Name:         valueOrDefault("SEIGO_OIDC_NAME", "OpenID Connect"),
		IssuerURL:    strings.TrimSpace(os.Getenv("SEIGO_OIDC_ISSUER_URL")),
		ClientID:     strings.TrimSpace(os.Getenv("SEIGO_OIDC_CLIENT_ID")),
		ClientSecret: clientSecret,
		Subject:      os.Getenv("SEIGO_OIDC_SUBJECT"),
		PublicURL:    strings.TrimSpace(os.Getenv("SEIGO_OIDC_PUBLIC_URL")),
	}}
	if raw, exists := os.LookupEnv("SEIGO_PASSWORD_LOGIN_ENABLED"); exists {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("SEIGO_PASSWORD_LOGIN_ENABLED must be true or false")
		}
		config.PasswordEnabled = value
	}
	if err := config.OIDC.Validate(true); err != nil {
		return nil, fmt.Errorf("invalid environment authentication configuration: %w", err)
	}
	return config, nil
}

// lookupValue reads key, or the file named by key_FILE for secrets mounted by
// Docker or another secret manager. The boolean reports whether either is set.
func lookupValue(key string) (string, bool, error) {
	value, direct := os.LookupEnv(key)
	path, fromFile := os.LookupEnv(key + "_FILE")
	if !fromFile {
		return value, direct, nil
	}
	if direct {
		return "", true, fmt.Errorf("set %s or %s_FILE, not both", key, key)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", true, fmt.Errorf("read %s_FILE: %w", key, err)
	}
	// Secret files usually end with a newline that is not part of the value.
	value = strings.TrimRight(string(contents), "\r\n")
	if value == "" {
		return "", true, fmt.Errorf("%s_FILE names an empty file", key)
	}
	return value, true, nil
}

func valueOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
