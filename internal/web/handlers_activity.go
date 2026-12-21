package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/ir"
	"github.com/jstillwa/mailchute/internal/mailrun"
)

var allowedActivitySorts = map[string]db.DecisionSort{
	"decided_at":         db.SortDecidedAt,
	"received_at":        db.SortReceivedAt,
	"sender":             db.SortSender,
	"subject":            db.SortSubject,
	"destination_folder": db.SortDestination,
}

var allowedActivityLimits = map[int]bool{
	25:  true,
	50:  true,
	100: true,
}

func parseActivityLimit(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || !allowedActivityLimits[n] {
		return 50
	}
	return n
}

func parseActivityPage(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func activityQueryParams(rawSort, search string, liveOnly, unrestoredOnly bool, limit, page int) url.Values {
	params := url.Values{}
	params.Set("sort", rawSort)
	if search != "" {
		params.Set("q", search)
	}
	if liveOnly {
		params.Set("live", "1")
	}
	if unrestoredOnly {
		params.Set("unrestored", "1")
	}
	params.Set("limit", strconv.Itoa(limit))
	if page > 0 {
		params.Set("page", strconv.Itoa(page))
	}
	return params
}

func (s *Server) handleActivityGet(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	rawSort := strings.TrimSpace(r.URL.Query().Get("sort"))
	sortCol, ok := allowedActivitySorts[rawSort]
	if !ok {
		rawSort = "decided_at"
		sortCol = db.SortDecidedAt
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	liveOnly := r.URL.Query().Get("live") == "1"
	unrestoredOnly := r.URL.Query().Get("unrestored") == "1"
	limit := parseActivityLimit(r.URL.Query().Get("limit"))
	page := parseActivityPage(r.URL.Query().Get("page"))
	since := s.now().Add(-db.DefaultRetentionDays * 24 * time.Hour)

	baseQuery := db.DecisionQuery{
		Sort:           sortCol,
		Search:         search,
		Since:          since,
		LiveOnly:       liveOnly,
		UnrestoredOnly: unrestoredOnly,
	}

	repo := s.db.ForUser(user.ID)
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "tsv") {
		exportQuery := baseQuery
		exportQuery.Limit = 1000
		decisions, err := repo.ListDecisions(r.Context(), exportQuery)
		if err != nil {
			logWarn(s.logger, "web: export activity decisions failed", err)
			http.Error(w, "failed to load activity", http.StatusInternalServerError)
			return
		}
		s.writeActivityTSV(w, decisions)
		return
	}

	totalCount, err := repo.CountDecisions(r.Context(), baseQuery)
	if err != nil {
		logWarn(s.logger, "web: count activity decisions failed", err)
		http.Error(w, "failed to load activity", http.StatusInternalServerError)
		return
	}

	totalPages := 1
	if totalCount > 0 {
		totalPages = int((totalCount + int64(limit) - 1) / int64(limit))
	}
	if page > totalPages {
		page = totalPages
	}
	offset := (page - 1) * limit

	pagedQuery := baseQuery
	pagedQuery.Limit = limit
	pagedQuery.Offset = offset
	decisions, err := repo.ListDecisions(r.Context(), pagedQuery)
	if err != nil {
		logWarn(s.logger, "web: list activity decisions failed", err)
		http.Error(w, "failed to load activity", http.StatusInternalServerError)
		return
	}

	decisionIDs := make([]int64, 0, len(decisions))
	for _, dc := range decisions {
		decisionIDs = append(decisionIDs, dc.ID)
	}
	var deliveryStatusWarn string
	deliveriesByDec, delErr := repo.ListDeliveriesForDecisions(r.Context(), decisionIDs)
	if delErr != nil {
		logWarn(s.logger, "web: list activity deliveries failed", delErr)
		deliveryStatusWarn = "Integration delivery statuses could not be loaded right now; badges may be incomplete."
	}

	rows := make([]activityRowVM, 0, len(decisions))
	hasRestorableLive := false
	for _, dc := range decisions {
		restored := !dc.RestoredAt.IsZero()
		if !dc.DryRun && !restored {
			hasRestorableLive = true
		}
		var delVMs []activityDeliveryVM
		for _, dl := range deliveriesByDec[dc.ID] {
			delVMs = append(delVMs, buildActivityDeliveryVM(dl))
		}
		rows = append(rows, activityRowVM{
			ID:                dc.ID,
			DecidedLabel:      dc.DecidedAt.UTC().Format("2006-01-02 15:04"),
			Sender:            dc.Sender,
			Subject:           dc.Subject,
			DestinationFolder: dc.DestinationFolder,
			DryRun:            dc.DryRun,
			Restored:          restored,
			Deliveries:        delVMs,
		})
	}

	startRow, endRow := 0, 0
	if len(rows) > 0 {
		startRow = offset + 1
		endRow = offset + len(rows)
	}

	var prevURL, nextURL string
	if page > 1 {
		prevURL = "/activity?" + activityQueryParams(rawSort, search, liveOnly, unrestoredOnly, limit, page-1).Encode()
	}
	if page < totalPages {
		nextURL = "/activity?" + activityQueryParams(rawSort, search, liveOnly, unrestoredOnly, limit, page+1).Encode()
	}

	tsvParams := activityQueryParams(rawSort, search, liveOnly, unrestoredOnly, limit, 0)
	tsvParams.Set("format", "tsv")

	s.templates.render(w, http.StatusOK, "activity.html", activityVM{
		pageChrome: pageChrome{
			ShowTopbar:     true,
			SectionLabel:   "Activity Log",
			ActiveNav:      "activity",
			DisableHistory: true,
			User:           user,
			CSRFToken:      s.sessions.CSRFToken(sess),
			OKBanner:       s.verifiedBanner(r, sess, "ok"),
			WarnBanner:     s.verifiedBanner(r, sess, "warn"),
			ErrorBanner:    s.verifiedBanner(r, sess, "err"),
		},
		Query: activityQueryVM{
			Sort:           rawSort,
			Search:         search,
			LiveOnly:       liveOnly,
			UnrestoredOnly: unrestoredOnly,
			Limit:          limit,
		},
		TSVExportURL:          "/activity?" + tsvParams.Encode(),
		DeliveryStatusWarning: deliveryStatusWarn,
		Decisions:             rows,
		HasRestorableLive:     hasRestorableLive,
		TotalCount:            totalCount,
		StartRow:              startRow,
		EndRow:                endRow,
		Page:                  page,
		TotalPages:            totalPages,
		HasPrev:               page > 1,
		HasNext:               page < totalPages,
		PrevURL:               prevURL,
		NextURL:               nextURL,
	})
}

func (s *Server) writeActivityTSV(w http.ResponseWriter, decisions []db.Decision) {
	w.Header().Set("Content-Type", "text/tab-separated-values; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="activity.tsv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	_, _ = w.Write([]byte("Decided\tSender\tSubject\tDestination\tMode\tRestored\n"))
	for _, dc := range decisions {
		mode := "Live"
		if dc.DryRun {
			mode = "Practice"
		}
		restored := "No"
		if !dc.RestoredAt.IsZero() {
			restored = "Yes"
		}
		line := strings.Join([]string{
			sanitizeTSVCell(dc.DecidedAt.UTC().Format("2006-01-02 15:04:05Z")),
			sanitizeTSVCell(dc.Sender),
			sanitizeTSVCell(dc.Subject),
			sanitizeTSVCell(dc.DestinationFolder),
			mode,
			restored,
		}, "\t") + "\n"
		_, _ = w.Write([]byte(line))
	}
}

// sanitizeTSVCell strips tabs/newlines/control chars/BOM and neutralizes
// spreadsheet formula prefixes (=, +, -, @) even after leading whitespace,
// quotes, BOM, or control characters per REF-Spreadsheet-Injection-Defense.md.
func sanitizeTSVCell(val string) string {
	replaced := strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(val)
	if replaced == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(replaced))
	for _, r := range replaced {
		if unicode.IsControl(r) || r == '\uFEFF' {
			continue
		}
		b.WriteRune(r)
	}
	clean := b.String()
	if clean == "" {
		return ""
	}
	trimmed := strings.TrimLeftFunc(clean, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\uFEFF' || unicode.IsControl(r)
	})
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@':
			return "'" + clean
		}
	}
	return clean
}

func buildActivityDeliveryVM(dl db.IntegrationDelivery) activityDeliveryVM {
	vm := activityDeliveryVM{}
	switch dl.Status {
	case db.DeliveryDelivered:
		vm.BadgeClass = "badge--live"
		vm.StatusText = "Delivered"
		if safe := safeHTTPSURL(dl.ExternalURL); safe != "" {
			vm.ExternalURL = safe
			vm.ExternalLabel = "View"
		}
	case db.DeliveryFailed:
		vm.BadgeClass = "badge--danger"
		vm.StatusText = "Failed"
		vm.ErrorText = dl.LastError
	default:
		if dl.Attempts > 0 {
			vm.BadgeClass = "badge--dry"
			vm.StatusText = fmt.Sprintf("Retrying (%d/5)", dl.Attempts)
			vm.ErrorText = dl.LastError
		} else {
			vm.BadgeClass = "badge"
			vm.StatusText = "Pending"
		}
	}
	return vm
}

func safeHTTPSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return ""
	}
	if strings.ContainsAny(trimmed, "\r\n\t ") {
		return ""
	}
	return u.String()
}

func (s *Server) handleActivityRestore(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	if s.executor == nil {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", "Mail executor unavailable."), http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	var ids []int64
	for _, raw := range r.Form["decision_id"] {
		if id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "warn", "Select at least one live move to undo."), http.StatusSeeOther)
		return
	}

	report, err := s.executor.RestoreMoves(r.Context(), user, mailrun.RestoreRequest{DecisionIDs: ids})
	if err != nil {
		logWarn(s.logger, "web: restore moves failed", err)
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", "Undo failed: "+err.Error()), http.StatusSeeOther)
		return
	}

	msg := fmt.Sprintf("Restored %d · Conflicts %d · Missing %d · Skipped %d (sorting paused).",
		report.RestoredCount, report.ConflictCount, report.MissingCount, report.SkippedCount)
	http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "ok", msg), http.StatusSeeOther)
}

func (s *Server) handleActivityCorrect(w http.ResponseWriter, r *http.Request, user db.User, sess db.Session) {
	s.handleActivityCorrectWithSave(w, r, user, sess, s.db.ForUser(user.ID).SaveDraft)
}

func (s *Server) handleActivityCorrectWithSave(
	w http.ResponseWriter,
	r *http.Request,
	user db.User,
	sess db.Session,
	saveDraft func(ctx context.Context, expectedRevision int64, irJSON []byte, summary string) (int64, error),
) {
	sender := strings.TrimSpace(r.FormValue("sender"))
	folder := strings.TrimSpace(r.FormValue("folder"))
	if sender == "" || folder == "" {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", "Sender and target folder are required."), http.StatusSeeOther)
		return
	}

	dr, wf, err := s.ensureDraft(r.Context(), user)
	if err != nil {
		logWarn(s.logger, "web: load draft for activity correction failed", err)
		http.Error(w, "load draft failed", http.StatusInternalServerError)
		return
	}

	// Build deterministic rule -> placement action and attach to draft tree.
	var b [4]byte
	_, _ = rand.Read(b[:])
	suffix := hex.EncodeToString(b[:])
	ruleID := ir.NodeID("n_fix_" + suffix)
	actID := ir.NodeID("n_fixact_" + suffix)

	var placement ir.Placement
	var targetFolder string
	switch strings.ToLower(folder) {
	case "inbox":
		placement = ir.PlacementKeepInbox
	case "archive":
		placement = ir.PlacementArchive
	case "deleted items", "deleteditems":
		placement = ir.PlacementDelete
	default:
		placement = ir.PlacementMoveFolder
		targetFolder = folder
	}

	ruleNode := &ir.Node{
		ID:    ruleID,
		Type:  ir.TypeRule,
		Title: "Learned fix: " + sender,
		Rule:  &ir.Rule{Field: ir.FieldFrom, Value: sender},
	}

	var nextWF *ir.Workflow
	if wf.RootID != "" {
		nextWF, err = ir.InsertBefore(wf, wf.RootID, ruleNode)
	} else {
		nextWF, err = ir.AddChild(wf, "", "", ruleNode)
	}
	if err != nil {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", err.Error()), http.StatusSeeOther)
		return
	}

	actNode := &ir.Node{
		ID:    actID,
		Type:  ir.TypeAction,
		Title: "File to " + folder,
		Action: &ir.Action{
			Placement:   placement,
			Folder:      targetFolder,
			TrackThread: true,
		},
	}
	nextWF, err = ir.AddChild(nextWF, ruleID, ir.BranchYes, actNode)
	if err != nil {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", err.Error()), http.StatusSeeOther)
		return
	}
	if vErr := ir.Validate(nextWF); vErr != nil {
		http.Redirect(w, r, s.signedRedirectURL(sess, "/activity", nil, "err", vErr.Error()), http.StatusSeeOther)
		return
	}

	irBytes, err := ir.Marshal(nextWF)
	if err != nil {
		logWarn(s.logger, "web: marshal draft for activity correction failed", err)
		http.Error(w, "marshal draft failed", http.StatusInternalServerError)
		return
	}
	if _, err := saveDraft(r.Context(), dr.Revision, irBytes, "Move & teach: "+sender); err != nil {
		if errors.Is(err, db.ErrRevisionConflict) {
			http.Error(w, "draft changed concurrently; retry", http.StatusConflict)
			return
		}
		logWarn(s.logger, "web: save draft for activity correction failed", err)
		http.Error(w, "could not save draft", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, s.signedRedirectURL(sess, "/", url.Values{"edit": {string(ruleID)}}, "toast", "Added rule to draft (publish to activate)"), http.StatusSeeOther)
}
