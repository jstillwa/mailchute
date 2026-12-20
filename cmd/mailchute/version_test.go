package main

import (
	"regexp"
	"runtime/debug"
	"testing"
	"time"
)

func TestResolveBuildInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		ver      string
		relDate  string
		wantVer  string
		wantDate string
	}{
		{
			name:     "explicit version and release date",
			ver:      "v1.2.1",
			relDate:  "2026-12-20",
			wantVer:  "v1.2.1",
			wantDate: "2026-12-20",
		},
		{
			name:     "empty version defaults to dev",
			ver:      "",
			relDate:  "2026-12-20",
			wantVer:  "dev",
			wantDate: "2026-12-20",
		},
		{
			name:     "whitespace version and date are trimmed",
			ver:      "  v1.2.1  ",
			relDate:  "  2026-12-20\t",
			wantVer:  "v1.2.1",
			wantDate: "2026-12-20",
		},
		{
			name:     "whitespace-only version defaults to dev",
			ver:      "   \n",
			relDate:  " 2026-12-20 ",
			wantVer:  "dev",
			wantDate: "2026-12-20",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotVer, gotDate := resolveBuildInfo(tc.ver, tc.relDate)
			if gotVer != tc.wantVer {
				t.Errorf("version = %q, want %q", gotVer, tc.wantVer)
			}
			if gotDate != tc.wantDate {
				t.Errorf("releaseDate = %q, want %q", gotDate, tc.wantDate)
			}
		})
	}
}

func TestResolveBuildInfoEmptyDateFallback(t *testing.T) {
	t.Parallel()

	wantDate := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.time" {
				if parsed, err := time.Parse(time.RFC3339Nano, s.Value); err == nil {
					wantDate = parsed.UTC().Format("2006-01-02")
				}
				break
			}
		}
	}

	gotVer, gotDate := resolveBuildInfo("", "   ")
	if gotVer != "dev" {
		t.Errorf("version = %q, want %q", gotVer, "dev")
	}
	if gotDate != wantDate {
		t.Errorf("releaseDate = %q, want %q", gotDate, wantDate)
	}
	if gotDate != "" && !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(gotDate) {
		t.Errorf("releaseDate = %q, want YYYY-MM-DD format", gotDate)
	}
}
