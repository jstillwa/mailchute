package graph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jstillwa/mailchute/internal/ir"
)

const (
	folderSelectFields = "id,displayName,parentFolderId,childFolderCount,totalItemCount,unreadItemCount"
)

type Folder struct {
	ID                  string `json:"id"`
	ParentFolderID      string `json:"parentFolderId"`
	DisplayName         string `json:"displayName"`
	Path                string `json:"path"`
	ChildFolderCount    int    `json:"childFolderCount"`
	TotalItemCount      int    `json:"totalItemCount"`
	UnreadItemCount     int    `json:"unreadItemCount"`
	IsDeletedItemsRoot  bool   `json:"isDeletedItemsRoot"`
	IsUnderDeletedItems bool   `json:"isUnderDeletedItems"`
}

type rawMailFolder struct {
	ID               string `json:"id"`
	ParentFolderID   string `json:"parentFolderId"`
	DisplayName      string `json:"displayName"`
	ChildFolderCount int    `json:"childFolderCount"`
	TotalItemCount   int    `json:"totalItemCount"`
	UnreadItemCount  int    `json:"unreadItemCount"`
}

func (c *Client) WalkFolders(ctx context.Context, mailboxID string) ([]Folder, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return nil, err
	}

	deletedItemsID, err := c.resolveWellKnownFolderID(ctx, mailboxID, escapedMailbox, "deleteditems")
	if err != nil {
		return nil, err
	}

	rootURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders?$top=100&$select=" + folderSelectFields)
	visited := make(map[string]bool)
	var folders []Folder

	if err := c.walkFolderLevel(ctx, mailboxID, escapedMailbox, rootURL, "", false, deletedItemsID, 0, visited, &folders); err != nil {
		return nil, err
	}

	propagateParentChainMetadata(folders, deletedItemsID)
	return folders, nil
}

func (c *Client) resolveWellKnownFolderID(ctx context.Context, mailboxID, escapedMailbox, wellKnownName string) (string, error) {
	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders/" + wellKnownName + "?$select=id,displayName,parentFolderId")
	var raw rawMailFolder
	if err := c.doJSON(ctx, mailboxID, http.MethodGet, reqURL, nil, &raw); err != nil {
		return "", fmt.Errorf("graph: resolve well-known folder %q: %w", wellKnownName, err)
	}
	id := strings.TrimSpace(raw.ID)
	if id == "" {
		return "", fmt.Errorf("graph: well-known folder %q response missing folder id", wellKnownName)
	}
	return id, nil
}

func (c *Client) listFolderLevel(ctx context.Context, mailboxID, startURL string) ([]rawMailFolder, error) {
	nextURL := startURL
	var out []rawMailFolder

	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value    []rawMailFolder `json:"value"`
			NextLink string          `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, mailboxID, http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Value...)
		if strings.TrimSpace(resp.NextLink) == "" {
			return out, nil
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, err
		}
		nextURL = resp.NextLink
	}

	return nil, fmt.Errorf("graph: folder listing exceeded %d pagination pages", maxPaginationPages)
}

func (c *Client) walkFolderLevel(
	ctx context.Context,
	mailboxID string,
	escapedMailbox string,
	levelURL string,
	parentPath string,
	parentUnderDeleted bool,
	deletedItemsID string,
	depth int,
	visited map[string]bool,
	out *[]Folder,
) error {
	if depth > ir.MaxFolderDepth {
		return fmt.Errorf("graph: folder hierarchy exceeded max depth %d", ir.MaxFolderDepth)
	}

	items, err := c.listFolderLevel(ctx, mailboxID, levelURL)
	if err != nil {
		return err
	}

	for _, raw := range items {
		id := strings.TrimSpace(raw.ID)
		if id == "" || visited[id] {
			continue
		}
		visited[id] = true

		isDeletedRoot := (deletedItemsID != "" && id == deletedItemsID) ||
			(depth == 0 && strings.EqualFold(strings.TrimSpace(raw.DisplayName), "Deleted Items"))
		underDeleted := parentUnderDeleted || isDeletedRoot

		fullPath := raw.DisplayName
		if parentPath != "" {
			fullPath = parentPath + "/" + raw.DisplayName
		}

		folder := Folder{
			ID:                  id,
			ParentFolderID:      strings.TrimSpace(raw.ParentFolderID),
			DisplayName:         raw.DisplayName,
			Path:                fullPath,
			ChildFolderCount:    raw.ChildFolderCount,
			TotalItemCount:      raw.TotalItemCount,
			UnreadItemCount:     raw.UnreadItemCount,
			IsDeletedItemsRoot:  isDeletedRoot,
			IsUnderDeletedItems: underDeleted,
		}
		*out = append(*out, folder)

		if raw.ChildFolderCount > 0 {
			escapedFolderID, err := requirePathSegment("folderID", id)
			if err != nil {
				return err
			}
			childURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders/" + escapedFolderID + "/childFolders?$top=100&$select=" + folderSelectFields)
			if err := c.walkFolderLevel(ctx, mailboxID, escapedMailbox, childURL, fullPath, underDeleted, deletedItemsID, depth+1, visited, out); err != nil {
				return err
			}
		}
	}

	return nil
}

func propagateParentChainMetadata(folders []Folder, deletedItemsID string) {
	byID := make(map[string]int, len(folders))
	for i := range folders {
		byID[folders[i].ID] = i
		if deletedItemsID != "" && folders[i].ID == deletedItemsID {
			folders[i].IsDeletedItemsRoot = true
			folders[i].IsUnderDeletedItems = true
		}
	}

	for i := range folders {
		if folders[i].IsUnderDeletedItems && strings.Contains(folders[i].Path, "/") {
			continue
		}

		var chain []int
		seen := make(map[string]bool, 8)
		currIdx := i
		underDeleted := folders[i].IsUnderDeletedItems

		for step := 0; step <= ir.MaxFolderDepth; step++ {
			curr := folders[currIdx]
			if seen[curr.ID] {
				break
			}
			seen[curr.ID] = true
			chain = append(chain, currIdx)
			if curr.IsUnderDeletedItems || curr.IsDeletedItemsRoot {
				underDeleted = true
			}
			parentIdx, ok := byID[curr.ParentFolderID]
			if !ok {
				break
			}
			currIdx = parentIdx
		}

		if underDeleted {
			for _, idx := range chain {
				folders[idx].IsUnderDeletedItems = true
			}
		}

		if len(chain) > 1 && !strings.Contains(folders[i].Path, "/") {
			var parts []string
			for k := len(chain) - 1; k >= 0; k-- {
				parts = append(parts, folders[chain[k]].DisplayName)
			}
			folders[i].Path = strings.Join(parts, "/")
		}
	}
}

func (c *Client) CreateFolder(ctx context.Context, mailboxID, folderPath string) (Folder, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return Folder{}, err
	}

	segments, err := ir.SplitFolderPath(folderPath)
	if err != nil {
		return Folder{}, fmt.Errorf("graph: invalid folderPath: %w", err)
	}
	if strings.EqualFold(segments[0], "Deleted Items") || strings.EqualFold(segments[0], "deleteditems") {
		return Folder{}, ErrDeletedItemsDestination
	}

	deletedItemsID, err := c.resolveWellKnownFolderID(ctx, mailboxID, escapedMailbox, "deleteditems")
	if err != nil {
		return Folder{}, err
	}

	parentID := ""
	currentPath := ""
	var current Folder

	for depth, seg := range segments {
		if depth >= ir.MaxFolderDepth {
			return Folder{}, fmt.Errorf("graph: folder path exceeded max depth %d", ir.MaxFolderDepth)
		}

		resolved, err := c.findOrCreateChildFolder(ctx, mailboxID, escapedMailbox, parentID, seg, depth, deletedItemsID)
		if err != nil {
			return Folder{}, err
		}
		if resolved.IsUnderDeletedItems || resolved.IsDeletedItemsRoot {
			return Folder{}, ErrDeletedItemsDestination
		}

		if currentPath == "" {
			currentPath = resolved.DisplayName
		} else {
			currentPath = currentPath + "/" + resolved.DisplayName
		}
		resolved.Path = currentPath
		parentID = resolved.ID
		current = resolved
	}

	return current, nil
}

func (c *Client) findOrCreateChildFolder(
	ctx context.Context,
	mailboxID string,
	escapedMailbox string,
	parentID string,
	segment string,
	depth int,
	deletedItemsID string,
) (Folder, error) {
	listURL, createURL, err := c.folderLevelEndpoints(escapedMailbox, parentID)
	if err != nil {
		return Folder{}, err
	}

	existing, err := c.listFolderLevel(ctx, mailboxID, listURL)
	if err != nil {
		return Folder{}, err
	}
	if matched, ok := matchFolderByName(existing, segment, depth, deletedItemsID); ok {
		return matched, nil
	}

	if depth == 0 && strings.EqualFold(segment, "Inbox") {
		var raw rawMailFolder
		inboxURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders/inbox?$select=" + folderSelectFields)
		if err := c.doJSON(ctx, mailboxID, http.MethodGet, inboxURL, nil, &raw); err != nil {
			return Folder{}, fmt.Errorf("graph: resolve well-known Inbox folder: %w", err)
		}
		if strings.TrimSpace(raw.ID) == "" {
			return Folder{}, errors.New("graph: well-known Inbox response missing folder id")
		}
		return rawToFolder(raw, depth, deletedItemsID), nil
	}

	payload := struct {
		DisplayName string `json:"displayName"`
	}{
		DisplayName: segment,
	}

	var created rawMailFolder
	if err := c.doJSON(ctx, mailboxID, http.MethodPost, createURL, payload, &created); err != nil {
		var ge *GraphError
		if errors.As(err, &ge) && (ge.Status == http.StatusConflict || strings.EqualFold(ge.Code, "ErrorFolderExists")) {
			refreshed, listErr := c.listFolderLevel(ctx, mailboxID, listURL)
			if listErr != nil {
				return Folder{}, listErr
			}
			if matched, ok := matchFolderByName(refreshed, segment, depth, deletedItemsID); ok {
				return matched, nil
			}
		}
		return Folder{}, err
	}
	if strings.TrimSpace(created.ID) == "" {
		return Folder{}, errors.New("graph: CreateFolder response missing folder id")
	}
	return rawToFolder(created, depth, deletedItemsID), nil
}

func (c *Client) folderLevelEndpoints(escapedMailbox, parentID string) (listURL, createURL string, err error) {
	if parentID == "" {
		base := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders")
		return base + "?$top=100&$select=" + folderSelectFields, base, nil
	}
	escapedParent, err := requirePathSegment("parentFolderID", parentID)
	if err != nil {
		return "", "", err
	}
	base := c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders/" + escapedParent + "/childFolders")
	return base + "?$top=100&$select=" + folderSelectFields, base, nil
}

func matchFolderByName(items []rawMailFolder, name string, depth int, deletedItemsID string) (Folder, bool) {
	for _, raw := range items {
		if strings.EqualFold(strings.TrimSpace(raw.DisplayName), name) && strings.TrimSpace(raw.ID) != "" {
			return rawToFolder(raw, depth, deletedItemsID), true
		}
	}
	return Folder{}, false
}

func rawToFolder(raw rawMailFolder, depth int, deletedItemsID string) Folder {
	id := strings.TrimSpace(raw.ID)
	isDeleted := (deletedItemsID != "" && id == deletedItemsID) ||
		(depth == 0 && strings.EqualFold(strings.TrimSpace(raw.DisplayName), "Deleted Items"))
	return Folder{
		ID:                  id,
		ParentFolderID:      strings.TrimSpace(raw.ParentFolderID),
		DisplayName:         raw.DisplayName,
		ChildFolderCount:    raw.ChildFolderCount,
		TotalItemCount:      raw.TotalItemCount,
		UnreadItemCount:     raw.UnreadItemCount,
		IsDeletedItemsRoot:  isDeleted,
		IsUnderDeletedItems: isDeleted,
	}
}
