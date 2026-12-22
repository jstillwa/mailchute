//go:build !devmode

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/integration"
	"github.com/jstillwa/mailchute/internal/mailrun"
	"github.com/jstillwa/mailchute/internal/web"
)

type devWiring struct{}

const slackAlertTimeout = 5 * time.Second

func wireApp(ctx context.Context, cfg *config.Config, database *db.DB, logger *slog.Logger) (*appWiring, error) {
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:         database,
		BaseURL:    cfg.BaseURL,
		Secret:     []byte(cfg.SessionSecret.Reveal()),
		CSRFSecret: []byte(cfg.CSRFSecret.Reveal()),
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init sessions: %w", err)
	}

	certAuth, err := graph.NewCertAuthenticator(graph.CertAuthConfig{
		TenantID:        cfg.GraphTenantID,
		ClientID:        cfg.GraphClientID,
		CurrentCertPath: cfg.GraphCertPath,
		NextCertPath:    cfg.GraphNextCertPath,
	})
	if err != nil {
		return nil, fmt.Errorf("init graph auth: %w", err)
	}

	graphClient, err := graph.NewClient(graph.ClientConfig{
		TokenSource: certAuth,
	})
	if err != nil {
		return nil, fmt.Errorf("init graph client: %w", err)
	}

	oidcHandler, err := auth.NewOIDCHandler(ctx, auth.OIDCConfig{
		IssuerURL:    cfg.OktaIssuer.String(),
		ClientID:     cfg.OktaClientID,
		ClientSecret: cfg.OktaClientSecret.Reveal(),
		BaseURL:      cfg.BaseURL,
		AdminGroup:   cfg.OktaAdminGroup,
		RBACGroupID:  cfg.EntraRBACGroupID,
		DB:           database,
		Sessions:     sessions,
		Resolver:     graphClient,
	})
	if err != nil {
		return nil, fmt.Errorf("init okta oidc: %w", err)
	}

	dec, err := buildProdDecider(cfg, logger)
	if err != nil {
		return nil, err
	}

	bifrostCoach, err := coach.NewBifrostFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("init bifrost coach: %w", err)
	}

	keyBytes, err := cfg.IntegrationEncryptionKeyBytes()
	if err != nil {
		return nil, fmt.Errorf("init integration key: %w", err)
	}
	keystore, err := integration.NewKeystore(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("init integration keystore: %w", err)
	}

	var blockedHosts []string
	for _, u := range []*url.URL{cfg.BaseURL, cfg.HooksBaseURL, cfg.BifrostBaseURL, cfg.TypeSafeBaseURL, cfg.OktaIssuer} {
		if u != nil && u.Hostname() != "" {
			blockedHosts = append(blockedHosts, u.Hostname())
		}
	}
	intClient := integration.NewSafeHTTPClient(integration.SafeClientConfig{
		BlockedHosts: blockedHosts,
		BlockedCIDRs: cfg.IntegrationBlockedCIDRs,
	})
	intRegistry := integration.NewDefaultRegistry(integration.DefaultRegistryConfig{
		WebhookAllowedHosts: cfg.IntegrationWebhookAllowedHosts,
		Logger:              logger,
	})
	dispatcher, err := integration.NewDispatcher(integration.DispatcherConfig{
		DB:                    database,
		Keystore:              keystore,
		Client:                intClient,
		Registry:              intRegistry,
		AllowsBody:            cfg.AllowsBodyForProvider,
		DisableThreadComments: !cfg.IntegrationThreadComments,
		Logger:                logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init integration dispatcher: %w", err)
	}

	stormLimiter := decider.NewStormLimiter(decider.DefaultStormLimitPerHour, nil)
	executor, err := mailrun.NewExecutor(mailrun.ExecutorConfig{
		DB:                    database,
		Graph:                 graphClient,
		Decider:               dec,
		StormLimiter:          stormLimiter,
		Keystore:              keystore,
		AllowsBody:            cfg.AllowsBodyForProvider,
		DisableThreadComments: !cfg.IntegrationThreadComments,
		OnDeliveriesEnqueued:  dispatcher.Notify,
		Logger:                logger,
	})
	if err != nil {
		return nil, err
	}

	runner, err := mailrun.NewRunner(mailrun.RunnerConfig{
		DB:                    database,
		Graph:                 graphClient,
		Executor:              executor,
		IntegrationDispatcher: dispatcher,
		CanaryUPNs:            cfg.RBACCanaryUPNs,
		OnCanaryHalt:          newSlackCanaryHaltNotifier(cfg.SlackWebhookURL.Reveal(), intClient, logger),
		SweepInterval:         2 * time.Minute,
		Logger:                logger,
	})
	if err != nil {
		return nil, err
	}

	var subs *mailrun.SubscriptionManager
	var webhookHandler *mailrun.WebhookHandler
	hooksHost := ""

	if cfg.HooksBaseURL != nil {
		hooksHost = cfg.HooksBaseURL.Host
		notifBase := cfg.HooksBaseURL.String()
		subs, err = mailrun.NewSubscriptionManager(mailrun.SubscriptionManagerConfig{
			DB:                       database,
			Graph:                    graphClient,
			NotificationURL:          notifBase + "/webhooks/graph",
			LifecycleNotificationURL: notifBase + "/webhooks/graph/lifecycle",
			Logger:                   logger,
		})
		if err != nil {
			return nil, fmt.Errorf("init subscription manager: %w", err)
		}
		if syncErr := subs.SyncFromDB(ctx); syncErr != nil {
			logger.Warn("mailchute: initial subscription cache sync failed", "error", syncErr.Error())
		}
		webhookHandler, err = mailrun.NewWebhookHandler(mailrun.WebhookConfig{
			TenantID:          cfg.GraphTenantID,
			Subscriptions:     subs,
			Waker:             runner,
			LeaseGate:         runner,
			Logger:            logger,
			TrustProxyHeaders: true,
		})
		if err != nil {
			return nil, fmt.Errorf("init webhook handler: %w", err)
		}
	}

	appVersion, appReleaseDate := resolveBuildInfo(version, releaseDate)
	srv, err := web.NewServer(web.Config{
		DB:                    database,
		Sessions:              sessions,
		OIDC:                  oidcHandler,
		Coach:                 bifrostCoach,
		Decider:               dec,
		StormLimiter:          stormLimiter,
		Executor:              executor,
		WebhookHandler:        webhookHandler,
		Keystore:              keystore,
		IntegrationClient:     intClient,
		IntegrationRegistry:   intRegistry,
		AllowsBody:            cfg.AllowsBodyForProvider,
		DisableThreadComments: !cfg.IntegrationThreadComments,
		OnSortingChanged: func(userID string, enabled bool) {
			if !enabled {
				return
			}
			runner.WakeUser(userID)
			if subs != nil {
				if leaseCtx, ok := runner.LeaseContext(); ok {
					go func() {
						rCtx, cancel := context.WithTimeout(leaseCtx, 30*time.Second)
						defer cancel()
						if err := subs.RenewExpiring(rCtx); err != nil {
							logger.Warn("mailchute: post-enable subscription ensure failed", "error", err.Error())
						}
					}()
				}
			}
		},
		OktaOrigin:   cfg.OktaOrigin(),
		HooksHost:    hooksHost,
		OrgName:      cfg.OrgName,
		Version:      appVersion,
		ReleaseDate:  appReleaseDate,
		CanaryHalted: runner.CanaryHalted,
		DevMode:      false,
		Logger:       logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init web server: %w", err)
	}

	return &appWiring{
		sessions: sessions,
		server:   srv,
		runner:   runner,
		subs:     subs,
		webhooks: webhookHandler,
	}, nil
}

func newSlackCanaryHaltNotifier(webhookURL string, client *integration.SafeHTTPClient, logger *slog.Logger) func(context.Context, string) {
	if strings.TrimSpace(webhookURL) == "" || client == nil {
		return nil
	}
	return func(ctx context.Context, reason string) {
		if ctx == nil {
			ctx = context.Background()
		}
		alertCtx, cancel := context.WithTimeout(ctx, slackAlertTimeout)
		defer cancel()

		payload, err := json.Marshal(struct {
			Text string `json:"text"`
		}{
			Text: "Mailchute RBAC canary halt latched: " + reason,
		})
		if err != nil {
			if logger != nil {
				logger.Warn("mailchute: marshal slack canary alert failed", "error", err.Error())
			}
			return
		}

		req, err := http.NewRequestWithContext(alertCtx, http.MethodPost, webhookURL, bytes.NewReader(payload))
		if err != nil {
			if logger != nil {
				logger.Warn("mailchute: build slack canary alert request failed")
			}
			return
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			if logger != nil {
				logger.Warn("mailchute: slack canary alert send failed", "error", err.Error())
			}
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if logger != nil {
				logger.Warn("mailchute: slack canary alert rejected", "status", resp.StatusCode)
			}
		}
	}
}

func buildProdDecider(cfg *config.Config, logger *slog.Logger) (decider.Decider, error) {
	switch cfg.DeciderProvider {
	case config.DeciderTypeSafeJev:
		baseURL := ""
		if cfg.TypeSafeBaseURL != nil {
			baseURL = cfg.TypeSafeBaseURL.String()
		}
		return decider.NewTypeSafeClient(decider.TypeSafeConfig{
			APIKey:  cfg.TypeSafeAPIKey.Reveal(),
			BaseURL: baseURL,
			Model:   cfg.DeciderModel,
			OnModelDrift: func(oldModel, newModel string) {
				logger.Warn("mailchute: decider model drift detected",
					"old_model", oldModel,
					"new_model", newModel,
				)
			},
		})
	case config.DeciderGoogleDecisions:
		return decider.NewGoogleClient(decider.GoogleConfig{
			APIKey: cfg.GoogleDecisionsAPIKey.Reveal(),
			Model:  cfg.DeciderModel,
		})
	default:
		return nil, fmt.Errorf("unsupported decider provider %q", cfg.DeciderProvider)
	}
}
