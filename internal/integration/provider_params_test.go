package integration

import (
	"errors"
	"testing"
)

type namedProvider struct {
	name string
	p    Provider
}

func nonJiraProviders(t *testing.T) []namedProvider {
	t.Helper()
	reg := NewDefaultRegistry(DefaultRegistryConfig{})
	out := make([]namedProvider, 0, 4)
	for _, id := range []string{"slack", "teams", "webhook"} {
		p, ok := reg.Get(id)
		if !ok || p == nil {
			t.Fatalf("default registry missing provider %q", id)
		}
		out = append(out, namedProvider{name: id, p: p})
	}
	out = append(out, namedProvider{
		name: "webhook_configured",
		p:    NewWebhookProvider([]string{"hooks.example.com"}),
	})
	return out
}

func TestNonJiraProvidersAcceptNilAndEmptyNodeParams(t *testing.T) {
	for _, np := range nonJiraProviders(t) {
		t.Run(np.name, func(t *testing.T) {
			if err := np.p.ValidateNodeParams(nil); err != nil {
				t.Fatalf("%s.ValidateNodeParams(nil) = %v, want nil", np.name, err)
			}
			if err := np.p.ValidateNodeParams(map[string]string{}); err != nil {
				t.Fatalf("%s.ValidateNodeParams(empty) = %v, want nil", np.name, err)
			}
		})
	}
}

func TestNonJiraProvidersRejectNonEmptyNodeParams(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]string
	}{
		{"jira_project_key", map[string]string{"project_key": "ENG"}},
		{"channel_param", map[string]string{"channel": "ops"}},
		{"empty_value_for_key", map[string]string{"k": ""}},
		{"empty_key_and_value", map[string]string{"": ""}},
		{"multiple_keys", map[string]string{"a": "1", "b": "2"}},
	}

	for _, np := range nonJiraProviders(t) {
		for _, tc := range cases {
			t.Run(np.name+"/"+tc.name, func(t *testing.T) {
				err := np.p.ValidateNodeParams(tc.params)
				if !errors.Is(err, ErrInvalidNodeParams) {
					t.Fatalf("%s.ValidateNodeParams(%v) = %v, want ErrInvalidNodeParams", np.name, tc.params, err)
				}
			})
		}
	}
}
