package web

import (
	"fmt"
	"net/http"
	"strings"
)

const maxGALSearchResults = 12

type galResultsVM struct {
	NodeID      string
	Query       string
	Items       []galResultItemVM
	HasAnyItems bool
}

type galResultItemVM struct {
	Kind      string // "person", "dept", "group"
	Email     string
	Ref       string
	Label     string
	Detail    string
	NodeID    string
	IsPerson  bool
	IsGroupOr bool
}

func (s *Server) handleGALSearchAuthed(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.sessions.Authenticate(r.Context(), r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !u.InRBACGroup {
		_ = s.sessions.DestroyAllSessions(r.Context(), u.ID)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	nodeID := strings.TrimSpace(r.URL.Query().Get("node"))
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))

	res, err := s.db.SearchGAL(r.Context(), q, maxGALSearchResults)
	if err != nil {
		http.Error(w, "gal search failed", http.StatusInternalServerError)
		return
	}

	items := make([]galResultItemVM, 0, maxGALSearchResults)
	if mode != "group" {
		for _, p := range res.Users {
			if len(items) >= maxGALSearchResults {
				break
			}
			detail := p.Email
			if p.Department != "" {
				detail = p.Email + " · " + p.Department
			}
			items = append(items, galResultItemVM{
				Kind:     "person",
				Email:    p.Email,
				Label:    p.DisplayName,
				Detail:   detail,
				NodeID:   nodeID,
				IsPerson: true,
			})
		}
	}
	if mode != "from" {
		for _, d := range res.Departments {
			if len(items) >= maxGALSearchResults {
				break
			}
			items = append(items, galResultItemVM{
				Kind:      "dept",
				Ref:       "dept:" + d.Name,
				Label:     d.Name,
				Detail:    fmt.Sprintf("Department · %d people", d.MemberCount),
				NodeID:    nodeID,
				IsGroupOr: true,
			})
		}
		for _, g := range res.Groups {
			if len(items) >= maxGALSearchResults {
				break
			}
			items = append(items, galResultItemVM{
				Kind:      "group",
				Ref:       "group:" + g.EntraID,
				Label:     g.DisplayName,
				Detail:    fmt.Sprintf("Group · %d members", g.MemberCount),
				NodeID:    nodeID,
				IsGroupOr: true,
			})
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	s.templates.renderBlock(w, http.StatusOK, "board.html", "gal_results", galResultsVM{
		NodeID:      nodeID,
		Query:       q,
		Items:       items,
		HasAnyItems: len(items) > 0,
	})
}
