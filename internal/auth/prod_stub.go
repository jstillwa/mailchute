//go:build !devmode

package auth

import (
	"log/slog"
	"net/http"

	"github.com/jstillwa/mailchute/internal/db"
)

// RegisterDevRoutes is a no-op in production (!devmode) builds so /dev/*
// routes are never compiled in and always return 404.
func RegisterDevRoutes(_ *http.ServeMux, _ *db.DB, _ *SessionManager, _ *slog.Logger) {}
