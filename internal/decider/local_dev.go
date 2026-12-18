//go:build devmode

package decider

import (
	"context"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	LocalDevProviderName = "local_dev"
	LocalDevModelName    = "local-dev-heuristic"
)

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true,
	"in": true, "on": true, "at": true, "to": true, "for": true, "of": true,
	"with": true, "by": true, "from": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "this": true, "that": true,
	"these": true, "those": true, "it": true, "its": true, "my": true, "your": true,
	"our": true, "we": true, "you": true, "me": true, "any": true, "all": true,
	"not": true, "no": true, "email": true, "emails": true, "mail": true,
	"message": true, "messages": true, "about": true, "into": true, "out": true,
	"up": true, "has": true, "have": true, "had": true, "will": true, "can": true,
	"just": true, "new": true, "hi": true, "hello": true, "thanks": true,
	"thank": true, "please": true, "here": true, "there": true, "hour": true,
	"hours": true, "day": true, "days": true, "week": true, "weeks": true,
	"month": true, "year": true, "time": true, "before": true, "after": true,
	"next": true, "online": true, "view": true, "does": true, "need": true,
}

var (
	reHighUrgency = regexp.MustCompile(`(?i)(outage|declined|overdue|urgent|immediately|down|critical)`)
	reMedUrgency  = regexp.MustCompile(`(?i)(today|deadline|asap|approval|friday)`)
	reLowUrgency  = regexp.MustCompile(`(?i)(newsletter|fyi|digest|no action)`)
)

// LocalDevDecider is a deterministic offline port of mocks/shared/tree-engine.js
// compiled only under -tags devmode.
type LocalDevDecider struct{}

var _ Decider = (*LocalDevDecider)(nil)

// NewLocalDevDecider returns the offline devmode heuristic decider.
func NewLocalDevDecider() *LocalDevDecider {
	return &LocalDevDecider{}
}

// Decide evaluates req deterministically using the token/stem heuristic.
func (d *LocalDevDecider) Decide(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := ValidateQuestion(req.Question); err != nil {
		return Response{}, err
	}

	var resp Response
	switch req.Question.Mode {
	case ir.ModeChoice:
		resp = evalLocalChoice(req.Question, req.Email)
	case ir.ModeYesNo:
		resp = evalLocalYesNo(req.Question, req.Email)
	case ir.ModeScale:
		resp = evalLocalScale(req.Question, req.Email)
	}
	resp.Provider = LocalDevProviderName
	resp.Model = LocalDevModelName
	return ValidateResponse(req.Question, resp)
}

type tokenPair struct {
	raw  string
	stem string
}

func stemWord(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 4 && strings.HasSuffix(w, "ing"):
		return w[:len(w)-3]
	case len(w) > 3 && strings.HasSuffix(w, "es") && !strings.HasSuffix(w, "ses"):
		return w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	default:
		return w
	}
}

func tokenizePairs(text string) []tokenPair {
	lower := strings.ToLower(text)
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out []tokenPair
	for _, raw := range words {
		if len(raw) < 3 || stopWords[raw] {
			continue
		}
		st := stemWord(raw)
		if stopWords[st] {
			continue
		}
		out = append(out, tokenPair{raw: raw, stem: st})
	}
	return out
}

func domainOf(addr string) string {
	s := strings.ToLower(strings.TrimSpace(addr))
	if idx := strings.LastIndex(s, "@"); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func evalLocalChoice(q Question, email EmailState) Response {
	emailPairs := tokenizePairs(email.Subject + " " + email.Subject + " " + email.BodyPreview + " " + email.FromName + " " + domainOf(email.From))
	emailSet := make(map[string]int, len(emailPairs))
	wordByStem := make(map[string]string, len(emailPairs))
	for _, ep := range emailPairs {
		emailSet[ep.stem]++
		if _, ok := wordByStem[ep.stem]; !ok {
			wordByStem[ep.stem] = ep.raw
		}
	}

	type scoredBucket struct {
		id   string
		name string
		raw  float64
		prob float64
		pct  int
		hits []string
	}

	scored := make([]scoredBucket, 0, len(q.Buckets))
	for _, b := range q.Buckets {
		pos := tokenizePairs(b.Name + " " + b.Name + " " + b.Description + " " + b.Example)
		neg := tokenizePairs(b.NotHere)

		raw := 0.05
		var hits []string
		seenP := make(map[string]bool, len(pos))
		for _, p := range pos {
			if seenP[p.stem] {
				continue
			}
			seenP[p.stem] = true
			if cnt := emailSet[p.stem]; cnt > 0 {
				if cnt > 3 {
					cnt = 3
				}
				raw += 1.0 + float64(cnt)*0.25
				if w := wordByStem[p.stem]; w != "" {
					hits = append(hits, w)
				} else {
					hits = append(hits, p.raw)
				}
			}
		}
		seenN := make(map[string]bool, len(neg))
		pen := 0.0
		for _, n := range neg {
			if seenN[n.stem] {
				continue
			}
			seenN[n.stem] = true
			if emailSet[n.stem] > 0 {
				pen += 0.9
			}
		}
		raw = math.Max(0.05, raw-pen)
		scored = append(scored, scoredBucket{
			id:   b.ID,
			name: b.Name,
			raw:  raw,
			hits: hits,
		})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].raw > scored[j].raw
	})

	maxRaw := scored[0].raw
	expSum := 0.0
	weights := make([]float64, len(scored))
	for i := range scored {
		w := math.Exp((scored[i].raw - maxRaw) * 1.15)
		weights[i] = w
		expSum += w
	}

	probs := make(map[string]float64, len(scored))
	for i := range scored {
		p := weights[i] / expSum
		scored[i].prob = p
		scored[i].pct = int(math.Round(p * 100))
		probs[scored[i].id] = p
	}

	winner := scored[0]
	var runnerUp *scoredBucket
	if len(scored) > 1 {
		runnerUp = &scored[1]
	}
	gap := 100
	if runnerUp != nil {
		gap = winner.pct - runnerUp.pct
	}
	closeCall := runnerUp != nil && len(runnerUp.hits) > 0 && gap <= 16

	cutoffs := map[ir.Caution]int{
		ir.CautionCautious:  70,
		ir.CautionBalanced:  50,
		ir.CautionAssertive: 35,
	}
	cutoff := cutoffs[q.Caution]
	if cutoff == 0 {
		cutoff = 50
	}

	matched := winner.hits
	if len(matched) > 4 {
		matched = matched[:4]
	}

	if len(winner.hits) == 0 || winner.pct < cutoff || (closeCall && q.Caution != ir.CautionAssertive) {
		reason := "No bucket reached enough certainty (" + winner.name + " was closest), routed to Other / Unsure."
		if closeCall {
			reason = "Too close between " + winner.name + " and " + runnerUp.name + ", routed to Other / Unsure."
		}
		return Response{
			BucketID:      ir.BranchOther,
			Confidence:    0,
			Probabilities: probs,
			Reason:        reason,
			MatchedTerms:  matched,
		}
	}

	topTerms := matched
	if len(topTerms) > 3 {
		topTerms = topTerms[:3]
	}
	return Response{
		BucketID:      winner.id,
		Confidence:    winner.prob,
		Probabilities: probs,
		Reason:        "Matched " + winner.name + " (" + strings.Join(topTerms, ", ") + ").",
		MatchedTerms:  matched,
	}
}

func evalLocalYesNo(q Question, email EmailState) Response {
	emailPairs := tokenizePairs(email.Subject + " " + email.BodyPreview)
	emailSet := make(map[string]int, len(emailPairs))
	wordByStem := make(map[string]string, len(emailPairs))
	for _, ep := range emailPairs {
		emailSet[ep.stem]++
		if _, ok := wordByStem[ep.stem]; !ok {
			wordByStem[ep.stem] = ep.raw
		}
	}

	yesPairs := tokenizePairs(q.Question + " " + q.YesCriteria)
	noPairs := tokenizePairs(q.NoCriteria)

	yesScore := 0.0
	noScore := 0.0
	var yesHits []string
	seenY := make(map[string]bool, len(yesPairs))
	for _, y := range yesPairs {
		if seenY[y.stem] {
			continue
		}
		seenY[y.stem] = true
		if emailSet[y.stem] > 0 {
			yesScore += 1.0
			if w := wordByStem[y.stem]; w != "" {
				yesHits = append(yesHits, w)
			} else {
				yesHits = append(yesHits, y.raw)
			}
		}
	}

	seenN := make(map[string]bool, len(noPairs))
	for _, n := range noPairs {
		if seenN[n.stem] {
			continue
		}
		seenN[n.stem] = true
		if emailSet[n.stem] > 0 {
			noScore += 1.0
		}
	}

	prob := 1.0 / (1.0 + math.Exp(-(yesScore-noScore-0.3)*1.1))
	conf := math.Max(prob, 1-prob)
	if len(yesHits) > 4 {
		yesHits = yesHits[:4]
	}

	return Response{
		Probability:  prob,
		Confidence:   conf,
		MatchedTerms: yesHits,
	}
}

func evalLocalScale(q Question, email EmailState) Response {
	emailPairs := tokenizePairs(email.Subject + " " + email.BodyPreview)
	emailSet := make(map[string]int, len(emailPairs))
	for _, ep := range emailPairs {
		emailSet[ep.stem]++
	}

	bestIdx := 1
	bestScore := -1
	for lvIdx, lvText := range q.Levels {
		lp := tokenizePairs(lvText)
		sc := 0
		for _, p := range lp {
			if emailSet[p.stem] > 0 {
				sc++
			}
		}
		if sc > bestScore {
			bestScore = sc
			bestIdx = lvIdx
		}
	}

	if bestScore <= 0 {
		comb := email.Subject + " " + email.BodyPreview
		switch {
		case reHighUrgency.MatchString(comb):
			bestIdx = len(q.Levels) - 1
		case reMedUrgency.MatchString(comb):
			bestIdx = max(0, len(q.Levels)-2)
		case reLowUrgency.MatchString(comb):
			bestIdx = 0
		default:
			bestIdx = min(1, len(q.Levels)-1)
		}
	}

	return Response{
		Rating:     bestIdx + 1,
		Confidence: 0.84,
	}
}
