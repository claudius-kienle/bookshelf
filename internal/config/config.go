package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Port               string
	DataDir            string
	BaseURL            string
	MaxUploadMB        int64
	AllowMemberInvites bool

	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string
	SMTPFrom string
	SMTPTLS  string // "starttls", "tls", "none"
}

func Load() Config {
	return Config{
		Port:               envOr("PORT", "8080"),
		DataDir:            envOr("DATA_DIR", "./data"),
		BaseURL:            strings.TrimRight(envOr("BASE_URL", "http://localhost:8080"), "/"),
		MaxUploadMB:        envInt64("MAX_UPLOAD_MB", 100),
		AllowMemberInvites: envBool("ALLOW_MEMBER_INVITES", false),

		SMTPHost: os.Getenv("SMTP_HOST"),
		SMTPPort: int(envInt64("SMTP_PORT", 587)),
		SMTPUser: os.Getenv("SMTP_USER"),
		SMTPPass: os.Getenv("SMTP_PASS"),
		SMTPFrom: os.Getenv("SMTP_FROM"),
		SMTPTLS:  strings.ToLower(envOr("SMTP_TLS", "starttls")),
	}
}

func (c Config) SMTPConfigured() bool {
	return c.SMTPHost != "" && c.SMTPFrom != ""
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return fallback
}
