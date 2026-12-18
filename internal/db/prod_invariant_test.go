//go:build !devmode

package db_test

import (
	"strings"
	"testing"

	"github.com/jstillwa/mailchute/internal/config"
)

func TestProdBuildInvariantIsNotDevBuild(t *testing.T) {
	if config.IsDevBuild {
		t.Fatal("config.IsDevBuild must be false when built without -tags devmode")
	}
	_, err := config.Load(func(k string) (string, bool) {
		env := map[string]string{
			"ENV":              "development",
			"DEV_MODE":         "1",
			"BASE_URL":         "http://localhost:8080",
			"DB_PATH":          "/tmp/test.db",
			"SESSION_SECRET":   strings.Repeat("a", 32),
			"DECIDER_PROVIDER": "local_dev",
		}
		v, ok := env[k]
		return v, ok
	})
	if err == nil || !strings.Contains(err.Error(), "DEV_MODE is not available in this build") {
		t.Fatalf("expected prod build to refuse DEV_MODE=1, got err = %v", err)
	}
}
