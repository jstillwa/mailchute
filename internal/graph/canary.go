package graph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const MinCanaryMailboxes = 2

// RBACCanaryCheck verifies that Exchange Online RBAC for Applications is actively
// restricting the app-only credential. At least two distinct permanent out-of-scope
// canary mailboxes are required, and EVERY canary must return exact HTTP 403 with
// OData code "ErrorAccessDenied". Any 200 (RBAC breach) or 404 (broken/missing canary)
// returns fatal ErrCanaryFailed; 5xx, 429, or network timeouts return ErrCanaryTransient.
func (c *Client) RBACCanaryCheck(ctx context.Context, canaryUPNs []string) error {
	canaries, err := normalizeDistinctCanaries(canaryUPNs)
	if err != nil {
		return err
	}

	token, err := c.tokens.Token(ctx)
	if err != nil {
		if errors.Is(err, ErrForbiddenEntraRole) || errors.Is(err, ErrMalformedAccessToken) {
			return fmt.Errorf("%w: %w", ErrCanaryFailed, err)
		}
		return fmt.Errorf("%w: acquire token: %w", ErrCanaryTransient, err)
	}
	if err := VerifyNoEntraMailRoles(token); err != nil {
		return fmt.Errorf("%w: %w", ErrCanaryFailed, err)
	}

	var fatalErr error
	var transientErr error

	for _, canary := range canaries {
		escapedCanary, segErr := requirePathSegment("canaryUPN", canary)
		if segErr != nil {
			return fmt.Errorf("%w: invalid canary %q: %w", ErrCanaryFailed, sanitizeIdentifier(canary), segErr)
		}

		reqURL := c.endpointURL("/v1.0/users/" + escapedCanary + "/mailFolders/Inbox/messages?$top=1&$select=id")
		_, status, probeErr := c.doRaw(ctx, canary, http.MethodGet, reqURL, nil, maxErrorBodyBytes, true)
		if probeErr == nil || (status >= 200 && status < 300) {
			if status == 0 {
				status = http.StatusOK
			}
			if fatalErr == nil {
				fatalErr = fmt.Errorf(
					"%w: canary %q returned HTTP %d instead of 403 ErrorAccessDenied (RBAC scope breach)",
					ErrCanaryFailed,
					sanitizeIdentifier(canary),
					status,
				)
			}
			continue
		}

		var ge *GraphError
		if errors.As(probeErr, &ge) {
			if ge.Status == http.StatusForbidden && ge.TopCode == "ErrorAccessDenied" {
				continue
			}
			if ge.Status == http.StatusTooManyRequests || (ge.Status >= 500 && ge.Status <= 599) {
				if transientErr == nil {
					transientErr = fmt.Errorf(
						"%w: canary %q returned status %d code=%s",
						ErrCanaryTransient,
						sanitizeIdentifier(canary),
						ge.Status,
						ge.Code,
					)
				}
				continue
			}
			if fatalErr == nil {
				fatalErr = fmt.Errorf(
					"%w: canary %q returned status %d code=%q (expected 403 ErrorAccessDenied)",
					ErrCanaryFailed,
					sanitizeIdentifier(canary),
					ge.Status,
					ge.Code,
				)
			}
			continue
		}

		if errors.Is(probeErr, ErrUnexpectedRedirect) ||
			errors.Is(probeErr, ErrUntrustedGraphURL) ||
			errors.Is(probeErr, ErrForbiddenEntraRole) ||
			errors.Is(probeErr, ErrMalformedAccessToken) {
			if fatalErr == nil {
				fatalErr = fmt.Errorf("%w: canary %q failed security check: %w", ErrCanaryFailed, sanitizeIdentifier(canary), probeErr)
			}
			continue
		}

		if transientErr == nil {
			transientErr = fmt.Errorf("%w: canary %q transport error: %w", ErrCanaryTransient, sanitizeIdentifier(canary), probeErr)
		}
		if ctx.Err() != nil {
			break
		}
	}

	if fatalErr != nil {
		return fatalErr
	}
	if transientErr != nil {
		return transientErr
	}
	return nil
}

func normalizeDistinctCanaries(canaryUPNs []string) ([]string, error) {
	seen := make(map[string]bool, len(canaryUPNs))
	distinct := make([]string, 0, len(canaryUPNs))

	for _, raw := range canaryUPNs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		distinct = append(distinct, trimmed)
	}

	if len(distinct) < MinCanaryMailboxes {
		return nil, fmt.Errorf(
			"%w: at least %d distinct permanent canary mailboxes are required, got %d",
			ErrCanaryFailed,
			MinCanaryMailboxes,
			len(distinct),
		)
	}
	return distinct, nil
}
