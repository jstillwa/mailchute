package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// --------------------------------------------------------------- GAL cache

const maxGALSearchLimit = 25

// GALUser is a cached Global Address List user row.
type GALUser struct {
	EntraOID    string
	Email       string
	DisplayName string
	Department  string
	JobTitle    string
	Country     string
	UpdatedAt   string
}

// GALGroup is a cached Global Address List group row.
type GALGroup struct {
	EntraID     string
	DisplayName string
	Mail        string
	MemberCount int
	UpdatedAt   string
}

// GALDepartment summarizes a department and its cached member count.
type GALDepartment struct {
	Name        string
	MemberCount int
}

// GALSearchResult holds matching people, departments, and groups.
type GALSearchResult struct {
	Users       []GALUser
	Departments []GALDepartment
	Groups      []GALGroup
}

// GALSummary holds the compact directory snapshot for Rule Assistant prompts and pickers.
type GALSummary struct {
	Users       []GALUser
	Departments []GALDepartment
	Groups      []GALGroup
}

// ReplaceGALSnapshot atomically replaces the cached GAL directory snapshot.
func (d *DB) ReplaceGALSnapshot(ctx context.Context, users []GALUser, groups []GALGroup, members map[string][]string) error {
	nowStr := d.now().UTC().Format(time.RFC3339)
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gal_group_members`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gal_groups`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gal_users`); err != nil {
			return err
		}

		seenEmails := make(map[string]bool, len(users))
		for _, u := range users {
			oid := strings.TrimSpace(u.EntraOID)
			email := strings.ToLower(strings.TrimSpace(u.Email))
			if oid == "" || email == "" || seenEmails[email] {
				continue
			}
			seenEmails[email] = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO gal_users (entra_oid, email, display_name, department, job_title, country, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				oid, email, strings.TrimSpace(u.DisplayName), strings.TrimSpace(u.Department), strings.TrimSpace(u.JobTitle), strings.TrimSpace(u.Country), nowStr); err != nil {
				return err
			}
		}

		for _, g := range groups {
			gid := strings.TrimSpace(g.EntraID)
			if gid == "" {
				continue
			}
			rawMembers := members[gid]
			uniqueMembers := make([]string, 0, len(rawMembers))
			seenMem := make(map[string]bool, len(rawMembers))
			for _, m := range rawMembers {
				em := strings.ToLower(strings.TrimSpace(m))
				if em == "" || seenMem[em] {
					continue
				}
				seenMem[em] = true
				uniqueMembers = append(uniqueMembers, em)
			}
			count := g.MemberCount
			if count == 0 || len(uniqueMembers) > 0 {
				count = len(uniqueMembers)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO gal_groups (entra_id, display_name, mail, member_count, updated_at)
				VALUES (?, ?, ?, ?, ?)`,
				gid, strings.TrimSpace(g.DisplayName), strings.ToLower(strings.TrimSpace(g.Mail)), count, nowStr); err != nil {
				return err
			}
			for _, em := range uniqueMembers {
				if _, err := tx.ExecContext(ctx, `INSERT INTO gal_group_members (group_id, user_email) VALUES (?, ?)`, gid, em); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return wrap("replace gal snapshot", err)
}

// SearchGAL runs an escaped LIKE search across users, departments, and groups, capped at 25.
func (d *DB) SearchGAL(ctx context.Context, query string, limit int) (GALSearchResult, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > maxGALSearchLimit {
		limit = maxGALSearchLimit
	}
	pattern := "%" + escapeLike(strings.TrimSpace(query)) + "%"
	var res GALSearchResult

	uRows, err := d.sql.QueryContext(ctx, `SELECT entra_oid, email, display_name, department, job_title, country, updated_at
		FROM gal_users
		WHERE display_name LIKE ? ESCAPE '\' OR email LIKE ? ESCAPE '\' OR department LIKE ? ESCAPE '\' OR job_title LIKE ? ESCAPE '\' OR country LIKE ? ESCAPE '\'
		ORDER BY display_name, email LIMIT ?`,
		pattern, pattern, pattern, pattern, pattern, limit)
	if err != nil {
		return res, fmt.Errorf("db: search gal users: %w", err)
	}
	defer uRows.Close()
	for uRows.Next() {
		var u GALUser
		if err := uRows.Scan(&u.EntraOID, &u.Email, &u.DisplayName, &u.Department, &u.JobTitle, &u.Country, &u.UpdatedAt); err != nil {
			return res, fmt.Errorf("db: scan gal user: %w", err)
		}
		res.Users = append(res.Users, u)
	}
	if err := uRows.Err(); err != nil {
		return res, err
	}

	dRows, err := d.sql.QueryContext(ctx, `SELECT department, COUNT(*) FROM gal_users
		WHERE department <> '' AND department LIKE ? ESCAPE '\'
		GROUP BY department ORDER BY department LIMIT ?`,
		pattern, limit)
	if err != nil {
		return res, fmt.Errorf("db: search gal departments: %w", err)
	}
	defer dRows.Close()
	for dRows.Next() {
		var dept GALDepartment
		if err := dRows.Scan(&dept.Name, &dept.MemberCount); err != nil {
			return res, fmt.Errorf("db: scan gal department: %w", err)
		}
		res.Departments = append(res.Departments, dept)
	}
	if err := dRows.Err(); err != nil {
		return res, err
	}

	gRows, err := d.sql.QueryContext(ctx, `SELECT entra_id, display_name, mail, member_count, updated_at
		FROM gal_groups
		WHERE display_name LIKE ? ESCAPE '\' OR mail LIKE ? ESCAPE '\'
		ORDER BY display_name LIMIT ?`,
		pattern, pattern, limit)
	if err != nil {
		return res, fmt.Errorf("db: search gal groups: %w", err)
	}
	defer gRows.Close()
	for gRows.Next() {
		var g GALGroup
		if err := gRows.Scan(&g.EntraID, &g.DisplayName, &g.Mail, &g.MemberCount, &g.UpdatedAt); err != nil {
			return res, fmt.Errorf("db: scan gal group: %w", err)
		}
		res.Groups = append(res.Groups, g)
	}
	if err := gRows.Err(); err != nil {
		return res, err
	}
	return res, nil
}

// IsGALMember resolves 'dept:<name>' and 'group:<entra_id>' references
// against the cached GAL snapshot. Unknown prefixes or empty inputs fail closed.
func (d *DB) IsGALMember(ctx context.Context, ref, senderEmail string) (bool, error) {
	email := strings.ToLower(strings.TrimSpace(senderEmail))
	trimmedRef := strings.TrimSpace(ref)
	if email == "" || trimmedRef == "" {
		return false, nil
	}

	lowRef := strings.ToLower(trimmedRef)
	switch {
	case strings.HasPrefix(lowRef, "dept:"):
		dept := strings.TrimSpace(trimmedRef[len("dept:"):])
		if dept == "" {
			return false, nil
		}
		var count int
		if err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM gal_users WHERE LOWER(email) = ? AND LOWER(department) = LOWER(?)`,
			email, dept).Scan(&count); err != nil {
			return false, fmt.Errorf("db: check gal dept member: %w", err)
		}
		return count > 0, nil

	case strings.HasPrefix(lowRef, "group:"):
		gid := strings.TrimSpace(trimmedRef[len("group:"):])
		if gid == "" {
			return false, nil
		}
		var count int
		if err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM gal_group_members WHERE LOWER(group_id) = LOWER(?) AND LOWER(user_email) = ?`,
			gid, email).Scan(&count); err != nil {
			return false, fmt.Errorf("db: check gal group member: %w", err)
		}
		return count > 0, nil

	default:
		return false, nil
	}
}

// ListGALSummary returns the cached directory roster for Assistant prompts and pickers.
func (d *DB) ListGALSummary(ctx context.Context) (GALSummary, error) {
	var out GALSummary

	uRows, err := d.sql.QueryContext(ctx, `SELECT entra_oid, email, display_name, department, job_title, country, updated_at
		FROM gal_users ORDER BY display_name, email`)
	if err != nil {
		return out, fmt.Errorf("db: list gal users: %w", err)
	}
	defer uRows.Close()
	for uRows.Next() {
		var u GALUser
		if err := uRows.Scan(&u.EntraOID, &u.Email, &u.DisplayName, &u.Department, &u.JobTitle, &u.Country, &u.UpdatedAt); err != nil {
			return out, fmt.Errorf("db: scan gal user: %w", err)
		}
		out.Users = append(out.Users, u)
	}
	if err := uRows.Err(); err != nil {
		return out, err
	}

	dRows, err := d.sql.QueryContext(ctx, `SELECT department, COUNT(*) FROM gal_users
		WHERE department <> '' GROUP BY department ORDER BY department`)
	if err != nil {
		return out, fmt.Errorf("db: list gal departments: %w", err)
	}
	defer dRows.Close()
	for dRows.Next() {
		var dept GALDepartment
		if err := dRows.Scan(&dept.Name, &dept.MemberCount); err != nil {
			return out, fmt.Errorf("db: scan gal department: %w", err)
		}
		out.Departments = append(out.Departments, dept)
	}
	if err := dRows.Err(); err != nil {
		return out, err
	}

	gRows, err := d.sql.QueryContext(ctx, `SELECT entra_id, display_name, mail, member_count, updated_at
		FROM gal_groups ORDER BY display_name`)
	if err != nil {
		return out, fmt.Errorf("db: list gal groups: %w", err)
	}
	defer gRows.Close()
	for gRows.Next() {
		var g GALGroup
		if err := gRows.Scan(&g.EntraID, &g.DisplayName, &g.Mail, &g.MemberCount, &g.UpdatedAt); err != nil {
			return out, fmt.Errorf("db: scan gal group: %w", err)
		}
		out.Groups = append(out.Groups, g)
	}
	if err := gRows.Err(); err != nil {
		return out, err
	}
	return out, nil
}
