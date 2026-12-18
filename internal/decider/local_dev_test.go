//go:build devmode

package decider

import (
	"context"
	"testing"
	"time"

	"github.com/jstillwa/mailchute/internal/engine"
	"github.com/jstillwa/mailchute/internal/ir"
)

func TestLocalDevDeciderModesAndEngineIntegration(t *testing.T) {
	d := NewLocalDevDecider()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	w, err := ir.Template("boss_jev")
	if err != nil {
		t.Fatal(err)
	}
	res, err := engine.Trace(context.Background(), w, engine.Email{
		FromAddress: "billing@amazon.example",
		Subject:     "Amazon Business order #114-8921 shipped — paid receipt attached",
		Body:        "Completed order receipt and shipping confirmation for your invoice.",
		ReceivedAt:  now,
	}, engine.Deps{
		Now:    now,
		Decide: ToEngineFunc(d, "dev-user", nil),
	})
	if err != nil {
		t.Fatalf("boss_jev trace with local_dev: %v", err)
	}
	if res.Effects.Folder != "Receipts & Bills" {
		t.Fatalf("expected Receipts & Bills, got %q (summary=%s)", res.Effects.Folder, res.Summary)
	}

	u, err := ir.Template("urgency_scale")
	if err != nil {
		t.Fatal(err)
	}
	res2, err := engine.Trace(context.Background(), u, engine.Email{
		FromAddress: "alerts@stripe.example",
		Subject:     "Action required: payment was declined immediately",
		Body:        "Urgent declined payment alert — outage risk today.",
		ReceivedAt:  now,
	}, engine.Deps{
		Now:    now,
		Decide: ToEngineFunc(d, "dev-user", nil),
	})
	if err != nil {
		t.Fatalf("urgency_scale trace with local_dev: %v", err)
	}
	if res2.Effects.Placement != ir.PlacementKeepInbox || !res2.Effects.Flag {
		t.Fatalf("expected urgent KeepInbox + Flag, got %+v", res2.Effects)
	}
}
