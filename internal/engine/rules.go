package engine

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jstillwa/mailchute/internal/ir"
)

// previewRunes is how much of the body preview_contains reads.
const previewRunes = 400

var rsvpSubject = regexp.MustCompile(`(?i)^(accepted|declined|tentative|tentatively accepted):`)

// ruleOutcome is the result of one deterministic rule check.
type ruleOutcome struct {
	matched      bool
	matchedField ir.RuleField
	reason       string
	terms        []string
	thread       *ThreadRoute
	jiraNodeIDs  []string
}

// evalRule runs one of the deterministic rule matchers. Text matching is
// case-insensitive substring matching on comma-separated terms, except
// subject_regex, which runs the user's RE2 pattern as written.
func evalRule(ctx context.Context, w *ir.Workflow, r *ir.Rule, email Email, deps Deps) (ruleOutcome, error) {
	terms := ir.SplitTerms(r.Value)
	from := strings.ToLower(strings.TrimSpace(email.FromAddress))
	subject := email.Subject

	switch r.Field {
	case ir.FieldFrom:
		if t, ok := firstTerm(terms, func(t string) bool { return addressMatches(from, t) }); ok {
			return hit(t, "Sender matches %s.", t), nil
		}
		return miss("Sender (%s) did not match %s.", orUnknown(from), r.Value), nil

	case ir.FieldDomain:
		dom := domainOf(from)
		if t, ok := firstTerm(terms, func(t string) bool { return domainMatches(dom, t) }); ok {
			return hit(t, "Sender domain matches %s.", t), nil
		}
		return miss("Domain (%s) did not match %s.", orUnknown(dom), r.Value), nil

	case ir.FieldToCc:
		recipients := make([]string, 0, len(email.To)+len(email.Cc))
		for _, a := range append(append([]string(nil), email.To...), email.Cc...) {
			if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
				recipients = append(recipients, a)
			}
		}
		t, ok := firstTerm(terms, func(t string) bool {
			for _, a := range recipients {
				if addressMatches(a, t) {
					return true
				}
			}
			return false
		})
		if ok {
			return hit(t, "A To/Cc recipient matches %s.", t), nil
		}
		return miss("No To/Cc recipient matched %s.", r.Value), nil

	case ir.FieldSubjectContains:
		lower := strings.ToLower(subject)
		if t, ok := firstTerm(terms, func(t string) bool { return strings.Contains(lower, t) }); ok {
			return hit(t, "Subject contains %q.", t), nil
		}
		return miss("Subject did not contain %s.", r.Value), nil

	case ir.FieldSubjectStarts:
		lower := strings.ToLower(strings.TrimSpace(subject))
		if t, ok := firstTerm(terms, func(t string) bool { return strings.HasPrefix(lower, t) }); ok {
			return hit(t, "Subject starts with %q.", t), nil
		}
		return miss("Subject did not start with %s.", r.Value), nil

	case ir.FieldSubjectRegex:
		if len(r.Value) == 0 {
			return miss("No pattern set."), nil
		}
		re, err := regexp.Compile(r.Value)
		if err != nil {
			return miss("Pattern does not compile."), nil
		}
		loc := re.FindStringIndex(subject)
		if loc == nil {
			return miss("Subject did not match the pattern."), nil
		}
		out := ruleOutcome{matched: true, reason: "Subject matches the pattern."}
		if m := subject[loc[0]:loc[1]]; strings.TrimSpace(m) != "" {
			out.terms = []string{m}
		}
		return out, nil

	case ir.FieldIsRSVP:
		trimmed := strings.TrimSpace(subject)
		if loc := rsvpSubject.FindStringIndex(trimmed); loc != nil {
			return hit(trimmed[:loc[1]-1], "Matched a calendar meeting reply subject."), nil
		}
		return miss("Not a calendar meeting reply."), nil

	case ir.FieldHasAttachment:
		if email.HasAttachments {
			return ruleOutcome{matched: true, reason: "Email has an attachment."}, nil
		}
		return miss("No attachment."), nil

	case ir.FieldHasUnsubscribe:
		if strings.Contains(strings.ToLower(email.Body), "unsubscribe") {
			return hit("unsubscribe", "Email contains an unsubscribe link."), nil
		}
		if email.HasListUnsubscribe {
			return ruleOutcome{matched: true, reason: "Email carries a List-Unsubscribe header."}, nil
		}
		return miss("No unsubscribe link found."), nil

	case ir.FieldAgeDays:
		days, err := strconv.Atoi(strings.TrimSpace(r.Value))
		if err != nil || days < 0 {
			return miss("Age rule has no valid day count."), nil
		}
		if deps.Now.IsZero() {
			return ruleOutcome{}, ErrNoClock
		}
		if email.ReceivedAt.IsZero() {
			return miss("Received time is unknown."), nil
		}
		age := deps.Now.Sub(email.ReceivedAt)
		if age >= time.Duration(days)*24*time.Hour {
			return ruleOutcome{matched: true, reason: fmt.Sprintf("Received %d+ days ago.", days)}, nil
		}
		return miss("Received less than %d days ago.", days), nil

	case ir.FieldPreviewContains:
		lowerSubject := strings.ToLower(subject)
		lowerPreview := strings.ToLower(firstRunes(email.Body, previewRunes))
		if t, ok := firstTerm(terms, func(t string) bool {
			return strings.Contains(lowerSubject, t) || strings.Contains(lowerPreview, t)
		}); ok {
			return hit(t, "Matched %q in subject or preview.", t), nil
		}
		return miss("Did not match any of: %s.", r.Value), nil

	case ir.FieldFromGroup:
		if deps.GALMemberLookup == nil || from == "" {
			return miss("Directory lookup unavailable for %s.", r.Value), nil
		}
		matched, err := deps.GALMemberLookup(ctx, r.Value, from)
		if err != nil {
			return ruleOutcome{}, fmt.Errorf("engine: gal member lookup: %w", err)
		}
		if !matched {
			return miss("Sender (%s) is not in %s.", from, r.Value), nil
		}
		senderTerm := strings.TrimSpace(email.FromAddress)
		if senderTerm == "" {
			senderTerm = from
		}
		return ruleOutcome{
			matched:      true,
			matchedField: ir.FieldFrom,
			reason:       fmt.Sprintf("Sender (%s) belongs to %s.", senderTerm, r.Value),
			terms:        []string{senderTerm},
		}, nil

	case ir.FieldKnownThread:
		return evalKnownThread(ctx, w, r, email, deps)
	}
	return miss("Unknown rule field %q.", r.Field), nil
}

func evalKnownThread(ctx context.Context, w *ir.Workflow, r *ir.Rule, email Email, deps Deps) (ruleOutcome, error) {
	allowJiraFollowUp := r.YesNextID == "" && deps.JiraThreadFollowUp != nil
	if email.ConversationID == "" || (deps.KnownThread == nil && !allowJiraFollowUp) {
		return miss("New conversation with no tracked folder yet."), nil
	}
	var thread *ThreadRoute
	if deps.KnownThread != nil {
		route, ok, err := deps.KnownThread(ctx, email.ConversationID)
		if err != nil {
			return ruleOutcome{}, fmt.Errorf("engine: known thread lookup: %w", err)
		}
		if ok {
			thread = &route
		}
	}
	var jiraNodeIDs []string
	if allowJiraFollowUp {
		rawIDs, err := deps.JiraThreadFollowUp(ctx, email.ConversationID, slices.Clone(email.ReplyTargetIDs))
		if err != nil {
			return ruleOutcome{}, fmt.Errorf("engine: jira thread follow-up lookup: %w", err)
		}
		jiraNodeIDs = filterActiveThreadedIntegrations(w, rawIDs)
	}
	if thread == nil && len(jiraNodeIDs) == 0 {
		return miss("New conversation with no tracked folder yet."), nil
	}
	var reason string
	switch {
	case thread != nil && len(jiraNodeIDs) > 0:
		reason = fmt.Sprintf("Conversation already tracked to %s and linked to a Jira thread.", thread.DestinationFolder)
	case thread != nil:
		reason = fmt.Sprintf("Conversation already tracked to %s.", thread.DestinationFolder)
	default:
		reason = "Conversation already linked to a tracked Jira thread."
	}
	return ruleOutcome{
		matched:     true,
		reason:      reason,
		thread:      thread,
		jiraNodeIDs: jiraNodeIDs,
	}, nil
}

func filterActiveThreadedIntegrations(w *ir.Workflow, nodeIDs []string) []string {
	if w == nil || len(nodeIDs) == 0 {
		return nil
	}
	var active []string
	for _, rawID := range nodeIDs {
		if !isActiveThreadedIntegration(w.Nodes[ir.NodeID(rawID)]) || slices.Contains(active, rawID) {
			continue
		}
		active = append(active, rawID)
	}
	return active
}

func isActiveThreadedIntegration(n *ir.Node) bool {
	return n != nil &&
		n.Type == ir.TypeIntegration &&
		n.Integration != nil &&
		n.Integration.Params["thread_comments"] == "1"
}

func hit(term, format string, args ...any) ruleOutcome {
	return ruleOutcome{matched: true, reason: fmt.Sprintf(format, args...), terms: []string{term}}
}

func miss(format string, args ...any) ruleOutcome {
	return ruleOutcome{reason: fmt.Sprintf(format, args...)}
}

func firstTerm(terms []string, match func(string) bool) (string, bool) {
	for _, t := range terms {
		if match(t) {
			return t, true
		}
	}
	return "", false
}

func addressMatches(addr, term string) bool {
	return addr != "" && strings.Contains(addr, term)
}

func domainMatches(dom, term string) bool {
	term = strings.TrimPrefix(term, "@")
	return dom != "" && term != "" && (dom == term || strings.HasSuffix(dom, "."+term))
}

func domainOf(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 {
		return addr[i+1:]
	}
	return addr
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// firstRunes returns at most n runes of s without splitting a rune.
func firstRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
