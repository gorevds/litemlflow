package config

import (
	"testing"
	"time"
)

func TestInvalidEnvValuesWarnAndKeepDefaults(t *testing.T) {
	t.Setenv("LITEMLFLOW_DATA", t.TempDir())
	t.Setenv("LITEMLFLOW_RUN_STALE_AFTER", "7d")
	t.Setenv("LITEMLFLOW_MAX_ARTIFACT_SIZE", "5GB")
	t.Setenv("LITEMLFLOW_SESSION_TTL", "2h")
	c, err := FromEnv(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 2 || c.RunStaleAfter != 24*time.Hour || c.MaxArtifactSize != 5<<30 || c.SessionTTL != 2*time.Hour {
		t.Errorf("config: %v %v %v %v", c.Warnings, c.RunStaleAfter, c.MaxArtifactSize, c.SessionTTL)
	}
}
