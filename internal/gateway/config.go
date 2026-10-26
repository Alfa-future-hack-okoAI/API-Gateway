package gateway

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultMaxBodyBytes int64 = 25 << 20

type Config struct {
	ListenAddr string

	AccountURL        string
	BusinessImpactURL string
	InsightURL        string

	AllowedOrigins []string
	MaxBodyBytes   int64

	ConnectTimeout        time.Duration
	AccountTimeout        time.Duration
	BusinessImpactTimeout time.Duration
	InsightTimeout        time.Duration
	ReadHeaderTimeout     time.Duration
	ReadTimeout           time.Duration
	IdleTimeout           time.Duration
}

func LoadConfig() (Config, error) {
	cfg := Config{
		ListenAddr:            envOr("LISTEN_ADDR", "127.0.0.1:8088"),
		AccountURL:            os.Getenv("ACCOUNT_URL"),
		BusinessImpactURL:     os.Getenv("BUSINESS_IMPACT_URL"),
		InsightURL:            os.Getenv("INSIGHT_URL"),
		MaxBodyBytes:          defaultMaxBodyBytes,
		ConnectTimeout:        5 * time.Second,
		AccountTimeout:        60 * time.Second,
		BusinessImpactTimeout: 60 * time.Second,
		InsightTimeout:        210 * time.Second,
		ReadHeaderTimeout:     5 * time.Second,
		ReadTimeout:           120 * time.Second,
		IdleTimeout:           60 * time.Second,
	}

	for name, value := range map[string]string{
		"ACCOUNT_URL":         cfg.AccountURL,
		"BUSINESS_IMPACT_URL": cfg.BusinessImpactURL,
		"INSIGHT_URL":         cfg.InsightURL,
	} {
		if strings.TrimSpace(value) == "" {
			return Config{}, fmt.Errorf("%s is required", name)
		}
		if _, err := parseUpstreamURL(value); err != nil {
			return Config{}, fmt.Errorf("%s must be an absolute http or https URL without userinfo, query, or fragment", name)
		}
	}

	if raw := strings.TrimSpace(os.Getenv("CORS_ORIGINS")); raw != "" {
		for _, origin := range strings.Split(raw, ",") {
			origin = strings.TrimSpace(origin)
			if origin == "" {
				continue
			}
			if _, err := parseOrigin(origin); err != nil {
				return Config{}, fmt.Errorf("CORS_ORIGINS contains an invalid origin")
			}
			cfg.AllowedOrigins = append(cfg.AllowedOrigins, origin)
		}
	}

	var err error
	if cfg.MaxBodyBytes, err = envInt64("MAX_BODY_BYTES", cfg.MaxBodyBytes); err != nil || cfg.MaxBodyBytes <= 0 {
		return Config{}, fmt.Errorf("MAX_BODY_BYTES must be a positive integer")
	}
	for key, target := range map[string]*time.Duration{
		"CONNECT_TIMEOUT":         &cfg.ConnectTimeout,
		"ACCOUNT_TIMEOUT":         &cfg.AccountTimeout,
		"BUSINESS_IMPACT_TIMEOUT": &cfg.BusinessImpactTimeout,
		"INSIGHT_TIMEOUT":         &cfg.InsightTimeout,
		"READ_HEADER_TIMEOUT":     &cfg.ReadHeaderTimeout,
		"READ_TIMEOUT":            &cfg.ReadTimeout,
		"IDLE_TIMEOUT":            &cfg.IdleTimeout,
	} {
		if *target, err = envDuration(key, *target); err != nil || *target <= 0 {
			return Config{}, fmt.Errorf("%s must be a positive Go duration", key)
		}
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		return Config{}, fmt.Errorf("LISTEN_ADDR is required")
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envInt64(key string, fallback int64) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	return time.ParseDuration(raw)
}

func parseUpstreamURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil {
		return nil, fmt.Errorf("invalid URL")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("invalid scheme or host")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("userinfo, query, and fragment are not allowed")
	}
	if parsed.Opaque != "" {
		return nil, fmt.Errorf("opaque URLs are not allowed")
	}
	if strings.Contains(parsed.EscapedPath(), "\\") || strings.Contains(parsed.EscapedPath(), "//") {
		return nil, fmt.Errorf("ambiguous base path")
	}
	return parsed, nil
}

func parseOrigin(raw string) (string, error) {
	if raw == "*" || strings.Contains(raw, "*") {
		return "", fmt.Errorf("wildcard origins are not allowed")
	}
	origin, err := url.Parse(raw)
	if err != nil || origin == nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" {
		return "", fmt.Errorf("invalid origin")
	}
	if origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.Path != "" {
		return "", fmt.Errorf("origin must not include credentials, path, query, or fragment")
	}
	if origin.Port() != "" {
		if _, err := strconv.ParseUint(origin.Port(), 10, 16); err != nil {
			return "", fmt.Errorf("invalid port")
		}
	}
	return raw, nil
}
