//go:build devmode

package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/coach"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/decider"
	"github.com/jstillwa/mailchute/internal/graph"
	"github.com/jstillwa/mailchute/internal/mailrun"
	"github.com/jstillwa/mailchute/internal/web"
)

func wireApp(ctx context.Context, cfg *config.Config, database *db.DB, logger *slog.Logger) (*appWiring, error) {
	sessions, err := auth.NewSessionManager(auth.SessionConfig{
		DB:      database,
		BaseURL: cfg.BaseURL,
		Secret:  []byte(cfg.SessionSecret.Reveal()),
	})
	if err != nil {
		return nil, fmt.Errorf("init sessions: %w", err)
	}

	mockGraph := seedDevMockMailbox()
	if err := seedDevGALCache(ctx, database, mockGraph); err != nil {
		return nil, fmt.Errorf("seed dev GAL cache: %w", err)
	}
	dec := decider.NewLocalDevDecider()
	devCoach := coach.NewDevCoach()
	stormLimiter := decider.NewStormLimiter(decider.DefaultStormLimitPerHour, nil)

	executor, err := mailrun.NewExecutor(mailrun.ExecutorConfig{
		DB:           database,
		Graph:        mockGraph,
		Decider:      dec,
		StormLimiter: stormLimiter,
		Logger:       logger,
	})
	if err != nil {
		return nil, err
	}

	runner, err := mailrun.NewRunner(mailrun.RunnerConfig{
		DB:                 database,
		Graph:              mockGraph,
		Executor:           executor,
		AllowEmptyCanaries: true,
		Logger:             logger,
	})
	if err != nil {
		return nil, err
	}

	srv, err := web.NewServer(web.Config{
		DB:           database,
		Sessions:     sessions,
		Coach:        devCoach,
		Decider:      dec,
		StormLimiter: stormLimiter,
		Executor:     executor,
		OktaOrigin:   cfg.OktaOrigin(),
		OrgName:      cfg.OrgName,
		DevMode:      cfg.DevMode,
		Logger:       logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init web server: %w", err)
	}

	return &appWiring{
		server: srv,
		runner: runner,
	}, nil
}

func seedDevGALCache(ctx context.Context, database *db.DB, mockGraph *graph.MockMailClient) error {
	users, err := mockGraph.ListGALUsers(ctx)
	if err != nil {
		return err
	}
	groups, members, err := mockGraph.ListGALGroupsWithMembers(ctx)
	if err != nil {
		return err
	}
	dbUsers := make([]db.GALUser, 0, len(users))
	for _, u := range users {
		dbUsers = append(dbUsers, db.GALUser{
			EntraOID:    u.ID,
			Email:       u.Email,
			DisplayName: u.DisplayName,
			Department:  u.Department,
			JobTitle:    u.JobTitle,
			Country:     u.Country,
		})
	}
	dbGroups := make([]db.GALGroup, 0, len(groups))
	for _, g := range groups {
		dbGroups = append(dbGroups, db.GALGroup{
			EntraID:     g.ID,
			DisplayName: g.DisplayName,
			Mail:        g.Mail,
			MemberCount: len(members[g.ID]),
		})
	}
	return database.ReplaceGALSnapshot(ctx, dbUsers, dbGroups, members)
}

func seedDevMockMailbox() *graph.MockMailClient {
	m := graph.NewMockMailClient("dev-rbac-group")
	devOID := "dev-oid-dev@example.com"
	m.SeedUser(graph.UserProfile{
		ID:                    devOID,
		UserPrincipalName:     "dev@example.com",
		Mail:                  "dev@example.com",
		DisplayName:           "Dev User",
		OnPremisesImmutableID: "dev-ad-dev@example.com",
		AccountEnabled:        true,
	}, true)

	for _, name := range []string{"Receipts & Bills", "Quotes & Estimates", "Newsletters", "IT Monitoring"} {
		m.SeedFolder(devOID, graph.Folder{DisplayName: name, Path: name})
	}

	now := time.Now().UTC()
	samples := []struct {
		id      string
		from    string
		name    string
		subject string
		body    string
	}{
		{
			id:      "dev-msg-1",
			from:    "payments-noreply@google.com",
			name:    "Google Workspace Billing",
			subject: "Re: Monthly Workspace Receipt — Action Required: Payment was declined",
			body:    "We could not charge Visa ending in 4821 for your Workspace account. Update payment details within 48 hours.",
		},
		{
			id:      "dev-msg-2",
			from:    "quotes@cdw.com",
			name:    "CDW Account Team",
			subject: "Renewal Proposal & Pricing Estimate — 12 Dell UltraSharp Monitors (#Q-44108)",
			body:    "Attached is formal quote #Q-44108 for 12 Dell U2724DE monitors at $468 each. Pricing valid 30 days; reply to approve PO.",
		},
		{
			id:      "dev-msg-3",
			from:    "jvance@example.com",
			name:    "Jordan Vance (CEO)",
			subject: "Quick review on Q2 board IT budget slide?",
			body:    "Can you double-check the cloud spend line on slide 9 before 3pm PT today?",
		},
		{
			id:      "dev-msg-4",
			from:    "billing@acme-lab.com",
			name:    "Acme Lab Supply",
			subject: "Invoice #8842 — San Diego Reagents Order",
			body:    "Thank you for your order. Invoice #8842 ($1,240.00) has been paid via ACH. Receipt attached.",
		},
		{
			id:      "dev-msg-5",
			from:    "daily@bayareatimes.com",
			name:    "Bay Area Times",
			subject: "Daily Briefing: Enterprise AI shifts to specialized classifiers",
			body:    "Today's 3-minute digest of Silicon Valley technology and biotech news. Unsubscribe anytime.",
		},
	}

	for i, s := range samples {
		m.SeedMessage(devOID, graph.MessageSummary{
			ID:                s.id,
			InternetMessageID: "<" + s.id + "@dev.local>",
			ConversationID:    "conv-" + s.id,
			Subject:           s.subject,
			From:              &graph.Recipient{EmailAddress: graph.EmailAddress{Name: s.name, Address: s.from}},
			ReceivedDateTime:  now.Add(time.Duration(i+1) * time.Minute),
			BodyPreview:       s.body,
		}, "text", s.body)
	}
	return m
}
