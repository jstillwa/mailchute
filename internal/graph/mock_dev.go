//go:build devmode

package graph

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jstillwa/mailchute/internal/ir"
)

type mockMessage struct {
	summary     MessageSummary
	contentType string
	body        string
	uniqueBody  string
	updatedSeq  uint64
}

type mockMailbox struct {
	folders       map[string]Folder
	folderOrder   []string
	wellKnown     map[string]string
	messages      map[string]*mockMessage
	messageOrder  []string
	seq           uint64
	deltaTokens   map[string]uint64
	removedAtSeq  map[string]uint64
	nextFolderSeq int
	nextMoveSeq   int
}

// MockMailClient is a thread-safe in-memory MailClient compiled exclusively under -tags devmode.
type MockMailClient struct {
	mu                    sync.RWMutex
	rbacGroupID           string
	rotateIDOnArchiveMove bool
	usersByID             map[string]UserProfile
	userKeyToID           map[string]string
	groupMembers          map[string]map[string]bool
	mailboxes             map[string]*mockMailbox
	subscriptions         map[string]Subscription
	nextSubSeq            int
	galUsers              []GALDirectoryUser
	galGroups             []GALDirectoryGroup
	galMembers            map[string][]string
}

var _ MailClient = (*MockMailClient)(nil)

func NewMockMailClient(rbacGroupID string) *MockMailClient {
	m := &MockMailClient{
		rbacGroupID:           strings.TrimSpace(rbacGroupID),
		rotateIDOnArchiveMove: true,
		usersByID:             make(map[string]UserProfile),
		userKeyToID:           make(map[string]string),
		groupMembers:          make(map[string]map[string]bool),
		mailboxes:             make(map[string]*mockMailbox),
		subscriptions:         make(map[string]Subscription),
		galMembers:            make(map[string][]string),
	}
	m.seedDefaultGAL()
	return m
}

func (m *MockMailClient) SetRotateIDOnArchiveMove(enabled bool) {
	m.mu.Lock()
	m.rotateIDOnArchiveMove = enabled
	m.mu.Unlock()
}

func (m *MockMailClient) SeedUser(profile UserProfile, inRBACGroup bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id := strings.TrimSpace(profile.ID)
	if id == "" {
		return
	}
	profile.ID = id
	m.usersByID[id] = profile
	m.userKeyToID[strings.ToLower(id)] = id
	if upn := strings.ToLower(strings.TrimSpace(profile.UserPrincipalName)); upn != "" {
		m.userKeyToID[upn] = id
	}
	if mail := strings.ToLower(strings.TrimSpace(profile.Mail)); mail != "" {
		m.userKeyToID[mail] = id
	}
	m.ensureMailboxLocked(id)

	if m.rbacGroupID != "" {
		gKey := strings.ToLower(m.rbacGroupID)
		if m.groupMembers[gKey] == nil {
			m.groupMembers[gKey] = make(map[string]bool)
		}
		if inRBACGroup {
			m.groupMembers[gKey][strings.ToLower(id)] = true
		} else {
			delete(m.groupMembers[gKey], strings.ToLower(id))
		}
	}
}

func (m *MockMailClient) SetGroupMember(groupID, userOID string, isMember bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	gKey := strings.ToLower(strings.TrimSpace(groupID))
	uKey := strings.ToLower(strings.TrimSpace(userOID))
	if gKey == "" || uKey == "" {
		return
	}
	if m.groupMembers[gKey] == nil {
		m.groupMembers[gKey] = make(map[string]bool)
	}
	if isMember {
		m.groupMembers[gKey][uKey] = true
	} else {
		delete(m.groupMembers[gKey], uKey)
	}
}

func (m *MockMailClient) SeedFolder(mailboxID string, f Folder) Folder {
	m.mu.Lock()
	defer m.mu.Unlock()

	uid := m.resolveUserIDLocked(mailboxID)
	if uid == "" {
		uid = strings.TrimSpace(mailboxID)
	}
	mb := m.ensureMailboxLocked(uid)
	if strings.TrimSpace(f.ID) == "" {
		mb.nextFolderSeq++
		f.ID = fmt.Sprintf("fld-%d", mb.nextFolderSeq)
	}
	if _, exists := mb.folders[f.ID]; !exists {
		mb.folderOrder = append(mb.folderOrder, f.ID)
	}
	if f.ParentFolderID != "" {
		if parent, ok := mb.folders[f.ParentFolderID]; ok {
			parent.ChildFolderCount++
			mb.folders[parent.ID] = parent
			if f.Path == "" {
				f.Path = parent.Path + "/" + f.DisplayName
			}
			if parent.IsUnderDeletedItems || parent.IsDeletedItemsRoot {
				f.IsUnderDeletedItems = true
			}
		}
	}
	if f.Path == "" {
		f.Path = f.DisplayName
	}
	mb.folders[f.ID] = f
	m.recomputeFolderMetadataLocked(mb)
	return mb.folders[f.ID]
}

func (m *MockMailClient) SeedMessage(mailboxID string, msg MessageSummary, contentType, body string) MessageSummary {
	return m.SeedMessageWithUniqueBody(mailboxID, msg, contentType, body, "")
}

func (m *MockMailClient) SeedMessageWithUniqueBody(mailboxID string, msg MessageSummary, contentType, body, uniqueBody string) MessageSummary {
	m.mu.Lock()
	defer m.mu.Unlock()

	uid := m.resolveUserIDLocked(mailboxID)
	if uid == "" {
		uid = strings.TrimSpace(mailboxID)
	}
	mb := m.ensureMailboxLocked(uid)

	cloned := cloneMessageSummary(msg)
	if strings.TrimSpace(cloned.ID) == "" {
		mb.nextMoveSeq++
		cloned.ID = fmt.Sprintf("msg-%d", mb.nextMoveSeq)
	}
	if strings.TrimSpace(cloned.ParentFolderID) == "" {
		cloned.ParentFolderID = mb.wellKnown["inbox"]
	} else if wk, ok := mb.wellKnown[strings.ToLower(strings.TrimSpace(cloned.ParentFolderID))]; ok {
		cloned.ParentFolderID = wk
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "html"
	}

	mb.seq++
	if _, exists := mb.messages[cloned.ID]; !exists {
		mb.messageOrder = append(mb.messageOrder, cloned.ID)
	}
	mb.messages[cloned.ID] = &mockMessage{
		summary:     cloned,
		contentType: contentType,
		body:        body,
		uniqueBody:  uniqueBody,
		updatedSeq:  mb.seq,
	}
	delete(mb.removedAtSeq, cloned.ID)
	return cloneMessageSummary(cloned)
}

func (m *MockMailClient) InvalidateDeltaTokens(mailboxID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	uid := m.resolveUserIDLocked(mailboxID)
	if mb := m.mailboxes[uid]; mb != nil {
		mb.deltaTokens = make(map[string]uint64)
	}
}

func (m *MockMailClient) ensureMailboxLocked(userID string) *mockMailbox {
	if mb, ok := m.mailboxes[userID]; ok {
		return mb
	}
	mb := &mockMailbox{
		folders:      make(map[string]Folder),
		wellKnown:    make(map[string]string),
		messages:     make(map[string]*mockMessage),
		deltaTokens:  make(map[string]uint64),
		removedAtSeq: make(map[string]uint64),
	}
	defaults := []struct {
		key         string
		id          string
		displayName string
		deletedRoot bool
	}{
		{key: "inbox", id: "wk-inbox-" + userID, displayName: "Inbox"},
		{key: "archive", id: "wk-archive-" + userID, displayName: "Archive"},
		{key: "deleteditems", id: "wk-deleted-" + userID, displayName: "Deleted Items", deletedRoot: true},
		{key: "sentitems", id: "wk-sent-" + userID, displayName: "Sent Items"},
	}
	for _, d := range defaults {
		mb.wellKnown[d.key] = d.id
		mb.folderOrder = append(mb.folderOrder, d.id)
		mb.folders[d.id] = Folder{
			ID:                  d.id,
			DisplayName:         d.displayName,
			Path:                d.displayName,
			IsDeletedItemsRoot:  d.deletedRoot,
			IsUnderDeletedItems: d.deletedRoot,
		}
	}
	m.mailboxes[userID] = mb
	return mb
}

func (m *MockMailClient) resolveUserIDLocked(idOrUPN string) string {
	key := strings.ToLower(strings.TrimSpace(idOrUPN))
	if uid, ok := m.userKeyToID[key]; ok {
		return uid
	}
	if _, ok := m.mailboxes[strings.TrimSpace(idOrUPN)]; ok {
		return strings.TrimSpace(idOrUPN)
	}
	return ""
}

func (m *MockMailClient) checkMailboxAccessLocked(mailboxID string) (string, *mockMailbox, error) {
	uid := m.resolveUserIDLocked(mailboxID)
	if uid == "" {
		return "", nil, &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}
	if m.rbacGroupID != "" {
		gKey := strings.ToLower(m.rbacGroupID)
		if !m.groupMembers[gKey][strings.ToLower(uid)] {
			return "", nil, &GraphError{
				Method: http.MethodGet,
				Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/mailFolders/Inbox/messages",
				Status: http.StatusForbidden,
				Code:   "ErrorAccessDenied",
			}
		}
	}
	return uid, m.ensureMailboxLocked(uid), nil
}

func (m *MockMailClient) recomputeFolderMetadataLocked(mb *mockMailbox) {
	list := make([]Folder, 0, len(mb.folderOrder))
	for _, id := range mb.folderOrder {
		if f, ok := mb.folders[id]; ok {
			list = append(list, f)
		}
	}
	propagateParentChainMetadata(list, mb.wellKnown["deleteditems"])
	for _, f := range list {
		mb.folders[f.ID] = f
	}
}

func (m *MockMailClient) ResolveUser(ctx context.Context, userIDOrUPN string) (UserProfile, error) {
	if err := ctx.Err(); err != nil {
		return UserProfile{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	uid := m.resolveUserIDLocked(userIDOrUPN)
	profile, ok := m.usersByID[uid]
	if !ok {
		return UserProfile{}, &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(userIDOrUPN),
			Status: http.StatusNotFound,
			Code:   "Request_ResourceNotFound",
		}
	}
	return profile, nil
}

func (m *MockMailClient) CheckGroupMember(ctx context.Context, userOID, groupID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	uid := m.resolveUserIDLocked(userOID)
	if uid == "" {
		uid = strings.TrimSpace(userOID)
	}
	gKey := strings.ToLower(strings.TrimSpace(groupID))
	uKey := strings.ToLower(uid)
	return m.groupMembers[gKey][uKey], nil
}

func (m *MockMailClient) WalkFolders(ctx context.Context, mailboxID string) ([]Folder, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return nil, err
	}
	m.recomputeFolderMetadataLocked(mb)

	counts := make(map[string]int, len(mb.folders))
	unreads := make(map[string]int, len(mb.folders))
	for _, msg := range mb.messages {
		counts[msg.summary.ParentFolderID]++
		if !msg.summary.IsRead {
			unreads[msg.summary.ParentFolderID]++
		}
	}

	out := make([]Folder, 0, len(mb.folderOrder))
	for _, id := range mb.folderOrder {
		if f, ok := mb.folders[id]; ok {
			f.TotalItemCount = counts[id]
			f.UnreadItemCount = unreads[id]
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *MockMailClient) CreateFolder(ctx context.Context, mailboxID, folderPath string) (Folder, error) {
	if err := ctx.Err(); err != nil {
		return Folder{}, err
	}
	segments, err := ir.SplitFolderPath(folderPath)
	if err != nil {
		return Folder{}, fmt.Errorf("graph: invalid folderPath: %w", err)
	}
	if strings.EqualFold(segments[0], "Deleted Items") || strings.EqualFold(segments[0], "deleteditems") {
		return Folder{}, ErrDeletedItemsDestination
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return Folder{}, err
	}
	m.recomputeFolderMetadataLocked(mb)

	parentID := ""
	currentPath := ""
	var current Folder

	for _, seg := range segments {
		found := false
		for _, id := range mb.folderOrder {
			f := mb.folders[id]
			if f.ParentFolderID == parentID && strings.EqualFold(f.DisplayName, seg) {
				if f.IsUnderDeletedItems || f.IsDeletedItemsRoot {
					return Folder{}, ErrDeletedItemsDestination
				}
				current = f
				parentID = f.ID
				currentPath = f.Path
				found = true
				break
			}
		}
		if found {
			continue
		}

		mb.nextFolderSeq++
		newID := fmt.Sprintf("fld-%d", mb.nextFolderSeq)
		if currentPath == "" {
			currentPath = seg
		} else {
			currentPath = currentPath + "/" + seg
		}
		created := Folder{
			ID:             newID,
			ParentFolderID: parentID,
			DisplayName:    seg,
			Path:           currentPath,
		}
		if parentID != "" {
			parent := mb.folders[parentID]
			parent.ChildFolderCount++
			mb.folders[parentID] = parent
		}
		mb.folderOrder = append(mb.folderOrder, newID)
		mb.folders[newID] = created
		parentID = newID
		current = created
	}

	m.recomputeFolderMetadataLocked(mb)
	return mb.folders[current.ID], nil
}

func (m *MockMailClient) DeltaInbox(ctx context.Context, mailboxID, deltaLink string) (DeltaResult, error) {
	if err := ctx.Err(); err != nil {
		return DeltaResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	uid, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return DeltaResult{}, err
	}

	var sinceSeq uint64
	if strings.TrimSpace(deltaLink) != "" {
		seq, ok := mb.deltaTokens[strings.TrimSpace(deltaLink)]
		if !ok {
			gErr := &GraphError{
				Method: http.MethodGet,
				Path:   "/v1.0/users/" + sanitizeIdentifier(uid) + "/mailFolders/Inbox/messages/delta",
				Status: http.StatusGone,
				Code:   "syncStateNotFound",
			}
			return DeltaResult{}, fmt.Errorf("%w: %w", ErrResyncRequired, gErr)
		}
		sinceSeq = seq
	}

	inboxID := mb.wellKnown["inbox"]
	res := DeltaResult{
		SelectFingerprint: DeltaSelectFingerprint(),
	}

	for _, id := range mb.messageOrder {
		msg, ok := mb.messages[id]
		if !ok {
			continue
		}
		if msg.summary.ParentFolderID == inboxID && msg.updatedSeq > sinceSeq {
			res.Messages = append(res.Messages, cloneMessageSummary(msg.summary))
		}
	}
	if sinceSeq > 0 {
		for id, remSeq := range mb.removedAtSeq {
			if remSeq > sinceSeq {
				res.RemovedIDs = append(res.RemovedIDs, id)
			}
		}
		sort.Strings(res.RemovedIDs)
	}

	mb.seq++
	token := fmt.Sprintf("https://graph.microsoft.com/v1.0/users/%s/mailFolders/Inbox/messages/delta?$deltatoken=%d", uid, mb.seq)
	mb.deltaTokens[token] = mb.seq
	res.DeltaLink = token
	return res, nil
}

func (m *MockMailClient) GetMessage(ctx context.Context, mailboxID, messageID string) (MessageSummary, error) {
	if err := ctx.Err(); err != nil {
		return MessageSummary{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return MessageSummary{}, err
	}
	msg, ok := mb.messages[strings.TrimSpace(messageID)]
	if !ok {
		return MessageSummary{}, &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(messageID),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}
	return cloneMessageSummary(msg.summary), nil
}

func (m *MockMailClient) GetBodyPlainText(ctx context.Context, mailboxID, messageID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.RLock()
	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		m.mu.RUnlock()
		return "", err
	}
	msg, ok := mb.messages[strings.TrimSpace(messageID)]
	if !ok {
		m.mu.RUnlock()
		return "", &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(messageID),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}
	ct := msg.contentType
	body := msg.body
	m.mu.RUnlock()

	limited := io.LimitReader(strings.NewReader(body), MaxRawBodyBytes)
	if strings.EqualFold(strings.TrimSpace(ct), "text") {
		return extractPlainTextFromText(limited, MaxBodyRunes), nil
	}
	return ExtractPlainTextFromHTML(limited, MaxBodyRunes), nil
}

func (m *MockMailClient) GetMessageBody(ctx context.Context, mailboxID, messageID string, maxRunes int, uniqueOnly bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if maxRunes <= 0 {
		maxRunes = MaxBodyRunes
	}
	m.mu.RLock()
	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		m.mu.RUnlock()
		return "", err
	}
	msg, ok := mb.messages[strings.TrimSpace(messageID)]
	if !ok {
		m.mu.RUnlock()
		return "", &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(messageID),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}
	ct := msg.contentType
	body := msg.body
	uniqueBody := msg.uniqueBody
	m.mu.RUnlock()

	extract := func(raw string) string {
		limited := io.LimitReader(strings.NewReader(raw), MaxRawBodyBytes)
		if strings.EqualFold(strings.TrimSpace(ct), "text") {
			return extractPlainTextFromText(limited, maxRunes)
		}
		return ExtractPlainTextPreserveParagraphs(limited, maxRunes)
	}

	if uniqueOnly && uniqueBody != "" {
		if text := extract(uniqueBody); strings.TrimSpace(text) != "" {
			return text, nil
		}
	}
	return extract(body), nil
}

func (m *MockMailClient) GetWebLink(ctx context.Context, mailboxID, messageID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(messageID)
	if _, ok := mb.messages[id]; !ok {
		return "", &GraphError{
			Method: http.MethodGet,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(id),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}
	return "https://outlook.office.com/mail/id/" + id, nil
}

func (m *MockMailClient) FindByInternetMessageID(ctx context.Context, mailboxID, internetMessageID string) ([]MessageSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target := strings.TrimSpace(internetMessageID)
	if target == "" {
		return nil, fmt.Errorf("graph: internetMessageID is required")
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return nil, err
	}

	var out []MessageSummary
	for _, id := range mb.messageOrder {
		if msg, ok := mb.messages[id]; ok && msg.summary.InternetMessageID == target {
			out = append(out, cloneMessageSummary(msg.summary))
		}
	}
	return out, nil
}

func (m *MockMailClient) MoveMessage(ctx context.Context, mailboxID, messageID, destinationFolderID string) (MoveResult, error) {
	if err := ctx.Err(); err != nil {
		return MoveResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return MoveResult{}, err
	}

	origID := strings.TrimSpace(messageID)
	msg, ok := mb.messages[origID]
	if !ok {
		return MoveResult{}, &GraphError{
			Method: http.MethodPost,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(origID) + "/move",
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}

	destKey := strings.TrimSpace(destinationFolderID)
	resolvedDestID := destKey
	if wkID, isWK := mb.wellKnown[strings.ToLower(destKey)]; isWK {
		resolvedDestID = wkID
	}
	if _, folderExists := mb.folders[resolvedDestID]; !folderExists {
		return MoveResult{}, &GraphError{
			Method: http.MethodPost,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(origID) + "/move",
			Status: http.StatusNotFound,
			Code:   "ErrorFolderNotFound",
		}
	}

	inboxID := mb.wellKnown["inbox"]
	archiveID := mb.wellKnown["archive"]
	wasInInbox := msg.summary.ParentFolderID == inboxID

	mb.seq++
	newID := origID
	if m.rotateIDOnArchiveMove && resolvedDestID == archiveID {
		mb.nextMoveSeq++
		newID = fmt.Sprintf("%s-arch-%d", origID, mb.nextMoveSeq)
	}

	if wasInInbox && resolvedDestID != inboxID {
		mb.removedAtSeq[origID] = mb.seq
	} else if resolvedDestID == inboxID {
		delete(mb.removedAtSeq, origID)
		delete(mb.removedAtSeq, newID)
	}

	msg.summary.ParentFolderID = resolvedDestID
	msg.updatedSeq = mb.seq

	if newID != origID {
		delete(mb.messages, origID)
		msg.summary.ID = newID
		mb.messages[newID] = msg
		for i, id := range mb.messageOrder {
			if id == origID {
				mb.messageOrder[i] = newID
				break
			}
		}
	}

	return MoveResult{
		ID:      newID,
		WebLink: "https://outlook.office.com/mail/id/" + newID,
	}, nil
}

func (m *MockMailClient) PatchMessage(ctx context.Context, mailboxID, messageID string, patch MessagePatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	_, mb, err := m.checkMailboxAccessLocked(mailboxID)
	if err != nil {
		return err
	}

	id := strings.TrimSpace(messageID)
	msg, ok := mb.messages[id]
	if !ok {
		return &GraphError{
			Method: http.MethodPatch,
			Path:   "/v1.0/users/" + sanitizeIdentifier(mailboxID) + "/messages/" + sanitizeIdentifier(id),
			Status: http.StatusNotFound,
			Code:   "ErrorItemNotFound",
		}
	}

	if patch.IsRead != nil {
		msg.summary.IsRead = *patch.IsRead
	}
	if patch.FlagStatus != nil {
		msg.summary.Flag.FlagStatus = strings.TrimSpace(*patch.FlagStatus)
	}
	if len(patch.AddCategories) > 0 || len(patch.RemoveCategories) > 0 {
		base := patch.ExistingCategories
		if base == nil {
			base = msg.summary.Categories
		}
		msg.summary.Categories = MergeCategories(base, patch.AddCategories, patch.RemoveCategories)
	}

	mb.seq++
	msg.updatedSeq = mb.seq
	return nil
}

func (m *MockMailClient) CreateSubscription(ctx context.Context, req CreateSubscriptionRequest) (Subscription, error) {
	if err := ctx.Err(); err != nil {
		return Subscription{}, err
	}
	if strings.TrimSpace(req.Resource) == "" || strings.TrimSpace(req.ChangeType) == "" ||
		strings.TrimSpace(req.NotificationURL) == "" || req.ClientState == "" || req.ExpirationDateTime.IsZero() {
		return Subscription{}, fmt.Errorf("graph: invalid CreateSubscriptionRequest")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.nextSubSeq++
	sub := Subscription{
		ID:                       fmt.Sprintf("sub-%d", m.nextSubSeq),
		Resource:                 strings.TrimSpace(req.Resource),
		ChangeType:               strings.TrimSpace(req.ChangeType),
		NotificationURL:          strings.TrimSpace(req.NotificationURL),
		LifecycleNotificationURL: strings.TrimSpace(req.LifecycleNotificationURL),
		ExpirationDateTime:       req.ExpirationDateTime.UTC(),
	}
	m.subscriptions[sub.ID] = sub
	return sub, nil
}

func (m *MockMailClient) RenewSubscription(ctx context.Context, subscriptionID string, expiresAt time.Time) (Subscription, error) {
	if err := ctx.Err(); err != nil {
		return Subscription{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	id := strings.TrimSpace(subscriptionID)
	sub, ok := m.subscriptions[id]
	if !ok {
		return Subscription{}, &GraphError{
			Method: http.MethodPatch,
			Path:   "/v1.0/subscriptions/" + sanitizeIdentifier(id),
			Status: http.StatusNotFound,
			Code:   "ResourceNotFound",
		}
	}
	sub.ExpirationDateTime = expiresAt.UTC()
	m.subscriptions[id] = sub
	return sub, nil
}

func (m *MockMailClient) DeleteSubscription(ctx context.Context, subscriptionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	id := strings.TrimSpace(subscriptionID)
	if _, ok := m.subscriptions[id]; !ok {
		return &GraphError{
			Method: http.MethodDelete,
			Path:   "/v1.0/subscriptions/" + sanitizeIdentifier(id),
			Status: http.StatusNotFound,
			Code:   "ResourceNotFound",
		}
	}
	delete(m.subscriptions, id)
	return nil
}

func (m *MockMailClient) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]Subscription, 0, len(m.subscriptions))
	for _, sub := range m.subscriptions {
		out = append(out, sub)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MockMailClient) RBACCanaryCheck(ctx context.Context, canaryUPNs []string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrCanaryTransient, err)
	}
	canaries, err := normalizeDistinctCanaries(canaryUPNs)
	if err != nil {
		return err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, canary := range canaries {
		uid := m.resolveUserIDLocked(canary)
		if uid == "" {
			return fmt.Errorf("%w: canary %q not found (404)", ErrCanaryFailed, sanitizeIdentifier(canary))
		}
		if m.rbacGroupID == "" || m.groupMembers[strings.ToLower(m.rbacGroupID)][strings.ToLower(uid)] {
			return fmt.Errorf("%w: canary %q accessible (200 RBAC breach)", ErrCanaryFailed, sanitizeIdentifier(canary))
		}
	}
	return nil
}

func (m *MockMailClient) seedDefaultGAL() {
	m.galUsers = []GALDirectoryUser{
		// Software Engineering (5)
		{ID: "gal-sw-1", DisplayName: "Maya Chen", Email: "mchen@example.com", Department: "Software Engineering", JobTitle: "Principal Engineer", Country: "United States"},
		{ID: "gal-sw-2", DisplayName: "Liam Patel", Email: "lpatel@example.com", Department: "Software Engineering", JobTitle: "Staff Backend Engineer", Country: "United States"},
		{ID: "gal-sw-3", DisplayName: "Noah Rivera", Email: "nrivera@example.com", Department: "Software Engineering", JobTitle: "Senior Software Engineer", Country: "Israel"},
		{ID: "gal-sw-4", DisplayName: "Zoe Kim", Email: "zkim@example.com", Department: "Software Engineering", JobTitle: "Bioinformatics Engineer", Country: "Israel"},
		{ID: "gal-sw-5", DisplayName: "Owen Brooks", Email: "obrooks@example.com", Department: "Software Engineering", JobTitle: "ML Platform Engineer", Country: "United States"},
		// Clinical Ops (3)
		{ID: "gal-co-1", DisplayName: "Sarah Lin", Email: "slin@example.com", Department: "Clinical Ops", JobTitle: "Clinical Trial Manager", Country: "United States"},
		{ID: "gal-co-2", DisplayName: "Rachel Green", Email: "rgreen@example.com", Department: "Clinical Ops", JobTitle: "Clinical Research Coordinator", Country: "Israel"},
		{ID: "gal-co-3", DisplayName: "David Okafor", Email: "dokafor@example.com", Department: "Clinical Ops", JobTitle: "Director of Clinical Operations", Country: "United States"},
		// Finance (3)
		{ID: "gal-fn-1", DisplayName: "Priya Nair", Email: "pnair@example.com", Department: "Finance", JobTitle: "VP Finance", Country: "United States"},
		{ID: "gal-fn-2", DisplayName: "Ben Carter", Email: "bcarter@example.com", Department: "Finance", JobTitle: "Senior Accountant", Country: "United States"},
		{ID: "gal-fn-3", DisplayName: "Hannah Gold", Email: "hgold@example.com", Department: "Finance", JobTitle: "AP Specialist", Country: "Israel"},
		// IT (2)
		{ID: "gal-it-1", DisplayName: "Sam Rivera", Email: "srivera@example.com", Department: "IT", JobTitle: "IT Director", Country: "United States"},
		{ID: "gal-it-2", DisplayName: "Dev User", Email: "dev@example.com", Department: "IT", JobTitle: "Systems Engineer", Country: "United States"},
		// Leadership (2)
		{ID: "gal-ld-1", DisplayName: "Jordan Vance (CEO)", Email: "jvance@example.com", Department: "Leadership", JobTitle: "Chief Executive Officer", Country: "United States"},
		{ID: "gal-ld-2", DisplayName: "Eli Vance", Email: "eli@example.com", Department: "Leadership", JobTitle: "Chief Scientific Officer", Country: "Israel"},
	}
	m.galGroups = []GALDirectoryGroup{
		{ID: "grp-software-team", DisplayName: "Software Team", Mail: "software@example.com"},
		{ID: "grp-leadership", DisplayName: "Leadership", Mail: "leadership@example.com"},
		{ID: "grp-clinical-ops", DisplayName: "All Clinical Ops", Mail: "clinical-ops@example.com"},
	}
	m.galMembers = map[string][]string{
		"grp-software-team": {"mchen@example.com", "lpatel@example.com", "nrivera@example.com", "zkim@example.com", "obrooks@example.com"},
		"grp-leadership":    {"jvance@example.com", "eli@example.com"},
		"grp-clinical-ops":  {"slin@example.com", "rgreen@example.com", "dokafor@example.com"},
	}
}

func (m *MockMailClient) SeedGAL(users []GALDirectoryUser, groups []GALDirectoryGroup, members map[string][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.galUsers = append([]GALDirectoryUser(nil), users...)
	m.galGroups = append([]GALDirectoryGroup(nil), groups...)
	m.galMembers = make(map[string][]string, len(members))
	for k, v := range members {
		m.galMembers[k] = append([]string(nil), v...)
	}
}

func (m *MockMailClient) ListGALUsers(ctx context.Context) ([]GALDirectoryUser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]GALDirectoryUser, len(m.galUsers))
	copy(out, m.galUsers)
	return out, nil
}

func (m *MockMailClient) ListGALGroupsWithMembers(ctx context.Context) ([]GALDirectoryGroup, map[string][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	groups := make([]GALDirectoryGroup, len(m.galGroups))
	copy(groups, m.galGroups)
	members := make(map[string][]string, len(m.galMembers))
	for k, v := range m.galMembers {
		members[k] = append([]string(nil), v...)
	}
	return groups, members, nil
}

func cloneMessageSummary(src MessageSummary) MessageSummary {
	dst := src
	if src.From != nil {
		cp := *src.From
		dst.From = &cp
	}
	if src.Sender != nil {
		cp := *src.Sender
		dst.Sender = &cp
	}
	if src.ToRecipients != nil {
		dst.ToRecipients = append([]Recipient(nil), src.ToRecipients...)
	}
	if src.CcRecipients != nil {
		dst.CcRecipients = append([]Recipient(nil), src.CcRecipients...)
	}
	if src.Categories != nil {
		dst.Categories = append([]string(nil), src.Categories...)
	}
	if src.InternetMessageHeaders != nil {
		dst.InternetMessageHeaders = append([]InternetMessageHeader(nil), src.InternetMessageHeaders...)
	}
	return dst
}
