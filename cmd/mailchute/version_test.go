package main

import (
	"regexp"
	"runtime/debug"
	"testing"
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

func TestResolveBuildInfoVCSTimeFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		ver      string
		relDate  string
		readInfo func() (*debug.BuildInfo, bool)
		wantVer  string
		wantDate string
	}{
		{
			name:    "parses RFC3339 UTC vcs.time",
			ver:     "",
			relDate: "   ",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.revision", Value: "cc2a825"},
						{Key: "vcs.time", Value: "2026-12-20T15:04:05Z"},
					},
				}, true
			},
			wantVer:  "dev",
			wantDate: "2026-12-20",
		},
		{
			name:    "parses RFC3339Nano offset and normalizes to UTC date",
			ver:     "v1.5.1",
			relDate: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "2026-12-20T23:30:00.123456-05:00"},
					},
				}, true
			},
			wantVer:  "v1.5.1",
			wantDate: "2026-12-21",
		},
		{
			name:    "trims whitespace around vcs.time",
			ver:     "",
			relDate: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "  2026-12-19T01:02:03Z\t"},
					},
				}, true
			},
			wantVer:  "dev",
			wantDate: "2026-12-19",
		},
		{
			name:    "malformed vcs.time yields empty date",
			ver:     "",
			relDate: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "not-a-timestamp"},
					},
				}, true
			},
			wantVer:  "dev",
			wantDate: "",
		},
		{
			name:    "missing vcs.time yields empty date",
			ver:     "",
			relDate: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.revision", Value: "cc2a825"},
					},
				}, true
			},
			wantVer:  "dev",
			wantDate: "",
		},
		{
			name:    "unavailable build info yields empty date",
			ver:     "",
			relDate: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return nil, false
			},
			wantVer:  "dev",
			wantDate: "",
		},
		{
			name:     "nil readInfo callback yields empty date",
			ver:      "",
			relDate:  "",
			readInfo: nil,
			wantVer:  "dev",
			wantDate: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotVer, gotDate := resolveBuildInfoWith(tc.ver, tc.relDate, tc.readInfo)
			if gotVer != tc.wantVer {
				t.Errorf("version = %q, want %q", gotVer, tc.wantVer)
			}
			if gotDate != tc.wantDate {
				t.Errorf("releaseDate = %q, want %q", gotDate, tc.wantDate)
			}
		})
	}

	t.Run("explicit release date does not call readInfo", func(t *testing.T) {
		t.Parallel()
		called := false
		gotVer, gotDate := resolveBuildInfoWith("v1.5.1", "2026-12-21", func() (*debug.BuildInfo, bool) {
			called = true
			return &debug.BuildInfo{
				Settings: []debug.BuildSetting{{Key: "vcs.time", Value: "2020-01-01T00:00:00Z"}},
			}, true
		})
		if called {
			t.Fatal("readInfo must not be called when releaseDate is already set")
		}
		if gotVer != "v1.5.1" || gotDate != "2026-12-21" {
			t.Fatalf("got (%q, %q), want (v1.5.1, 2026-12-21)", gotVer, gotDate)
		}
	})

	t.Run("resolveBuildInfo smoke format check", func(t *testing.T) {
		t.Parallel()
		gotVer, gotDate := resolveBuildInfo("", "   ")
		if gotVer != "dev" {
			t.Fatalf("version = %q, want dev", gotVer)
		}
		if gotDate != "" && !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(gotDate) {
			t.Fatalf("releaseDate = %q, want YYYY-MM-DD or empty", gotDate)
		}
	})
}
