package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/gorevds/litemlflow/internal/artifact"
	"github.com/gorevds/litemlflow/internal/config"
)

func openArchiveS3(cfg config.Config) (*artifact.S3Store, error) {
	return artifact.NewS3Store(artifact.S3Config{Endpoint: cfg.S3Endpoint, Bucket: cfg.S3Bucket, Region: cfg.S3Region, AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey, Prefix: cfg.S3Prefix, MultipartThreshold: cfg.S3MultipartThreshold})
}

func verifyRestoredDB(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("restored SQLite integrity check: %s", result)
	}
	return nil
}

func restoreBucket(cfg config.Config, root string) error {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	bucket, err := openArchiveS3(cfg)
	if err != nil {
		return err
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		run, key, ok := strings.Cut(filepath.ToSlash(rel), "/")
		if !ok {
			return fmt.Errorf("missing run directory for %q", rel)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		existing, _, err := bucket.Open(run, key)
		if errors.Is(err, artifact.ErrNotFound) {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			return bucket.Upload(run, key, f, info.Size())
		}
		if err != nil {
			return err
		}
		defer existing.Close()
		// A retry can encounter files from an interrupted restore. Only reuse an exact match.
		local, remote := sha256.New(), sha256.New()
		if _, err = io.Copy(local, f); err != nil {
			return err
		}
		if _, err = io.Copy(remote, existing); err != nil {
			return err
		}
		if !bytes.Equal(local.Sum(nil), remote.Sum(nil)) {
			return fmt.Errorf("S3 destination already has different content for %q", rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(root)
}
