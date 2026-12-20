package graph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

const (
	galUsersSelect   = "id,displayName,mail,userPrincipalName,department,jobTitle,country"
	galGroupsSelect  = "id,displayName,mail"
	galMembersSelect = "mail,userPrincipalName"
)

// ListGALUsers paginates enabled Entra directory users for the local GAL cache.
func (c *Client) ListGALUsers(ctx context.Context) ([]GALDirectoryUser, error) {
	nextURL := c.endpointURL("/v1.0/users?$filter=accountEnabled%20eq%20true&$select=" + galUsersSelect + "&$top=100")
	var out []GALDirectoryUser

	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value []struct {
				ID                string `json:"id"`
				DisplayName       string `json:"displayName"`
				Mail              string `json:"mail"`
				UserPrincipalName string `json:"userPrincipalName"`
				Department        string `json:"department"`
				JobTitle          string `json:"jobTitle"`
				Country           string `json:"country"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, "", http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Value {
			id := strings.TrimSpace(item.ID)
			email := strings.ToLower(strings.TrimSpace(item.Mail))
			if email == "" {
				email = strings.ToLower(strings.TrimSpace(item.UserPrincipalName))
			}
			if id == "" || email == "" {
				continue
			}
			out = append(out, GALDirectoryUser{
				ID:          id,
				DisplayName: strings.TrimSpace(item.DisplayName),
				Email:       email,
				Department:  strings.TrimSpace(item.Department),
				JobTitle:    strings.TrimSpace(item.JobTitle),
				Country:     strings.TrimSpace(item.Country),
			})
		}
		if strings.TrimSpace(resp.NextLink) == "" {
			return out, nil
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, err
		}
		nextURL = resp.NextLink
	}
	return nil, fmt.Errorf("graph: ListGALUsers exceeded %d pagination pages", maxPaginationPages)
}

// ListGALGroupsWithMembers paginates mail- or security-enabled groups and their
// direct member email addresses for the local GAL cache.
func (c *Client) ListGALGroupsWithMembers(ctx context.Context) ([]GALDirectoryGroup, map[string][]string, error) {
	nextURL := c.endpointURL("/v1.0/groups?$filter=mailEnabled%20eq%20true%20or%20securityEnabled%20eq%20true&$select=" + galGroupsSelect + "&$top=100")
	var groups []GALDirectoryGroup

	completed := false
	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value []struct {
				ID          string `json:"id"`
				DisplayName string `json:"displayName"`
				Mail        string `json:"mail"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, "", http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, nil, err
		}
		for _, g := range resp.Value {
			id := strings.TrimSpace(g.ID)
			if id == "" {
				continue
			}
			groups = append(groups, GALDirectoryGroup{
				ID:          id,
				DisplayName: strings.TrimSpace(g.DisplayName),
				Mail:        strings.ToLower(strings.TrimSpace(g.Mail)),
			})
		}
		if strings.TrimSpace(resp.NextLink) == "" {
			completed = true
			break
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, nil, err
		}
		nextURL = resp.NextLink
	}
	if !completed {
		return nil, nil, fmt.Errorf("graph: ListGALGroupsWithMembers exceeded %d pagination pages", maxPaginationPages)
	}

	keptGroups := make([]GALDirectoryGroup, 0, len(groups))
	members := make(map[string][]string, len(groups))
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		mems, err := c.listGroupMemberEmails(ctx, g.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if errors.Is(err, ErrUntrustedGraphURL) || errors.Is(err, ErrUnexpectedRedirect) || errors.Is(err, ErrForbiddenEntraRole) {
				return nil, nil, err
			}
			slog.Warn("graph: skipping GAL group after member list failure",
				"group_id", sanitizeIdentifier(g.ID),
				"error", err.Error(),
			)
			continue
		}
		keptGroups = append(keptGroups, g)
		members[g.ID] = mems
	}
	return keptGroups, members, nil
}

func (c *Client) listGroupMemberEmails(ctx context.Context, groupID string) ([]string, error) {
	escapedGroup, err := requirePathSegment("groupID", groupID)
	if err != nil {
		return nil, err
	}
	nextURL := c.endpointURL("/v1.0/groups/" + escapedGroup + "/members?$select=" + galMembersSelect + "&$top=100")
	seen := make(map[string]bool)
	var emails []string

	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value []struct {
				Mail              string `json:"mail"`
				UserPrincipalName string `json:"userPrincipalName"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, "", http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, err
		}
		for _, m := range resp.Value {
			em := strings.ToLower(strings.TrimSpace(m.Mail))
			if em == "" {
				em = strings.ToLower(strings.TrimSpace(m.UserPrincipalName))
			}
			if em == "" || seen[em] {
				continue
			}
			seen[em] = true
			emails = append(emails, em)
		}
		if strings.TrimSpace(resp.NextLink) == "" {
			return emails, nil
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, err
		}
		nextURL = resp.NextLink
	}
	return nil, fmt.Errorf("graph: group %s members exceeded %d pagination pages", sanitizeIdentifier(groupID), maxPaginationPages)
}
