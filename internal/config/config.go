// Package config models LiteMLflow runtime configuration.
//
// Config is built from a combination of CLI flags, environment variables,
// and defaults. Higher precedence: CLI flag > env var > default.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the resolved runtime configuration.
type Config struct {
	// DataDir is the root for the SQLite db and artifacts. Required.
	DataDir string
	// DBPath is the SQLite file. Defaults to $DataDir/litemlflow.db.
	DBPath string
	// ArtifactsDir is where artifact uploads live. Defaults to $DataDir/artifacts.
	ArtifactsDir string

	// Addr is the listening address (host:port).
	Addr string
	// Auth is one of: "none" (default), "basic", "oidc".
	Auth string
	// BasicUser/BasicPassHash are used when Auth=="basic".
	BasicUser     string
	BasicPassHash string

	// AUTH-OIDC: OIDC provider settings (all required when Auth=="oidc").
	OIDCIssuer       string // e.g. "https://accounts.google.com"
	OIDCClientID     string
	OIDCClientSecret string // empty for public clients (PKCE-only)
	OIDCRedirectURL  string // e.g. "https://my-host/api/v1/auth/oidc/callback"
	OIDCScopes       string // space-separated; default "openid email profile"

	// SessionTTL is the lifetime of session cookies (default 7 days).
	SessionTTL time.Duration

	// MaxArtifactSize bounds artifact uploads (default 5 GiB).
	MaxArtifactSize int64
	// MaxRequestSize bounds non-artifact requests (default 100 MiB).
	MaxRequestSize int64

	// ReadTimeout, WriteTimeout, IdleTimeout govern HTTP timeouts.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration

	// DevMode enables verbose error responses and pretty logs.
	DevMode bool

	// EnableMultiTenant exposes the workspace selector + member-management
	// UI in the front-end (T4.22). The RBAC engine + workspace middleware
	// always run — they're inert for solo MLE — but the UI surface is
	// hidden by default to keep the experience clean for the hero user.
	// Flip on when you actually have ≥2 workspaces or members. Env var:
	// LITEMLFLOW_ENABLE_MULTI_TENANT=1.
	EnableMultiTenant bool

	// FederationName is the identifier this server presents to peers in
	// federated requests (X-LiteMLflow-Federate-Peer header). Defaults to
	// "lmf-self" — operators with multiple instances should set it to a
	// stable name (e.g. the hostname).
	FederationName string

	// ArtifactBackend selects the artifact storage backend: "fs" (default) or "s3".
	ArtifactBackend string

	// S3* fields are used when ArtifactBackend == "s3".
	S3Endpoint  string // e.g. "https://s3.amazonaws.com" or "http://minio:9000"
	S3Bucket    string
	S3Region    string
	S3AccessKey string
	S3SecretKey string
	S3Prefix    string // optional key prefix, e.g. "litemlflow/"
	// S3MultipartThreshold is the minimum upload size (bytes) that triggers
	// multipart upload. Default 100 MiB (100 << 20). Set to 0 to keep the
	// compiled-in default.
	S3MultipartThreshold int64

	// OTLPGRPCAddr is the listen address for the OTLP/gRPC receiver, e.g.
	// "127.0.0.1:4317". Empty (the default) disables the gRPC listener.
	OTLPGRPCAddr string

	// Janitor controls the background stale-run archiver.
	// JanitorEnabled toggles the janitor goroutine (default true).
	JanitorEnabled bool
	// JanitorInterval is how often the janitor scans for stale runs (default 5min).
	JanitorInterval time.Duration
	// RunStaleAfter is the maximum age of a RUNNING run; older ones are archived
	// to FAILED with the tag lmf.auto_archived=stale (default 24h).
	// Configure via LITEMLFLOW_RUN_STALE_AFTER env var.
	RunStaleAfter time.Duration

	// EventsRetention bounds the lifetime of v1.5 time-travel event rows.
	// 0 (default) keeps events forever; positive values cause the janitor
	// to delete rows older than now-EventsRetention on each tick.
	// Configure via LITEMLFLOW_EVENTS_RETENTION env var.
	EventsRetention time.Duration

	// TrustedProxies is a comma-separated list of IPs/CIDRs of reverse
	// proxies whose X-Forwarded-For / X-Real-IP headers are trusted when
	// keying the login rate limiter. Empty (default) = use the TCP peer
	// address only. Env: LITEMLFLOW_TRUSTED_PROXIES; flag --trusted-proxies.
	TrustedProxies string

	// Warnings lists environment values that could not be parsed and were
	// replaced by the default. The CLI logs them at startup.
	Warnings []string
}

// badEnv records an ignored environment value.
func (c *Config) badEnv(name, value, want string) {
	c.Warnings = append(c.Warnings, fmt.Sprintf("%s=%q is not %s; using the default", name, value, want))
}

// envDuration overrides dst with a positive duration from the environment.
func (c *Config) envDuration(name string, dst *time.Duration) {
	v := os.Getenv(name)
	if v == "" {
		return
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		c.badEnv(name, v, `a positive duration such as "24h"`)
		return
	}
	*dst = d
}

// envBytes overrides dst with a positive byte count from the environment.
func (c *Config) envBytes(name string, dst *int64) {
	v := os.Getenv(name)
	if v == "" {
		return
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		c.badEnv(name, v, "a positive number of bytes")
		return
	}
	*dst = n
}

// FromEnv returns a Config populated from environment variables, then
// overlaid with the supplied non-empty fields from explicit.
func FromEnv(explicit Config) (Config, error) {
	c := defaults()
	c = overlayFromEnv(c)
	c = overlay(c, explicit)
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	c.fillDerivedPaths()
	return c, nil
}

func defaults() Config {
	return Config{
		Addr:                 ":5000",
		Auth:                 "none",
		OIDCScopes:           "openid email profile",
		SessionTTL:           7 * 24 * time.Hour,
		MaxArtifactSize:      5 << 30,
		MaxRequestSize:       100 << 20,
		ReadTimeout:          30 * time.Second,
		WriteTimeout:         30 * time.Second,
		IdleTimeout:          120 * time.Second,
		S3MultipartThreshold: 100 << 20, // 100 MiB
		JanitorEnabled:       true,
		JanitorInterval:      5 * time.Minute,
		RunStaleAfter:        24 * time.Hour,
	}
}

func overlayFromEnv(c Config) Config {
	if v := os.Getenv("LITEMLFLOW_DATA"); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv("LITEMLFLOW_ADDR"); v != "" {
		c.Addr = v
	}
	if v := os.Getenv("LITEMLFLOW_AUTH"); v != "" {
		c.Auth = v
	}
	if v := os.Getenv("LITEMLFLOW_BASIC_USER"); v != "" {
		c.BasicUser = v
	}
	if v := os.Getenv("LITEMLFLOW_BASIC_PASS_HASH"); v != "" {
		c.BasicPassHash = v
	}
	c.envBytes("LITEMLFLOW_MAX_ARTIFACT_SIZE", &c.MaxArtifactSize)
	// AUTH-OIDC: OIDC env vars
	if v := os.Getenv("LITEMLFLOW_OIDC_ISSUER"); v != "" {
		c.OIDCIssuer = v
	}
	if v := os.Getenv("LITEMLFLOW_OIDC_CLIENT_ID"); v != "" {
		c.OIDCClientID = v
	}
	if v := os.Getenv("LITEMLFLOW_OIDC_CLIENT_SECRET"); v != "" {
		c.OIDCClientSecret = v
	}
	if v := os.Getenv("LITEMLFLOW_OIDC_REDIRECT_URL"); v != "" {
		c.OIDCRedirectURL = v
	}
	if v := os.Getenv("LITEMLFLOW_OIDC_SCOPES"); v != "" {
		c.OIDCScopes = v
	}
	c.envDuration("LITEMLFLOW_SESSION_TTL", &c.SessionTTL)
	if v := os.Getenv("LITEMLFLOW_DEV"); v == "1" {
		c.DevMode = true
	}
	if v := os.Getenv("LITEMLFLOW_ARTIFACT_BACKEND"); v != "" {
		c.ArtifactBackend = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_ENDPOINT"); v != "" {
		c.S3Endpoint = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_BUCKET"); v != "" {
		c.S3Bucket = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_REGION"); v != "" {
		c.S3Region = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_ACCESS_KEY"); v != "" {
		c.S3AccessKey = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_SECRET_KEY"); v != "" {
		c.S3SecretKey = v
	}
	if v := os.Getenv("LITEMLFLOW_S3_PREFIX"); v != "" {
		c.S3Prefix = v
	}
	c.envBytes("LITEMLFLOW_S3_MULTIPART_THRESHOLD", &c.S3MultipartThreshold)
	if v := os.Getenv("LITEMLFLOW_OTLP_GRPC_ADDR"); v != "" {
		c.OTLPGRPCAddr = v
	}
	if v := os.Getenv("LITEMLFLOW_ENABLE_MULTI_TENANT"); v == "1" || v == "true" {
		c.EnableMultiTenant = true
	}
	if v := os.Getenv("LITEMLFLOW_FEDERATION_NAME"); v != "" && c.FederationName == "" {
		c.FederationName = v
	}
	if v := os.Getenv("LITEMLFLOW_JANITOR_ENABLED"); v == "0" || v == "false" {
		c.JanitorEnabled = false
	}
	c.envDuration("LITEMLFLOW_JANITOR_INTERVAL", &c.JanitorInterval)
	c.envDuration("LITEMLFLOW_RUN_STALE_AFTER", &c.RunStaleAfter)
	c.envDuration("LITEMLFLOW_EVENTS_RETENTION", &c.EventsRetention)
	if v := os.Getenv("LITEMLFLOW_TRUSTED_PROXIES"); v != "" {
		c.TrustedProxies = v
	}
	return c
}

func overlay(base, explicit Config) Config {
	if explicit.DataDir != "" {
		base.DataDir = explicit.DataDir
	}
	if explicit.DBPath != "" {
		base.DBPath = explicit.DBPath
	}
	if explicit.ArtifactsDir != "" {
		base.ArtifactsDir = explicit.ArtifactsDir
	}
	if explicit.Addr != "" {
		base.Addr = explicit.Addr
	}
	if explicit.Auth != "" {
		base.Auth = explicit.Auth
	}
	if explicit.BasicUser != "" {
		base.BasicUser = explicit.BasicUser
	}
	if explicit.BasicPassHash != "" {
		base.BasicPassHash = explicit.BasicPassHash
	}
	// AUTH-OIDC: overlay OIDC fields
	if explicit.OIDCIssuer != "" {
		base.OIDCIssuer = explicit.OIDCIssuer
	}
	if explicit.OIDCClientID != "" {
		base.OIDCClientID = explicit.OIDCClientID
	}
	if explicit.OIDCClientSecret != "" {
		base.OIDCClientSecret = explicit.OIDCClientSecret
	}
	if explicit.OIDCRedirectURL != "" {
		base.OIDCRedirectURL = explicit.OIDCRedirectURL
	}
	if explicit.OIDCScopes != "" {
		base.OIDCScopes = explicit.OIDCScopes
	}
	if explicit.SessionTTL != 0 {
		base.SessionTTL = explicit.SessionTTL
	}
	if explicit.MaxArtifactSize != 0 {
		base.MaxArtifactSize = explicit.MaxArtifactSize
	}
	if explicit.MaxRequestSize != 0 {
		base.MaxRequestSize = explicit.MaxRequestSize
	}
	if explicit.ReadTimeout != 0 {
		base.ReadTimeout = explicit.ReadTimeout
	}
	if explicit.WriteTimeout != 0 {
		base.WriteTimeout = explicit.WriteTimeout
	}
	if explicit.IdleTimeout != 0 {
		base.IdleTimeout = explicit.IdleTimeout
	}
	if explicit.DevMode {
		base.DevMode = true
	}
	if explicit.ArtifactBackend != "" {
		base.ArtifactBackend = explicit.ArtifactBackend
	}
	if explicit.S3Endpoint != "" {
		base.S3Endpoint = explicit.S3Endpoint
	}
	if explicit.S3Bucket != "" {
		base.S3Bucket = explicit.S3Bucket
	}
	if explicit.S3Region != "" {
		base.S3Region = explicit.S3Region
	}
	if explicit.S3AccessKey != "" {
		base.S3AccessKey = explicit.S3AccessKey
	}
	if explicit.S3SecretKey != "" {
		base.S3SecretKey = explicit.S3SecretKey
	}
	if explicit.S3Prefix != "" {
		base.S3Prefix = explicit.S3Prefix
	}
	if explicit.S3MultipartThreshold != 0 {
		base.S3MultipartThreshold = explicit.S3MultipartThreshold
	}
	if explicit.OTLPGRPCAddr != "" {
		base.OTLPGRPCAddr = explicit.OTLPGRPCAddr
	}
	if explicit.JanitorEnabled {
		base.JanitorEnabled = explicit.JanitorEnabled
	}
	if explicit.JanitorInterval != 0 {
		base.JanitorInterval = explicit.JanitorInterval
	}
	if explicit.RunStaleAfter != 0 {
		base.RunStaleAfter = explicit.RunStaleAfter
	}
	if explicit.EventsRetention != 0 {
		base.EventsRetention = explicit.EventsRetention
	}
	if explicit.EnableMultiTenant {
		base.EnableMultiTenant = explicit.EnableMultiTenant
	}
	if explicit.FederationName != "" {
		base.FederationName = explicit.FederationName
	}
	if explicit.TrustedProxies != "" {
		base.TrustedProxies = explicit.TrustedProxies
	}
	return base
}

// Validate enforces invariants.
func (c *Config) Validate() error {
	if c.DataDir == "" {
		return errors.New("data dir is required (set --data or LITEMLFLOW_DATA)")
	}
	switch c.Auth {
	case "none", "basic", "oidc":
	default:
		return errors.New("auth must be one of: none, basic, oidc")
	}
	if c.Auth == "basic" && (c.BasicUser == "" || c.BasicPassHash == "") {
		return errors.New("basic auth requires user and pass-hash to be set")
	}
	// AUTH-OIDC: oidc mode requires issuer and client_id at minimum.
	if c.Auth == "oidc" && (c.OIDCIssuer == "" || c.OIDCClientID == "") {
		return errors.New("oidc auth requires oidc-issuer and oidc-client-id to be set")
	}
	// Without a redirect URL the authorization request carries an empty
	// redirect_uri and every login fails at the IdP; fail at startup instead.
	if c.Auth == "oidc" && c.OIDCRedirectURL == "" {
		return errors.New("oidc auth requires oidc-redirect-url to be set")
	}
	// Negative limits/durations are never meaningful and silently disable
	// protections (a negative MaxRequestSize turns the body cap off, a
	// negative timeout removes it, a negative SessionTTL mints dead sessions).
	if c.MaxRequestSize < 0 || c.MaxArtifactSize < 0 {
		return errors.New("max request / artifact size must not be negative")
	}
	if c.ReadTimeout < 0 || c.WriteTimeout < 0 || c.IdleTimeout < 0 || c.SessionTTL < 0 {
		return errors.New("timeouts and session-ttl must not be negative")
	}
	if _, err := ParseTrustedProxies(c.TrustedProxies); err != nil {
		return err
	}
	// STORAGE-S3: validate artifact backend selection.
	switch c.ArtifactBackend {
	case "", "fs":
		// filesystem backend; no extra validation required.
	case "s3":
		if c.S3Endpoint == "" {
			return errors.New("s3 backend requires --s3-endpoint (or LITEMLFLOW_S3_ENDPOINT)")
		}
		if c.S3Bucket == "" {
			return errors.New("s3 backend requires --s3-bucket (or LITEMLFLOW_S3_BUCKET)")
		}
		if c.S3Region == "" {
			return errors.New("s3 backend requires --s3-region (or LITEMLFLOW_S3_REGION)")
		}
		if c.S3AccessKey == "" {
			return errors.New("s3 backend requires --s3-access-key (or LITEMLFLOW_S3_ACCESS_KEY)")
		}
		if c.S3SecretKey == "" {
			return errors.New("s3 backend requires --s3-secret-key (or LITEMLFLOW_S3_SECRET_KEY)")
		}
	default:
		return errors.New("artifact-backend must be one of: fs, s3")
	}
	return nil
}

// fillDerivedPaths populates DBPath and ArtifactsDir if unset.
func (c *Config) fillDerivedPaths() {
	if c.DBPath == "" {
		c.DBPath = filepath.Join(c.DataDir, "litemlflow.db")
	}
	if c.ArtifactsDir == "" {
		c.ArtifactsDir = filepath.Join(c.DataDir, "artifacts")
	}
}

// ParseTrustedProxies parses a comma/space separated list of CIDRs or bare
// IPs (config TrustedProxies).
func ParseTrustedProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q: want IP or CIDR", f)
		}
		ip = ip.Unmap()
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return out, nil
}
