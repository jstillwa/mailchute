package ir

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

const wantMaxParamValueRunes = 4096

func compactJSONOfRunes(t *testing.T, totalRunes int, fill string) string {
	t.Helper()
	const prefix = `{"field":"`
	const suffix = `"}`
	overhead := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(suffix)
	fillRunes := utf8.RuneCountInString(fill)
	if totalRunes < overhead || fillRunes == 0 {
		t.Fatalf("invalid compactJSONOfRunes args: total=%d fill=%q", totalRunes, fill)
	}
	need := totalRunes - overhead
	var b strings.Builder
	for need >= fillRunes {
		b.WriteString(fill)
		need -= fillRunes
	}
	for range need {
		b.WriteByte('x')
	}
	out := prefix + b.String() + suffix
	if got := utf8.RuneCountInString(out); got != totalRunes {
		t.Fatalf("constructed value has %d runes, want %d", got, totalRunes)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("constructed value is not valid JSON")
	}
	return out
}

func assertIntegrationParamsRejected(t *testing.T, w *Workflow, nodeID NodeID) {
	t.Helper()
	matchParams := func(p Problem) bool {
		return p.NodeID == nodeID && (p.Field == "params" || strings.HasPrefix(p.Field, "params."))
	}
	wantProblemMatching(t, Validate(w), "Validate params problem", matchParams)
	wantProblemMatching(t, ValidateNode(w, nodeID), "ValidateNode params problem", matchParams)
}

func TestIntegrationParamBoundsConstants(t *testing.T) {
	if MaxParamValueRunes != wantMaxParamValueRunes {
		t.Fatalf("MaxParamValueRunes = %d, want %d", MaxParamValueRunes, wantMaxParamValueRunes)
	}
	if MaxIntegrationParams != 6 {
		t.Fatalf("MaxIntegrationParams = %d, want 6", MaxIntegrationParams)
	}
	if MaxBytes != 256*1024 {
		t.Fatalf("MaxBytes = %d, want %d", MaxBytes, 256*1024)
	}
}

func TestIntegrationParamValueAllowsExact4096RunesASCIIJSON(t *testing.T) {
	val := compactJSONOfRunes(t, wantMaxParamValueRunes, "a")
	w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
		ConnectionID: "conn_jira_1",
		Params:       map[string]string{"extra_fields_json": val},
	}))

	if err := Validate(w); err != nil {
		t.Fatalf("Validate rejected 4096-rune ASCII JSON param: %v", err)
	}
	if err := ValidateNode(w, "i"); err != nil {
		t.Fatalf("ValidateNode rejected 4096-rune ASCII JSON param: %v", err)
	}

	raw, err := Marshal(w)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	parsed, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := parsed.Nodes["i"].Integration.Params["extra_fields_json"]; got != val {
		t.Fatalf("round-trip altered 4096-rune param value (got %d runes)", utf8.RuneCountInString(got))
	}
}

func TestIntegrationParamValueAllowsExact4096RunesMultiByteUTF8JSON(t *testing.T) {
	// Mix 2-byte, 3-byte, and 4-byte UTF-8 runes so byte length exceeds 4096 while rune count is exactly 4096.
	val := compactJSONOfRunes(t, wantMaxParamValueRunes, "é日🚀")
	if len(val) <= wantMaxParamValueRunes {
		t.Fatalf("expected multi-byte UTF-8 payload > %d bytes, got %d", wantMaxParamValueRunes, len(val))
	}

	w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
		ConnectionID: "conn_jira_1",
		Params:       map[string]string{"extra_fields_json": val},
	}))

	if err := Validate(w); err != nil {
		t.Fatalf("Validate rejected 4096-rune UTF-8 JSON param: %v", err)
	}
	if err := ValidateNode(w, "i"); err != nil {
		t.Fatalf("ValidateNode rejected 4096-rune UTF-8 JSON param: %v", err)
	}
}

func TestIntegrationParamValueRejects4097Runes(t *testing.T) {
	cases := []struct {
		name string
		val  string
	}{
		{"ascii_json_4097_runes", compactJSONOfRunes(t, wantMaxParamValueRunes+1, "a")},
		{"multibyte_utf8_json_4097_runes", compactJSONOfRunes(t, wantMaxParamValueRunes+1, "é日🚀")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
				ConnectionID: "conn_jira_1",
				Params:       map[string]string{"extra_fields_json": tc.val},
			}))
			assertIntegrationParamsRejected(t, w, "i")
		})
	}
}

func TestIntegrationParamValueRejectsRawControlCharacters(t *testing.T) {
	cases := []struct {
		name string
		val  string
	}{
		{"raw_lf", "{\"field\":\"line1\nline2\"}"},
		{"raw_cr", "{\"field\":\"line1\rline2\"}"},
		{"raw_tab", "{\"field\":\"col1\tcol2\"}"},
		{"raw_nul", "{\"field\":\"a\x00b\"}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if utf8.RuneCountInString(tc.val) >= wantMaxParamValueRunes {
				t.Fatalf("test value must stay under %d runes", wantMaxParamValueRunes)
			}
			w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
				ConnectionID: "conn_jira_1",
				Params:       map[string]string{"extra_fields_json": tc.val},
			}))
			assertIntegrationParamsRejected(t, w, "i")
		})
	}
}

func TestIntegrationParamValueAllowsEscapedNewlineInCompactJSON(t *testing.T) {
	const prefix = `{"description":"line1\nline2\t`
	const suffix = `"}`
	padLen := wantMaxParamValueRunes - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
	val := prefix + strings.Repeat("a", padLen) + suffix
	if got := utf8.RuneCountInString(val); got != wantMaxParamValueRunes {
		t.Fatalf("rune count = %d, want %d", got, wantMaxParamValueRunes)
	}
	if !json.Valid([]byte(val)) {
		t.Fatalf("escaped compact JSON is invalid")
	}

	w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
		ConnectionID: "conn_jira_1",
		Params:       map[string]string{"extra_fields_json": val},
	}))

	if err := Validate(w); err != nil {
		t.Fatalf("Validate rejected compact JSON with escaped newline: %v", err)
	}
	if err := ValidateNode(w, "i"); err != nil {
		t.Fatalf("ValidateNode rejected compact JSON with escaped newline: %v", err)
	}
}

func TestIntegrationParamCountBounds(t *testing.T) {
	t.Run("accepts_six_params_at_max_rune_value", func(t *testing.T) {
		val := compactJSONOfRunes(t, wantMaxParamValueRunes, "a")
		params := map[string]string{
			"k1": val,
			"k2": val,
			"k3": val,
			"k4": val,
			"k5": val,
			"k6": val,
		}
		w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
			ConnectionID: "conn_jira_1",
			Params:       params,
		}))
		if err := Validate(w); err != nil {
			t.Fatalf("Validate rejected 6 valid params: %v", err)
		}
		if err := ValidateNode(w, "i"); err != nil {
			t.Fatalf("ValidateNode rejected 6 valid params: %v", err)
		}
	})

	t.Run("rejects_seven_params", func(t *testing.T) {
		params := map[string]string{
			"k1": "1",
			"k2": "2",
			"k3": "3",
			"k4": "4",
			"k5": "5",
			"k6": "6",
			"k7": "7",
		}
		w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
			ConnectionID: "conn_jira_1",
			Params:       params,
		}))
		assertIntegrationParamsRejected(t, w, "i")
	})
}

func TestIntegrationParamKeyPatternEnforced(t *testing.T) {
	t.Run("accepts_boundary_valid_keys", func(t *testing.T) {
		w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
			ConnectionID: "conn_jira_1",
			Params: map[string]string{
				"a":                     "min-length",
				"key_09":                "digits-and-underscore",
				strings.Repeat("z", 32): "max-length",
			},
		}))
		if err := Validate(w); err != nil {
			t.Fatalf("Validate rejected valid param keys: %v", err)
		}
		if err := ValidateNode(w, "i"); err != nil {
			t.Fatalf("ValidateNode rejected valid param keys: %v", err)
		}
	})

	invalidKeys := []struct {
		name string
		key  string
	}{
		{"empty", ""},
		{"uppercase", "ProjectKey"},
		{"hyphen", "project-key"},
		{"space", "project key"},
		{"dot", "project.key"},
		{"dollar", "$key"},
		{"33_chars", strings.Repeat("a", 33)},
	}
	for _, tc := range invalidKeys {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			w := newWorkflow("i", integrationNode("i", "Create Jira", Integration{
				ConnectionID: "conn_jira_1",
				Params:       map[string]string{tc.key: "v"},
			}))
			assertIntegrationParamsRejected(t, w, "i")
		})
	}
}

// buildIntegrationFanoutWorkflow places count leaf integration nodes under a
// balanced binary tree of rule nodes (depth <= 5, 1 integration per path, no
// And nodes) so only total encoded byte size changes with count.
func buildIntegrationFanoutWorkflow(t *testing.T, count int) *Workflow {
	t.Helper()
	if count < 2 || count > 16 {
		t.Fatalf("count must be in 2..16, got %d", count)
	}
	val := compactJSONOfRunes(t, wantMaxParamValueRunes, "a")
	fullParams := func() map[string]string {
		return map[string]string{
			"k1": val,
			"k2": val,
			"k3": val,
			"k4": val,
			"k5": val,
			"k6": val,
		}
	}

	nodes := make([]*Node, 0, 2*count-1)
	ruleSeq := 0
	var build func(lo, hi int) NodeID
	build = func(lo, hi int) NodeID {
		if lo == hi {
			leafID := NodeID(fmt.Sprintf("n_int_%02d", lo))
			nodes = append(nodes, integrationNode(leafID, fmt.Sprintf("Int %d", lo), Integration{
				ConnectionID: "conn_jira_1",
				Params:       fullParams(),
			}))
			return leafID
		}
		mid := (lo + hi) / 2
		left := build(lo, mid)
		right := build(mid+1, hi)
		ruleSeq++
		rid := NodeID(fmt.Sprintf("n_rule_%02d", ruleSeq))
		nodes = append(nodes, ruleNode(rid, fmt.Sprintf("Rule %d", ruleSeq), FieldFrom, fmt.Sprintf("r%d@example.com", ruleSeq), left, right))
		return rid
	}

	rootID := build(1, count)
	return newWorkflow(rootID, nodes...)
}

func TestWorkflowAllowsMultiple4096RuneIntegrationNodesUnderMaxBytes(t *testing.T) {
	w := buildIntegrationFanoutWorkflow(t, 10)
	data, err := Marshal(w)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(data) > MaxBytes {
		t.Fatalf("expected 10-node workflow <= %d bytes, got %d", MaxBytes, len(data))
	}
	if err := Validate(w); err != nil {
		t.Fatalf("Validate rejected valid workflow under MaxBytes (%d bytes): %v", len(data), err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("Parse rejected valid workflow under MaxBytes (%d bytes): %v", len(data), err)
	}
}

func TestWorkflowRejectsOversizedDocumentEvenWithValid4096RuneParams(t *testing.T) {
	w := buildIntegrationFanoutWorkflow(t, 12)
	data, err := Marshal(w)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(data) <= MaxBytes {
		t.Fatalf("expected 12-node workflow > %d bytes, got %d", MaxBytes, len(data))
	}

	wantSizeProblem := func(p Problem) bool {
		return p.NodeID == "" && p.Field == "" && strings.Contains(p.Message, fmt.Sprintf("%d", MaxBytes))
	}
	wantProblemMatching(t, Validate(w), "Validate MaxBytes exceeded", wantSizeProblem)
	wantProblemMatching(t, ValidateNode(w, "n_int_01"), "ValidateNode MaxBytes exceeded", wantSizeProblem)

	if _, err := Parse(data); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Parse(%d bytes) err = %v, want ErrTooLarge", len(data), err)
	}
}
