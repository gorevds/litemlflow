// Command litemlflow is the LiteMLflow server entry point.
//
// Usage:
//
//	litemlflow up           [--data DIR] [--addr HOST:PORT] [--auth MODE] ...
//	litemlflow version
//	litemlflow migrate      [--data DIR]
//	litemlflow rollback     [--data DIR] [--force]
//	litemlflow backup       [--data DIR] [--out FILE]
//	litemlflow restore      [--data DIR] [--in FILE]
//	litemlflow import-mlflow --from URL --data DIR [--workspace WS] [--include-deleted] [--dry-run]
//	litemlflow healthcheck  [--url URL]
package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gorevds/litemlflow/internal/artifact"
	"github.com/gorevds/litemlflow/internal/auth"
	"github.com/gorevds/litemlflow/internal/config"
	"github.com/gorevds/litemlflow/internal/datasets"
	"github.com/gorevds/litemlflow/internal/migrations"
	"github.com/gorevds/litemlflow/internal/migrator"
	"github.com/gorevds/litemlflow/internal/server"
	"github.com/gorevds/litemlflow/internal/store"
	"github.com/gorevds/litemlflow/pkg/version"

	_ "modernc.org/sqlite" // same "sqlite" driver the store registers; used for backup snapshots
)

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "up", "serve":
		err = runUp(args)
	case "version", "--version", "-v":
		fmt.Println("litemlflow", version.String())
	case "migrate":
		err = runMigrate(args)
	case "rollback":
		err = runRollback(args)
	case "backup":
		err = runBackup(args)
	case "restore":
		err = runRestore(args)
	case "import-mlflow":
		err = runImportMLflow(args)
	case "hash-password":
		err = runHashPassword(args)
	case "healthcheck":
		err = runHealthcheck(args)
	case "help", "-h", "--help":
		usage(os.Stdout)
	default:
		usage(os.Stderr)
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `litemlflow — single-binary experiment tracker.

Usage:
  litemlflow up           [--data DIR] [--addr HOST:PORT] [--auth MODE] [--basic-user USER --basic-pass-hash HASH] [--dev]
                          [--oidc-issuer URL] [--oidc-client-id ID] [--oidc-client-secret SECRET]
                          [--oidc-redirect-url URL] [--session-ttl DURATION]
                          [--artifact-backend fs|s3]
                          [--s3-endpoint URL] [--s3-bucket BUCKET] [--s3-region REGION]
                          [--s3-access-key KEY] [--s3-secret-key SECRET] [--s3-prefix PREFIX]
                          [--s3-multipart-threshold BYTES]
                          [--otlp-grpc-addr HOST:PORT] [--trusted-proxies CIDRS]
  litemlflow migrate      [--data DIR]
  litemlflow rollback     [--data DIR] [--force]
  litemlflow backup       [--data DIR] [--out FILE]
  litemlflow restore      [--data DIR] [--in FILE]
  litemlflow import-mlflow --from MLFLOW_URL --data DIR [--workspace WS] [--include-deleted] [--dry-run]
  litemlflow healthcheck  [--url URL]   # exit 0 iff GET URL (default http://127.0.0.1:<port>/healthz) returns {"ok":true}
  litemlflow hash-password   # reads a password from stdin, prints a bcrypt hash for --basic-pass-hash
  litemlflow version

Environment variables override defaults; flags override env vars.

  LITEMLFLOW_DATA                the data directory (required)
  LITEMLFLOW_ADDR                listen address, e.g., :5000
  LITEMLFLOW_AUTH                one of: none|basic|oidc
  LITEMLFLOW_BASIC_USER          basic auth username
  LITEMLFLOW_BASIC_PASS_HASH     basic auth password hash (bcrypt; legacy hex SHA-256 still accepted)
  LITEMLFLOW_OIDC_ISSUER         OIDC issuer URL (required for auth=oidc)
  LITEMLFLOW_OIDC_CLIENT_ID      OIDC client ID (required for auth=oidc)
  LITEMLFLOW_OIDC_CLIENT_SECRET  OIDC client secret (optional; omit for public clients)
  LITEMLFLOW_OIDC_REDIRECT_URL   OIDC redirect URL (required for auth=oidc)
  LITEMLFLOW_OIDC_SCOPES         space-separated scopes (default: openid email profile)
  LITEMLFLOW_SESSION_TTL         session duration, e.g. 168h (default 168h = 7 days)
  LITEMLFLOW_ARTIFACT_BACKEND    artifact backend: fs (default) or s3
  LITEMLFLOW_S3_ENDPOINT         S3-compatible endpoint URL
  LITEMLFLOW_S3_BUCKET           S3 bucket name
  LITEMLFLOW_S3_REGION           S3 region (e.g. us-east-1)
  LITEMLFLOW_S3_ACCESS_KEY       S3 access key ID
  LITEMLFLOW_S3_SECRET_KEY       S3 secret access key
  LITEMLFLOW_S3_PREFIX           optional S3 key prefix (e.g. litemlflow/)
  LITEMLFLOW_TRUSTED_PROXIES     comma-separated proxy IPs/CIDRs whose X-Forwarded-For is trusted
  LITEMLFLOW_DEV=1               dev-mode logs and verbose errors
`)
}

func runUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory (overrides $LITEMLFLOW_DATA)")
	addr := fs.String("addr", "", "listen address, e.g., :5000")
	auth := fs.String("auth", "", "auth mode: none, basic, oidc")
	basicUser := fs.String("basic-user", "", "basic auth username")
	basicPassHash := fs.String("basic-pass-hash", "", "basic auth password hash (bcrypt; legacy hex SHA-256 still accepted)")
	dev := fs.Bool("dev", false, "enable dev mode")
	// AUTH-OIDC: OIDC / session flags
	oidcIssuer := fs.String("oidc-issuer", "", "OIDC issuer URL (required when --auth=oidc)")
	oidcClientID := fs.String("oidc-client-id", "", "OIDC client ID")
	oidcClientSecret := fs.String("oidc-client-secret", "", "OIDC client secret (optional for public clients)")
	oidcRedirectURL := fs.String("oidc-redirect-url", "", "OIDC redirect URL")
	sessionTTL := fs.Duration("session-ttl", 0, "session lifetime, e.g. 168h (default 7 days)")
	// STORAGE-S3: artifact backend flags
	artifactBackend := fs.String("artifact-backend", "", "artifact storage backend: fs (default) or s3")
	s3Endpoint := fs.String("s3-endpoint", "", "S3 endpoint URL, e.g. https://s3.amazonaws.com")
	s3Bucket := fs.String("s3-bucket", "", "S3 bucket name")
	s3Region := fs.String("s3-region", "", "S3 region, e.g. us-east-1")
	s3AccessKey := fs.String("s3-access-key", "", "S3 access key ID")
	s3SecretKey := fs.String("s3-secret-key", "", "S3 secret access key")
	s3Prefix := fs.String("s3-prefix", "", "optional S3 key prefix, e.g. litemlflow/")
	s3MultipartThreshold := fs.Int64("s3-multipart-threshold", 0, "min upload size (bytes) for multipart S3 upload; default 100 MiB")
	// GRPC-OTLP: optional gRPC OTLP receiver
	otlpGRPCAddr := fs.String("otlp-grpc-addr", "", "listen address for OTLP/gRPC receiver, e.g. 127.0.0.1:4317 (disabled by default)")
	// T4.22 multi-tenant UI surface (engine always on; this only flips
	// the workspace selector + member-management pages in the front-end).
	enableMultiTenant := fs.Bool("enable-multi-tenant", false,
		"expose workspace selector + member-management UI (default off; engine always runs)")
	trustedProxies := fs.String("trusted-proxies", "",
		"comma-separated IPs/CIDRs of reverse proxies whose X-Forwarded-For is trusted for login rate limiting")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.FromEnv(config.Config{
		TrustedProxies:       *trustedProxies,
		DataDir:              *dataDir,
		Addr:                 *addr,
		Auth:                 *auth,
		BasicUser:            *basicUser,
		BasicPassHash:        *basicPassHash,
		DevMode:              *dev,
		OIDCIssuer:           *oidcIssuer,
		OIDCClientID:         *oidcClientID,
		OIDCClientSecret:     *oidcClientSecret,
		OIDCRedirectURL:      *oidcRedirectURL,
		SessionTTL:           *sessionTTL,
		ArtifactBackend:      *artifactBackend,
		S3Endpoint:           *s3Endpoint,
		S3Bucket:             *s3Bucket,
		S3Region:             *s3Region,
		S3AccessKey:          *s3AccessKey,
		S3SecretKey:          *s3SecretKey,
		S3Prefix:             *s3Prefix,
		S3MultipartThreshold: *s3MultipartThreshold,
		OTLPGRPCAddr:         *otlpGRPCAddr,
		EnableMultiTenant:    *enableMultiTenant,
	})
	if err != nil {
		return err
	}
	logger := newLogger(cfg.DevMode)
	for _, w := range cfg.Warnings {
		logger.Warn("config: " + w)
	}
	// auth=basic is deprecated in favour of OIDC but supported throughout v2.x.
	if cfg.Auth == "basic" {
		logger.Warn(
			"DEPRECATED: --auth=basic will be removed in v3.0. "+
				"Migrate to --auth=oidc (recommended) or stay on --auth=none for solo deploys. "+
				"See docs/security-audit.md#deprecated-basic-auth.",
			slog.String("scheduled_removal", "v3.0"),
		)
	}
	// v2.1: the legacy v0.3 → v1.2 mirror was removed (T4.17). The v1.2
	// path is now the primary; the old env vars are no-ops. Warn loudly
	// so operators upgrading from v1.x with the disable-flag set don't
	// silently get the new semantics.
	if v1 := os.Getenv("LITEMLFLOW_DISABLE_V03_TO_V2_MIRROR"); v1 != "" {
		logger.Warn(
			"LITEMLFLOW_DISABLE_V03_TO_V2_MIRROR is a no-op as of v2.1. "+
				"The v1.2 datasets path is now primary by default. "+
				"To restore v0.3 link-table writes for legacy tooling, "+
				"set LITEMLFLOW_ENABLE_DATASETS_V03_WRITES=1. "+
				"See docs/upgrade-to-v2.md#status-as-of-v21.",
			slog.String("env_value", v1),
		)
	}
	if v2 := os.Getenv("LITEMLFLOW_DISABLE_DATASETS_V03_MIRROR"); v2 != "" {
		logger.Warn(
			"LITEMLFLOW_DISABLE_DATASETS_V03_MIRROR is a no-op as of v2.1. "+
				"The v1.2 datasets path is now primary by default. "+
				"To restore v0.3 link-table writes for legacy tooling, "+
				"set LITEMLFLOW_ENABLE_DATASETS_V03_WRITES=1. "+
				"See docs/upgrade-to-v2.md#status-as-of-v21.",
			slog.String("env_value", v2),
		)
	}
	srv, err := server.New(context.Background(), cfg, logger)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("litemlflow starting", slog.String("version", version.Version))
	return srv.Run(ctx)
}

func runMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.FromEnv(config.Config{DataDir: *dataDir})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}
	st, err := store.OpenSQLite(context.Background(), cfg.DBPath, cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		return err
	}
	v, err := migrations.CurrentVersion(context.Background(), st.DB())
	if err != nil {
		return err
	}
	fmt.Println("schema version:", v)
	return nil
}

func runRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory")
	force := fs.Bool("force", false, "roll back even if a table that holds rows is dropped (loses that data)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.FromEnv(config.Config{DataDir: *dataDir})
	if err != nil {
		return err
	}
	st, err := store.OpenSQLite(context.Background(), cfg.DBPath, cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	rollback := migrations.Rollback
	if *force {
		rollback = migrations.RollbackForce
	}
	if err := rollback(context.Background(), st.DB()); err != nil {
		return err
	}
	v, _ := migrations.CurrentVersion(context.Background(), st.DB())
	fmt.Println("rolled back; schema version now:", v)
	return nil
}

// runBackup tars the data directory into a single .tar.gz file.
//
// The SQLite database is not copied byte-for-byte: copying the live db/-wal/
// -shm files while the server writes can capture a torn, unrestorable state.
// Instead the DB is snapshotted with `VACUUM INTO` (a transactionally
// consistent copy containing every committed row, WAL folded in) into a
// temp file under $TMPDIR, and that snapshot is archived under the DB's
// usual name. The live -wal/-shm/-journal files are skipped. Artifacts and
// any other files are copied as-is, so a backup is safe to take while the
// server runs.
//
// **S3 artifact backend:** runBackup only tars cfg.DataDir, which on an
// S3-configured server contains the SQLite DB but NOT the artifacts (those
// live in the bucket). Restoring such a tar into a fresh deploy will yield
// a UI full of broken artifact links. To prevent silent data loss, runBackup
// refuses to proceed when ArtifactBackend=="s3" unless the operator passes
// --include-only-db (acknowledging the gap and snapshotting the bucket
// separately) or --include-s3 (which streams every object in
// <prefix>/<...> into the tar — only feasible for small buckets).
func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory")
	out := fs.String("out", "", "output file (default: litemlflow-backup-<ts>.tar.gz)")
	includeOnlyDB := fs.Bool("include-only-db", false,
		"with --artifact-backend=s3, acknowledge that artifacts are not in the backup (snapshot the bucket separately)")
	includeS3 := fs.Bool("include-s3", false,
		"with --artifact-backend=s3, stream every artifact object into the backup tar (slow on large buckets)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.FromEnv(config.Config{DataDir: *dataDir})
	if err != nil {
		return err
	}

	// S3 sanity gate. Either the operator opts in to the partial backup
	// (--include-only-db, with the warning surfaced) or to the full one
	// (--include-s3, which streams the bucket). Neither set → hard error.
	if cfg.ArtifactBackend == "s3" && !*includeOnlyDB && !*includeS3 {
		return errors.New(
			"backup with --artifact-backend=s3 would silently exclude artifacts from the tar.\n" +
				"  Pick one:\n" +
				"    --include-only-db   tar only the SQLite DB; snapshot the bucket separately\n" +
				"    --include-s3        stream every S3 object into the backup tar (slow)",
		)
	}
	if *includeOnlyDB && *includeS3 {
		return errors.New("--include-only-db and --include-s3 are mutually exclusive")
	}

	target := *out
	if target == "" {
		target = fmt.Sprintf("litemlflow-backup-%d.tar.gz", nowTS())
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".litemlflow-backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// The tar and gzip trailers are only written on Close, so their errors
	// (e.g. disk full while flushing) must be surfaced: a deferred, ignored
	// Close reported "backup written" for a truncated, unrestorable archive.
	// closeAll is idempotent so the deferred call is a no-op after success.
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	closed := false
	closeAll := func() error {
		if closed {
			return nil
		}
		closed = true
		return errors.Join(tw.Close(), gz.Close(), f.Sync(), f.Close())
	}
	defer func() { _ = closeAll() }()

	tmpDir, err := os.MkdirTemp("", "litemlflow-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	snap := filepath.Join(tmpDir, "snapshot.db")

	dbSkip, err := writeDBSnapshotToTar(tw, cfg.DataDir, cfg.DBPath, snap)
	if err != nil {
		return fmt.Errorf("backup: snapshot database: %w", err)
	}
	skip := append(dbSkip, target, f.Name(), tmpDir)
	if cfg.ArtifactBackend == "s3" {
		skip = append(skip, cfg.ArtifactsDir)
	}
	if err := writeDirToTar(tw, cfg.DataDir, skip...); err != nil {
		return err
	}

	if cfg.ArtifactBackend == "s3" && *includeS3 {
		s3Store, err := openArchiveS3(cfg)
		if err != nil {
			return fmt.Errorf("backup: open s3 store: %w", err)
		}
		st, err := sql.Open("sqlite", "file:"+snap+"?mode=ro")
		if err != nil {
			return fmt.Errorf("backup: open store for run enumeration: %w", err)
		}
		defer st.Close()
		count, bytes, err := streamS3IntoTar(tw, s3Store, st)
		if err != nil {
			return fmt.Errorf("backup: stream s3 artifacts: %w", err)
		}
		fmt.Printf("backup wrote %d S3 objects (%d bytes) into the tar\n", count, bytes)
	}

	if err := closeAll(); err != nil {
		return fmt.Errorf("finalize backup %s: %w", target, err)
	}
	if err := os.Rename(f.Name(), target); err != nil {
		return err
	}
	fmt.Println("backup written to", target)
	if cfg.ArtifactBackend == "s3" && *includeOnlyDB {
		fmt.Println("WARNING: artifacts in S3 are NOT in this tar; snapshot the bucket separately to avoid restore-time link rot.")
	}
	return nil
}

// writeDBSnapshotToTar takes a consistent snapshot of the SQLite DB at
// dbPath via `VACUUM INTO` and writes it to tw under the DB's data-dir-relative
// name (or its base name when dbPath lies outside dataDir). It returns the
// live DB file paths (db, -wal, -shm, -journal) that the directory walk must
// skip. A missing DB is not an error: there is nothing to snapshot.
func writeDBSnapshotToTar(tw *tar.Writer, dataDir, dbPath, snap string) ([]string, error) {
	skip := []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return skip, nil
	} else if err != nil {
		return nil, err
	}
	// mode=ro: this connection never writes the live DB (VACUUM INTO only
	// writes the target file). In WAL mode the snapshot read runs
	// concurrently with the server's writer and sees the last commit.
	dsn := "file:" + dbPath + "?mode=ro&_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), "VACUUM INTO ?", snap); err != nil {
		return nil, fmt.Errorf("VACUUM INTO: %w", err)
	}
	if err := db.Close(); err != nil {
		return nil, err
	}

	name := filepath.Base(dbPath)
	if rel, err := filepath.Rel(dataDir, dbPath); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		name = filepath.ToSlash(rel)
	}
	fp, err := os.Open(snap)
	if err != nil {
		return nil, err
	}
	defer fp.Close()
	info, err := fp.Stat()
	if err != nil {
		return nil, err
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0o640,
		Size:     info.Size(),
		ModTime:  time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return nil, err
	}
	if _, err := io.Copy(tw, fp); err != nil {
		return nil, err
	}
	return skip, nil
}

// writeDirToTar adds every entry under root to tw with root-relative names.
// skip lists paths to exclude: the backup's own output path (when it lies
// inside root, so the archive never tries to contain itself) and the live
// SQLite files already archived as a snapshot.
func writeDirToTar(tw *tar.Writer, root string, skip ...string) error {
	skipAbs := map[string]bool{}
	for _, sp := range skip {
		if sp == "" {
			continue
		}
		if a, err := filepath.Abs(sp); err == nil {
			skipAbs[a] = true
		}
	}
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			// The server may be running: a file removed since its directory
			// was read is not an error.
			if errors.Is(err, fs.ErrNotExist) && path != root {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if rel == "." {
			return nil
		}
		if a, aerr := filepath.Abs(path); aerr == nil && skipAbs[a] {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.IsDir() && (!info.Mode().IsRegular() || artifact.IsTempFile(info.Name()) || datasets.IsTempFile(info.Name())) {
			return nil // sockets, links, unfinished uploads
		}
		return writePathToTar(tw, path, filepath.ToSlash(rel))
	})
}

// writePathToTar archives one regular file or directory entry. The header size
// comes from the open file and exactly that many bytes are copied, so a file
// that is appended to meanwhile cannot corrupt the archive.
func writePathToTar(tw *tar.Writer, path, name string) error {
	fp, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer fp.Close()
	info, err := fp.Stat()
	if err != nil {
		return err
	}
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = name
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if info.IsDir() {
		return nil
	}
	if _, err := io.CopyN(tw, fp, info.Size()); err != nil {
		return fmt.Errorf("archive %s: %w", name, err)
	}
	return nil
}

// streamS3IntoTar walks every artifact under every run via the
// artifact.Store interface (which requires a non-empty runID), copying each
// object into "s3-artifacts/<runID>/<relPath>". Returns total file count
// and bytes streamed.
func streamS3IntoTar(tw *tar.Writer, art artifact.Store, st *sql.DB) (int, int64, error) {
	// Enumerate the runs present in the archived snapshot.
	rows, err := st.QueryContext(context.Background(),
		`SELECT id FROM runs ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("enumerate runs: %w", err)
	}
	var runIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		runIDs = append(runIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	var count int
	var totalLen int64

	// Recursive walk per run. child.Path is relative to the run's
	// artifact root, so the tar name is simply runID + "/" + child.Path.
	// (Concatenating any parent prefix would double up because List
	// already returns full relative paths.)
	var walk func(runID, dir string) error
	walk = func(runID, dir string) error {
		entries, lerr := art.List(runID, dir)
		if lerr != nil {
			return lerr
		}
		for _, child := range entries {
			if child.IsDir {
				if werr := walk(runID, child.Path); werr != nil {
					return werr
				}
				continue
			}
			rc, _, oerr := art.Open(runID, child.Path)
			if oerr != nil {
				return oerr
			}
			hdr := &tar.Header{
				Name:    "s3-artifacts/" + runID + "/" + child.Path,
				Mode:    0o640,
				Size:    child.Size, // use List size — no extra stat round-trip
				ModTime: time.Now(),
			}
			if werr := tw.WriteHeader(hdr); werr != nil {
				_ = rc.Close()
				return werr
			}
			n, cerr := io.Copy(tw, rc)
			_ = rc.Close()
			if cerr != nil {
				return cerr
			}
			count++
			totalLen += n
		}
		return nil
	}

	for _, runID := range runIDs {
		if werr := walk(runID, ""); werr != nil {
			return count, totalLen, fmt.Errorf("run %s: %w", runID, werr)
		}
	}
	return count, totalLen, nil
}

// runRestore unpacks a .tar.gz produced by runBackup into the data directory.
// Refuses to overwrite a non-empty data dir (use a fresh dir).
func runRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory")
	backend := fs.String("artifact-backend", "", "restore artifacts to fs or s3 (default: configured backend)")
	in := fs.String("in", "", "input backup file (.tar.gz)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("--in is required")
	}
	cfg, err := config.FromEnv(config.Config{DataDir: *dataDir, ArtifactBackend: *backend})
	if err != nil {
		return err
	}
	dest, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dest)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return errors.New("data directory is not empty; restore into a fresh directory")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0750); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".litemlflow-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	f, err := os.Open(*in)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	// Decompression-bomb defense: cap the inflated size at a high but finite
	// ceiling. Real-world LiteMLflow backups are under 100 GiB; the cap lets
	// large legitimate restores succeed but stops a malicious 1 KiB → 1 EiB
	// gzip from filling the disk. Operators with bigger backups can override
	// via LITEMLFLOW_RESTORE_MAX_GIB.
	maxGiB := int64(200)
	if v := os.Getenv("LITEMLFLOW_RESTORE_MAX_GIB"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && n < 1<<33 {
			maxGiB = n
		}
	}
	limited := &io.LimitedReader{R: gz, N: (maxGiB << 30) + 1}
	tr := tar.NewReader(limited)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// Refuse path traversal in archive entries.
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in archive: %q", hdr.Name)
		}
		// Older S3 archives stored objects under a separate top-level directory.
		if clean == "s3-artifacts" || strings.HasPrefix(clean, "s3-artifacts"+string(os.PathSeparator)) {
			clean = "artifacts" + strings.TrimPrefix(clean, "s3-artifacts")
		}
		dst := filepath.Join(stage, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
				return err
			}
			// Sanitize file modes: never restore world-writable, setuid, or
			// other dangerous bits even if the archive specifies them.
			// Keep only owner+group bits.
			mode := os.FileMode(hdr.Mode) & 0o640
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return fmt.Errorf("restore %s: %w", clean, err)
			}
		}
	}
	// tar EOF precedes the gzip checksum. Read through the trailer before publication.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return err
	}
	if limited.N == 0 {
		return errors.New("archive exceeds restore size limit")
	}
	if err := verifyRestoredDB(filepath.Join(stage, "litemlflow.db")); err != nil {
		return err
	}
	if cfg.ArtifactBackend == "s3" {
		if err := restoreBucket(cfg, filepath.Join(stage, "artifacts")); err != nil {
			return err
		}
	}
	// POSIX rename replaces an empty directory atomically and rejects a non-empty destination.
	if err := syscall.Rename(stage, dest); err != nil {
		return fmt.Errorf("publish restored directory: %w", err)
	}
	fmt.Println("restored to", dest)
	return nil
}

// runImportMLflow copies experiments/runs/metrics/params/tags/artifacts from
// a running MLflow tracking server directly into a LiteMLflow data directory.
// LiteMLflow must NOT be running on that data directory during import.
func runImportMLflow(args []string) error {
	fs := flag.NewFlagSet("import-mlflow", flag.ContinueOnError)
	from := fs.String("from", "", "URL of the source MLflow tracking server (required)")
	dataDir := fs.String("data", "", "target LiteMLflow data directory (required)")
	workspace := fs.String("workspace", "default", "workspace to import into")
	includeDeleted := fs.Bool("include-deleted", false, "also import lifecycle_stage='deleted' rows")
	adopt := fs.Bool("adopt-legacy-checkpoint", false, "bind an old checkpoint to its original source and workspace and recheck its runs")
	dryRun := fs.Bool("dry-run", false, "enumerate but do not write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" {
		return errors.New("--from is required")
	}
	if *dataDir == "" {
		return errors.New("--data is required")
	}

	filter := migrator.FilterActive
	if *includeDeleted {
		filter = migrator.FilterAll
	}

	imp := &migrator.MLflowImporter{
		SourceURL:             *from,
		AdoptLegacyCheckpoint: *adopt,
		Workspace:             *workspace,
		DryRun:                *dryRun,
		Include:               filter,
		HTTP:                  &http.Client{Timeout: 120 * time.Second},
		OnProgress: func(stage string, n int) {
			fmt.Printf("[import] %s: %d entities processed\n", stage, n)
		},
	}
	if *dryRun {
		_, err := imp.Run(context.Background())
		return err
	}
	// Initialise the target data directory and SQLite store.
	if err := os.MkdirAll(*dataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(*dataDir, "litemlflow.db")
	artifactsDir := filepath.Join(*dataDir, "artifacts")

	ctx := context.Background()
	// Serialize CLI imports across processes. SQLite releases the lock if the importer exits.
	lock, err := sql.Open("sqlite", filepath.Join(*dataDir, ".import-lock.db"))
	if err != nil {
		return err
	}
	defer lock.Close()
	conn, err := lock.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("lock import directory: %w", err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	st, err := store.OpenSQLite(ctx, dbPath, *dataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	// Apply any pending schema migrations.
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}

	artStore, err := artifact.NewFilesystemStore(artifactsDir)
	if err != nil {
		return fmt.Errorf("open artifact store: %w", err)
	}

	imp.Store = st
	imp.ArtifactStore = artStore
	imp.SetCheckpointDir(*dataDir)

	if _, err := imp.Run(ctx); err != nil {
		return err
	}
	return nil
}

// runHashPassword reads a password from stdin and prints a bcrypt hash for use
// with --basic-pass-hash / LITEMLFLOW_BASIC_PASS_HASH. Reading from stdin (not
// an argv flag) keeps the plaintext out of the process table and shell history:
//
//	printf '%s' 's3cret' | litemlflow hash-password
func runHashPassword(args []string) error {
	fs := flag.NewFlagSet("hash-password", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read password from stdin: %w", err)
	}
	// Trim a single trailing newline (and optional CR) so `echo password |`
	// works; do not trim other whitespace, which may be part of the password.
	pw := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if pw == "" {
		return errors.New("empty password on stdin")
	}
	// bcrypt hashes at most 72 bytes; surface this clearly rather than letting
	// the raw "password length exceeds 72 bytes" error bubble up unexplained.
	if len(pw) > 72 {
		return fmt.Errorf("password is %d bytes; bcrypt accepts at most 72 — use a shorter password", len(pw))
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	fmt.Println(h)
	return nil
}

// runHealthcheck GETs the server's /healthz and exits non-zero unless it
// answers 200 with {"ok":true}. Intended for container HEALTHCHECKs on
// shell-less images (distroless), where curl/wget are unavailable.
func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	url := fs.String("url", defaultHealthURL(os.Getenv("LITEMLFLOW_ADDR")), "health endpoint URL")
	timeout := fs.Duration("timeout", 3*time.Second, "request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return checkHealth(&http.Client{Timeout: *timeout}, *url)
}

func checkHealth(c *http.Client, url string) error {
	resp, err := c.Get(url)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: %s returned %s", url, resp.Status)
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body); err != nil {
		return fmt.Errorf("healthcheck: decode body: %w", err)
	}
	if !body.OK {
		return errors.New(`healthcheck: response lacks "ok":true`)
	}
	return nil
}

// defaultHealthURL builds http://<host>:<port>/healthz from a listen address
// such as ":5000" or "0.0.0.0:8080"; wildcard/empty hosts map to 127.0.0.1.
func defaultHealthURL(addr string) string {
	host, port := "127.0.0.1", "5000"
	if addr != "" {
		if h, p, err := net.SplitHostPort(addr); err == nil {
			if p != "" {
				port = p
			}
			if h != "" && h != "0.0.0.0" && h != "::" {
				host = h
			}
		}
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

func newLogger(dev bool) *slog.Logger {
	level := slog.LevelInfo
	if dev {
		level = slog.LevelDebug
	}
	if dev {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// nowTS returns the current Unix timestamp; pulled into a var so tests can
// freeze time when checking backup filenames.
var nowTS = func() int64 { return time.Now().Unix() }
