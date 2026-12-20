package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/integration"
)

const (
	intRateLimitMax    = 10
	intRateLimitWindow = time.Minute
	intProbeTimeout    = 10 * time.Second
	maxConnNameRunes   = 120
)

type integrationsVM struct {
	pageChrome
	OneTimeSecret string
	OneTimeName   string
	Connections   []connectionRowVM
	SlackVars     []string
	CreateForm    integrationFormState
	EditConnID    string
	EditForm      integrationFormState
	FieldErrors   map[string]string
}

type integrationFormState struct {
	Provider string
	Name     string
	AuthMode string
	SiteHost string
	Email    string
}

type connectionRowVM struct {
	ID            string
	Provider      string
	ProviderLabel string
	Name          string
	IsActive      bool
	MaskedHost    string
	AuthMode      string
	SiteHost      string
	LastError     string
}

func pruneRateHitsLocked(hits map[string][]time.Time, cutoff time.Time) {
	for uid, hist := range hits {
		kept := hist[:0]
		for _, ts := range hist {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(hits, uid)
		} else {
			hits[uid] = kept
		}
	}
}

func (s *Server) acquireIntegrationGuard(userID string) (func(), bool) {
	now := s.now()
	cutoff := now.Add(-intRateLimitWindow)

	s.intGuardMu.Lock()
	defer s.intGuardMu.Unlock()

	if s.intInFlight[userID] {
		return nil, false
	}

	pruneRateHitsLocked(s.intRateHits, cutoff)

	kept := s.intRateHits[userID]
	if len(kept) >= intRateLimitMax {
		return nil, false
	}
	s.intRateHits[userID] = append(kept, now)
	s.intInFlight[userID] = true

	return func() {
		s.intGuardMu.Lock()
		delete(s.intInFlight, userID)
		s.intGuardMu.Unlock()
	}, true
}

type integrationsRenderOpts struct {
	Status        int
	OKMsg         string
	WarnMsg       string
	ErrMsg        string
	OneTimeSecret string
	OneTimeName   string
	CreateForm    integrationFormState
	EditConnID    string
	EditForm      integrationFormState
	FieldErrors   map[string]string
}

func (s *Server) buildIntegrationsVM(r *http.Request, user db.User, sess db.Session, opts integrationsRenderOpts) (integrationsVM, error) {
	conns, err := s.db.ForUser(user.ID).ListConnections(r.Context())
	if err != nil {
		return integrationsVM{}, err
	}
	rows := make([]connectionRowVM, 0, len(conns))
	for _, c := range conns {
		origin, authMode, siteHost := parseConnectionDisplayHints(c.ConfigJSON)
		rows = append(rows, connectionRowVM{
			ID:            c.ID,
			Provider:      c.Provider,
			ProviderLabel: s.providerDisplayName(c.Provider),
			Name:          c.Name,
			IsActive:      c.Status == db.ConnActive,
			MaskedHost:    maskedHostFromOrigin(origin),
			AuthMode:      authMode,
			SiteHost:      siteHost,
			LastError:     c.LastError,
		})
	}
	return integrationsVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Integrations",
			ActiveNav:      "integrations",
			DisableHistory: true,
			User:           user,
			CSRFToken:      s.sessions.CSRFToken(sess),
			OKBanner:       opts.OKMsg,
			WarnBanner:     opts.WarnMsg,
			ErrorBanner:    opts.ErrMsg,
		},
		OneTimeSecret: opts.OneTimeSecret,
		OneTimeName:   opts.OneTimeName,
		Connections:   rows,
		SlackVars: []string{
			"from",
			"from_name",
			"subject",
			"body_preview",
			"folder",
			"matched_path",
			"web_link",
			"received_at",
			"message",
			"body",
		},
		CreateForm:  opts.CreateForm,
		EditConnID:  opts.EditConnID,
		EditForm:    opts.EditForm,
		FieldErrors: opts.FieldErrors,
	}, nil
}

func (s *Server) renderIntegrations(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session, opts integrationsRenderOpts) {
	status := opts.Status
	if status == 0 {
		status = http.StatusOK
	}
	vm, err := s.buildIntegrationsVM(r, user, sess, opts)
	if err != nil {
		logWarn(s.logger, "web: list integrations failed", err)
		http.Error(w, "failed to load integrations", http.StatusInternalServerError)
		return
	}
	s.templates.render(w, status, "integrations.html", vm)
}

func (s *Server) handleIntegrationsGet(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
		Status:  http.StatusOK,
		OKMsg:   s.verifiedBanner(r, sess, "ok"),
		WarnMsg: s.verifiedBanner(r, sess, "warn"),
		ErrMsg:  s.verifiedBanner(r, sess, "err"),
	})
}

func validateConnectionName(name string) string {
	if name == "" {
		return "Connection name is required."
	}
	if utf8.RuneCountInString(name) > maxConnNameRunes {
		return fmt.Sprintf("Connection name must be %d characters or fewer.", maxConnNameRunes)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "Connection name cannot contain control characters."
		}
	}
	return ""
}

func (s *Server) handleIntegrationCreate(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.keystore == nil || s.integrationRegistry == nil {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusServiceUnavailable,
			ErrMsg: "Integrations are not configured on this server.",
		})
		return
	}
	release, ok := s.acquireIntegrationGuard(user.ID)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusTooManyRequests,
			ErrMsg: "Too many integration requests. Please wait a moment and try again.",
		})
		return
	}
	defer release()

	if err := r.ParseForm(); err != nil {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusBadRequest,
			ErrMsg: "Invalid form input.",
		})
		return
	}

	providerID := strings.ToLower(strings.TrimSpace(r.FormValue("provider")))
	in := parseConnectionInput(r, providerID, nil, nil)
	formState := integrationFormState{
		Provider: providerID,
		Name:     in.Name,
		AuthMode: in.AuthMode,
		SiteHost: in.SiteHost,
		Email:    in.Email,
	}

	prov, ok := s.integrationRegistry.Get(providerID)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusUnprocessableEntity,
			ErrMsg:     "Unknown integration provider.",
			CreateForm: formState,
		})
		return
	}

	if msg := validateConnectionName(in.Name); msg != "" {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      msg,
			CreateForm:  formState,
			FieldErrors: map[string]string{"name": msg},
		})
		return
	}

	vc, err := prov.ValidateConnection(in)
	if err != nil {
		msg := scrubConnectionError(err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      msg,
			CreateForm:  formState,
			FieldErrors: map[string]string{"config": msg},
		})
		return
	}

	cfgJSON := vc.ConfigJSON
	if s.integrationClient != nil {
		probeCtx, cancel := context.WithTimeout(r.Context(), intProbeTimeout)
		defer cancel()
		tr, tErr := prov.TestConnection(probeCtx, s.integrationClient, cfgJSON, vc.SecretsJSON)
		if tErr != nil || !tr.OK {
			msg := "Connection test failed."
			if tErr != nil {
				msg = scrubConnectionError(tErr)
			} else if tr.Message != "" {
				msg = scrubTextMessage(tr.Message)
			}
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      msg,
				CreateForm:  formState,
				FieldErrors: map[string]string{"config": msg},
			})
			return
		}
		if len(tr.UpdatedConfigJSON) > 0 {
			cfgJSON = tr.UpdatedConfigJSON
		}
	}

	connID, err := db.NewPrefixedID("conn")
	if err != nil {
		logWarn(s.logger, "web: generate connection id failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusInternalServerError,
			ErrMsg:     "Could not save connection.",
			CreateForm: formState,
		})
		return
	}

	ct, err := s.keystore.Encrypt(vc.SecretsJSON, integration.ConnAAD(user.ID, connID, providerID, vc.Origin))
	if err != nil {
		logWarn(s.logger, "web: encrypt connection secrets failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusInternalServerError,
			ErrMsg:     "Could not encrypt connection credentials.",
			CreateForm: formState,
		})
		return
	}

	conn, err := s.db.ForUser(user.ID).CreateConnection(r.Context(), db.CreateConnectionInput{
		ID:                connID,
		Provider:          providerID,
		Name:              in.Name,
		ConfigJSON:        cfgJSON,
		SecretsCiphertext: ct,
	})
	if err != nil {
		if errors.Is(err, db.ErrTooManyConnections) {
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status:     http.StatusUnprocessableEntity,
				ErrMsg:     "Maximum number of connections reached.",
				CreateForm: formState,
			})
			return
		}
		logWarn(s.logger, "web: create connection failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusInternalServerError,
			ErrMsg:     "Could not save connection.",
			CreateForm: formState,
		})
		return
	}

	// Render the one-time HMAC signing secret directly in the response body (never in Location, query, or cookie).
	if vc.OneTimeSecret != "" {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:        http.StatusCreated,
			OKMsg:         fmt.Sprintf("Created %s connection %q. Copy your signing secret below now — it will not be shown again.", prov.DisplayName(), conn.Name),
			OneTimeSecret: vc.OneTimeSecret,
			OneTimeName:   conn.Name,
		})
		return
	}

	http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Created %s connection %q.", prov.DisplayName(), conn.Name)), http.StatusSeeOther)
}

func (s *Server) handleIntegrationUpdate(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.keystore == nil || s.integrationRegistry == nil {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusServiceUnavailable,
			ErrMsg: "Integrations are not configured on this server.",
		})
		return
	}

	release, ok := s.acquireIntegrationGuard(user.ID)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusTooManyRequests,
			ErrMsg: "Too many integration requests. Please wait a moment and try again.",
		})
		return
	}
	defer release()

	connID := strings.TrimSpace(r.PathValue("id"))
	repo := s.db.ForUser(user.ID)
	existing, err := repo.GetConnection(r.Context(), connID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: load connection for update failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not load connection.",
		})
		return
	}
	if existing.Status == db.ConnDeleted {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusBadRequest,
			ErrMsg: "Invalid form input.",
		})
		return
	}

	in := parseConnectionInput(r, existing.Provider, existing.ConfigJSON, nil)
	editState := integrationFormState{
		Provider: existing.Provider,
		Name:     in.Name,
		AuthMode: in.AuthMode,
		SiteHost: in.SiteHost,
		Email:    in.Email,
	}

	// Provider type is immutable on an existing connection; changing it requires delete + recreate.
	if reqProv := strings.ToLower(strings.TrimSpace(r.FormValue("provider"))); reqProv != "" && reqProv != existing.Provider {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusUnprocessableEntity,
			ErrMsg:     "Provider cannot be changed on an existing connection. Delete and create a new connection instead.",
			EditConnID: existing.ID,
			EditForm:   editState,
		})
		return
	}

	if msg := validateConnectionName(in.Name); msg != "" {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      msg,
			EditConnID:  existing.ID,
			EditForm:    editState,
			FieldErrors: map[string]string{"edit_name": msg},
		})
		return
	}

	prov, ok := s.integrationRegistry.Get(existing.Provider)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusUnprocessableEntity,
			ErrMsg:     "Unknown integration provider.",
			EditConnID: existing.ID,
			EditForm:   editState,
		})
		return
	}

	existingOrigin, existingAuthMode, existingSiteHost := parseConnectionDisplayHints(existing.ConfigJSON)
	var existingSecrets []byte
	if len(existing.SecretsCiphertext) > 0 {
		existingSecrets, err = s.keystore.Decrypt(existing.SecretsCiphertext, integration.ConnAAD(user.ID, existing.ID, existing.Provider, existingOrigin))
		if err != nil {
			logWarn(s.logger, "web: decrypt existing connection failed", err)
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status:     http.StatusInternalServerError,
				ErrMsg:     "Could not read existing credentials.",
				EditConnID: existing.ID,
				EditForm:   editState,
			})
			return
		}
	}
	in.ExistingSecretsJSON = existingSecrets

	vc, err := prov.ValidateConnection(in)
	if err != nil {
		msg := scrubConnectionError(err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:      http.StatusUnprocessableEntity,
			ErrMsg:      msg,
			EditConnID:  existing.ID,
			EditForm:    editState,
			FieldErrors: map[string]string{"edit_config": msg},
		})
		return
	}

	isConfigOrSecretChange := string(in.URL) != "" ||
		string(in.BearerToken) != "" ||
		string(in.APIToken) != "" ||
		in.RotateSecret ||
		(in.Email != "") ||
		(in.AuthMode != "" && !strings.EqualFold(in.AuthMode, existingAuthMode)) ||
		(in.SiteHost != "" && !strings.EqualFold(in.SiteHost, existingSiteHost))

	cfgJSON := vc.ConfigJSON
	if isConfigOrSecretChange && s.integrationClient != nil {
		if rawURL := string(in.URL); rawURL != "" {
			if _, uErr := s.integrationClient.ValidateURL(rawURL); uErr != nil {
				msg := scrubConnectionError(uErr)
				s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
					Status:      http.StatusUnprocessableEntity,
					ErrMsg:      msg,
					EditConnID:  existing.ID,
					EditForm:    editState,
					FieldErrors: map[string]string{"edit_config": msg},
				})
				return
			}
		}
		probeSecrets := vc.SecretsJSON
		if len(probeSecrets) == 0 {
			probeSecrets = existingSecrets
		}
		probeCtx, cancel := context.WithTimeout(r.Context(), intProbeTimeout)
		defer cancel()
		tr, tErr := prov.TestConnection(probeCtx, s.integrationClient, cfgJSON, probeSecrets)
		if tErr != nil || !tr.OK {
			msg := "Connection test failed."
			if tErr != nil {
				msg = scrubConnectionError(tErr)
			} else if tr.Message != "" {
				msg = scrubTextMessage(tr.Message)
			}
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status:      http.StatusUnprocessableEntity,
				ErrMsg:      msg,
				EditConnID:  existing.ID,
				EditForm:    editState,
				FieldErrors: map[string]string{"edit_config": msg},
			})
			return
		}
		if len(tr.UpdatedConfigJSON) > 0 {
			cfgJSON = tr.UpdatedConfigJSON
		}
	}

	var nextCT []byte
	if len(vc.SecretsJSON) > 0 {
		nextCT, err = s.keystore.Encrypt(vc.SecretsJSON, integration.ConnAAD(user.ID, existing.ID, existing.Provider, vc.Origin))
		if err != nil {
			logWarn(s.logger, "web: re-encrypt connection secrets failed", err)
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status:     http.StatusInternalServerError,
				ErrMsg:     "Could not encrypt updated credentials.",
				EditConnID: existing.ID,
				EditForm:   editState,
			})
			return
		}
	}

	updated, err := repo.UpdateConnection(r.Context(), existing.ID, db.UpdateConnectionInput{
		Name:              in.Name,
		ConfigJSON:        cfgJSON,
		SecretsCiphertext: nextCT,
		ClearErrors:       isConfigOrSecretChange,
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: update connection failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:     http.StatusInternalServerError,
			ErrMsg:     "Could not update connection.",
			EditConnID: existing.ID,
			EditForm:   editState,
		})
		return
	}
	s.jiraMetaCache.evictConnection(user.ID, existing.ID)

	if vc.OneTimeSecret != "" {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status:        http.StatusOK,
			OKMsg:         fmt.Sprintf("Updated %q and rotated signing secret. Copy it below now — it will not be shown again.", updated.Name),
			OneTimeSecret: vc.OneTimeSecret,
			OneTimeName:   updated.Name,
		})
		return
	}

	http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Updated connection %q.", updated.Name)), http.StatusSeeOther)
}

func (s *Server) handleIntegrationTest(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.keystore == nil || s.integrationRegistry == nil {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusServiceUnavailable,
			ErrMsg: "Integrations are not configured on this server.",
		})
		return
	}

	release, ok := s.acquireIntegrationGuard(user.ID)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusTooManyRequests,
			ErrMsg: "Too many connection test requests. Please wait a moment and try again.",
		})
		return
	}
	defer release()

	connID := strings.TrimSpace(r.PathValue("id"))
	repo := s.db.ForUser(user.ID)
	conn, err := repo.GetConnection(r.Context(), connID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: load connection for test failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not load connection.",
		})
		return
	}
	if conn.Status == db.ConnDeleted {
		http.NotFound(w, r)
		return
	}

	prov, ok := s.integrationRegistry.Get(conn.Provider)
	if !ok {
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusUnprocessableEntity,
			ErrMsg: "Unknown integration provider.",
		})
		return
	}

	origin, _, _ := parseConnectionDisplayHints(conn.ConfigJSON)
	secrets, err := s.keystore.Decrypt(conn.SecretsCiphertext, integration.ConnAAD(user.ID, conn.ID, conn.Provider, origin))
	if err != nil {
		logWarn(s.logger, "web: decrypt connection for test failed", err)
		http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "err", "Could not read stored credentials."), http.StatusSeeOther)
		return
	}

	if s.integrationClient == nil {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "warn", "Outbound HTTP client is not configured."), http.StatusSeeOther)
		return
	}

	probeCtx, cancel := context.WithTimeout(r.Context(), intProbeTimeout)
	defer cancel()
	tr, tErr := prov.TestConnection(probeCtx, s.integrationClient, conn.ConfigJSON, secrets)
	if tErr != nil || !tr.OK {
		msg := "Connection test failed."
		if tErr != nil {
			msg = scrubConnectionError(tErr)
		} else if tr.Message != "" {
			msg = scrubTextMessage(tr.Message)
		}
		http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "err", msg), http.StatusSeeOther)
		return
	}

	if len(tr.UpdatedConfigJSON) > 0 {
		if _, err := repo.UpdateConnectionConfigIfUnchanged(r.Context(), conn.ID, conn.UpdatedAt, tr.UpdatedConfigJSON); err != nil {
			logWarn(s.logger, "web: update connection config after test failed", err)
		}
		s.jiraMetaCache.evictConnection(user.ID, conn.ID)
	}
	http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Connection %q succeeded.", conn.Name)), http.StatusSeeOther)
}

func (s *Server) handleIntegrationToggle(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	connID := strings.TrimSpace(r.PathValue("id"))
	repo := s.db.ForUser(user.ID)
	conn, err := repo.GetConnection(r.Context(), connID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: load connection for toggle failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not load connection.",
		})
		return
	}
	if conn.Status == db.ConnDeleted {
		http.NotFound(w, r)
		return
	}
	if conn.Status == db.ConnActive {
		if err := repo.SetConnectionStatus(r.Context(), conn.ID, db.ConnPaused, false); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			logWarn(s.logger, "web: pause connection failed", err)
			s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
				Status: http.StatusInternalServerError,
				ErrMsg: "Could not pause connection.",
			})
			return
		}
		s.jiraMetaCache.evictConnection(user.ID, conn.ID)
		http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Paused connection %q.", conn.Name)), http.StatusSeeOther)
		return
	}
	if err := repo.SetConnectionStatus(r.Context(), conn.ID, db.ConnActive, true); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: resume connection failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not resume connection.",
		})
		return
	}
	s.jiraMetaCache.evictConnection(user.ID, conn.ID)
	http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Resumed connection %q.", conn.Name)), http.StatusSeeOther)
}

func (s *Server) handleIntegrationDelete(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	connID := strings.TrimSpace(r.PathValue("id"))
	repo := s.db.ForUser(user.ID)
	conn, err := repo.GetConnection(r.Context(), connID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: load connection for delete failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not load connection.",
		})
		return
	}
	if conn.Status == db.ConnDeleted {
		http.NotFound(w, r)
		return
	}
	if err := repo.SoftDeleteConnection(r.Context(), conn.ID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		logWarn(s.logger, "web: delete connection failed", err)
		s.renderIntegrations(w, r, user, sess, integrationsRenderOpts{
			Status: http.StatusInternalServerError,
			ErrMsg: "Could not delete connection.",
		})
		return
	}
	s.jiraMetaCache.evictConnection(user.ID, conn.ID)
	http.Redirect(w, r, s.signedRedirectURL(sess, "/integrations", nil, "ok", fmt.Sprintf("Deleted connection %q.", conn.Name)), http.StatusSeeOther)
}

func (s *Server) providerDisplayName(id string) string {
	if s.integrationRegistry != nil {
		if p, ok := s.integrationRegistry.Get(id); ok {
			return p.DisplayName()
		}
	}
	return id
}

func parseConnectionInput(r *http.Request, providerID string, existingCfg, existingSecrets []byte) integration.ConnectionInput {
	in := integration.ConnectionInput{
		Name:                strings.TrimSpace(r.FormValue("name")),
		ExistingConfigJSON:  existingCfg,
		ExistingSecretsJSON: existingSecrets,
		RotateSecret:        r.FormValue("rotate_secret") == "1",
	}
	switch providerID {
	case "webhook":
		in.URL = config.Secret(strings.TrimSpace(r.FormValue("url")))
		in.AuthMode = strings.ToLower(strings.TrimSpace(r.FormValue("auth_mode")))
		in.BearerToken = config.Secret(strings.TrimSpace(r.FormValue("bearer_token")))
	case "slack", "teams":
		in.URL = config.Secret(strings.TrimSpace(r.FormValue("url")))
	case "jira":
		in.SiteHost = strings.TrimSpace(r.FormValue("site_host"))
		in.Email = strings.TrimSpace(r.FormValue("email"))
		in.APIToken = config.Secret(strings.TrimSpace(r.FormValue("api_token")))
	}
	return in
}

func parseConnectionDisplayHints(cfgJSON []byte) (origin, authMode, siteHost string) {
	if len(cfgJSON) == 0 {
		return "", "", ""
	}
	var raw struct {
		Origin   string `json:"origin"`
		AuthMode string `json:"auth_mode"`
		SiteHost string `json:"site_host"`
	}
	if json.Unmarshal(cfgJSON, &raw) == nil {
		return raw.Origin, raw.AuthMode, raw.SiteHost
	}
	return "", "", ""
}

func maskedHostFromOrigin(origin string) string {
	if origin == "" {
		return "—"
	}
	u, err := url.Parse(origin)
	if err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
}

func scrubConnectionError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, integration.ErrProviderDisabled) {
		return "Webhook connections are disabled by server policy (no allowed webhook hosts configured)."
	}
	if errors.Is(err, integration.ErrFreshCredentialRequired) {
		return "Changing the destination host or authentication mode requires entering a fresh credential (or rotating the HMAC secret)."
	}
	if errors.Is(err, integration.ErrInvalidConfig) {
		return "Invalid connection settings. Please verify the URL or host and credentials."
	}
	return "Connection request failed. Please verify the destination and credentials."
}

func scrubTextMessage(msg string) string {
	low := strings.ToLower(msg)
	if strings.Contains(low, "http://") || strings.Contains(low, "https://") ||
		strings.Contains(low, "sig=") || strings.Contains(low, "whsec_") ||
		strings.Contains(low, "atatt") || strings.Contains(low, "bearer ") {
		return "Connection test failed. Please verify your destination and credentials."
	}
	if len(msg) > 160 {
		return msg[:160]
	}
	return msg
}
