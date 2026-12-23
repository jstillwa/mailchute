package web

import (
	"html"
	"html/template"
	"regexp"
	"strings"
	"testing"
)

var webhookSecretRe = regexp.MustCompile(`whsec_[A-Za-z0-9+/=_-]+`)

// findWebhookSecret reads a secret the way a browser shows it: html/template
// writes "+" as "&#43;", and base64 secrets contain "+" at random positions.
func findWebhookSecret(page string) string {
	return webhookSecretRe.FindString(html.UnescapeString(page))
}

func TestFindWebhookSecretHandlesEveryBase64Character(t *testing.T) {
	banner := template.Must(template.New("banner").Parse(`<code>{{.}}</code>`))
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for _, c := range alphabet {
		secret := "whsec_" + string(c) + "abc" + string(c) + "def="
		var page strings.Builder
		if err := banner.Execute(&page, secret); err != nil {
			t.Fatal(err)
		}
		if got := findWebhookSecret(page.String()); got != secret {
			t.Errorf("findWebhookSecret(%q) = %q, want %q", page.String(), got, secret)
		}
	}
}
