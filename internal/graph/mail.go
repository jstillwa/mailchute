package graph

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	MaxRawBodyBytes = 2 << 20
	MaxBodyRunes    = 4000

	maxCategoryPatchRetries = 3
	maxReplyTargetIDs       = 64
	maxReplyTargetIDBytes   = 512

	// DeltaSelectFields contains no spaces so Graph never rejects the query with a control-character error.
	DeltaSelectFields = "id,parentFolderId,internetMessageId,conversationId,subject,from,sender,toRecipients,ccRecipients,receivedDateTime,isRead,isDraft,hasAttachments,flag,categories,bodyPreview,internetMessageHeaders"
)

type EmailAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type Recipient struct {
	EmailAddress EmailAddress `json:"emailAddress"`
}

type FollowupFlag struct {
	FlagStatus string `json:"flagStatus"`
}

type InternetMessageHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type MessageSummary struct {
	ID                     string                  `json:"id"`
	ETag                   string                  `json:"@odata.etag,omitempty"`
	ParentFolderID         string                  `json:"parentFolderId"`
	InternetMessageID      string                  `json:"internetMessageId"`
	ConversationID         string                  `json:"conversationId"`
	Subject                string                  `json:"subject"`
	From                   *Recipient              `json:"from,omitempty"`
	Sender                 *Recipient              `json:"sender,omitempty"`
	ToRecipients           []Recipient             `json:"toRecipients,omitempty"`
	CcRecipients           []Recipient             `json:"ccRecipients,omitempty"`
	ReceivedDateTime       time.Time               `json:"receivedDateTime"`
	IsRead                 bool                    `json:"isRead"`
	IsDraft                bool                    `json:"isDraft"`
	HasAttachments         bool                    `json:"hasAttachments"`
	Flag                   FollowupFlag            `json:"flag"`
	Categories             []string                `json:"categories,omitempty"`
	BodyPreview            string                  `json:"bodyPreview"`
	InternetMessageHeaders []InternetMessageHeader `json:"internetMessageHeaders,omitempty"`
}

func (m MessageSummary) FromAddress() string {
	if m.From != nil && strings.TrimSpace(m.From.EmailAddress.Address) != "" {
		return strings.TrimSpace(m.From.EmailAddress.Address)
	}
	if m.Sender != nil {
		return strings.TrimSpace(m.Sender.EmailAddress.Address)
	}
	return ""
}

func (m MessageSummary) FromName() string {
	if m.From != nil && strings.TrimSpace(m.From.EmailAddress.Name) != "" {
		return strings.TrimSpace(m.From.EmailAddress.Name)
	}
	if m.Sender != nil {
		return strings.TrimSpace(m.Sender.EmailAddress.Name)
	}
	return ""
}

func (m MessageSummary) IsFlagged() bool {
	return strings.EqualFold(strings.TrimSpace(m.Flag.FlagStatus), "flagged")
}

func (m MessageSummary) HeaderValues(name string) []string {
	var out []string
	for _, h := range m.InternetMessageHeaders {
		if strings.EqualFold(strings.TrimSpace(h.Name), name) {
			out = append(out, h.Value)
		}
	}
	return out
}

func (m MessageSummary) HasUnsubscribeHeader() bool {
	for _, v := range m.HeaderValues("List-Unsubscribe") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// ReplyTargetIDs parses RFC 5322 <...> message IDs from In-Reply-To and References
// headers in order of first appearance, deduplicated and bounded.
func ReplyTargetIDs(msg MessageSummary) []string {
	seen := make(map[string]bool)
	var out []string
	for _, headerName := range []string{"In-Reply-To", "References"} {
		for _, v := range msg.HeaderValues(headerName) {
			for _, id := range extractBracketedMessageIDs(v) {
				if len(id) > maxReplyTargetIDBytes || seen[id] {
					continue
				}
				seen[id] = true
				out = append(out, id)
				if len(out) >= maxReplyTargetIDs {
					return out
				}
			}
		}
	}
	return out
}

func extractBracketedMessageIDs(raw string) []string {
	var out []string
	for i := 0; i < len(raw); i++ {
		if raw[i] != '<' {
			continue
		}
		start := i
		for j := i + 1; j < len(raw); j++ {
			if raw[j] == '<' {
				start = j
				continue
			}
			if raw[j] == '>' {
				inner := raw[start+1 : j]
				if isValidRFC5322MessageIDInner(inner) {
					out = append(out, "<"+inner+">")
				}
				i = j
				break
			}
			if j == len(raw)-1 {
				return out
			}
		}
	}
	return out
}

func isValidRFC5322MessageIDInner(inner string) bool {
	if inner == "" {
		return false
	}
	at := strings.IndexByte(inner, '@')
	if at <= 0 || at >= len(inner)-1 {
		return false
	}
	for _, r := range inner {
		if r <= 0x20 || r == 0x7f || r == '<' || r == '>' {
			return false
		}
	}
	return true
}

// IsAtlassianNotification reports whether msg carries Jira/Atlassian automated-notification headers
// or an Atlassian-originated Message-ID.
func IsAtlassianNotification(msg MessageSummary) (reason string, ok bool) {
	for _, v := range msg.HeaderValues("X-JIRA-FingerPrint") {
		if strings.TrimSpace(v) != "" {
			return "x-jira-fingerprint", true
		}
	}
	autoSubmitted := false
	for _, v := range msg.HeaderValues("Auto-Submitted") {
		token := strings.TrimSpace(strings.SplitN(strings.TrimSpace(v), ";", 2)[0])
		if token != "" && !strings.EqualFold(token, "no") {
			autoSubmitted = true
			break
		}
	}
	if autoSubmitted {
		if (msg.From != nil && isAtlassianDomain(msg.From.EmailAddress.Address)) ||
			(msg.Sender != nil && isAtlassianDomain(msg.Sender.EmailAddress.Address)) {
			return "auto-submitted-atlassian", true
		}
		for _, headerName := range []string{"Return-Path", "From", "Sender"} {
			for _, v := range msg.HeaderValues(headerName) {
				if isAtlassianDomain(v) {
					return "auto-submitted-atlassian", true
				}
			}
		}
	}
	if isAtlassianMessageID(msg.InternetMessageID) {
		return "atlassian-message-id", true
	}
	for _, v := range msg.HeaderValues("Message-ID") {
		if isAtlassianMessageID(v) {
			return "atlassian-message-id", true
		}
	}
	return "", false
}

func isAtlassianMessageID(raw string) bool {
	for _, token := range extractBracketedMessageIDs(raw) {
		inner := token[1 : len(token)-1]
		at := strings.IndexByte(inner, '@')
		if at <= 0 || at != strings.LastIndexByte(inner, '@') {
			continue
		}
		host := strings.ToLower(inner[at+1:])
		if strings.HasSuffix(host, ".") && !strings.HasSuffix(host, "..") {
			host = strings.TrimSuffix(host, ".")
		}
		if host == "atlassian.jira" ||
			matchesBaseDomain(host, "atlassian.net") ||
			matchesBaseDomain(host, "atlassian.com") {
			return true
		}
	}
	return false
}

func isAtlassianDomain(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	var addr string
	var parsed bool
	if a, err := mail.ParseAddress(trimmed); err == nil {
		addr = strings.TrimSpace(a.Address)
		parsed = true
	} else {
		addr = trimmed
		if strings.HasPrefix(addr, "<") && strings.HasSuffix(addr, ">") {
			addr = strings.TrimSpace(addr[1 : len(addr)-1])
		}
	}
	at := strings.LastIndexByte(addr, '@')
	if at <= 0 {
		return false
	}
	if !parsed && strings.IndexByte(addr, '@') != at {
		return false
	}
	d := strings.ToLower(strings.TrimSpace(addr[at+1:]))
	if strings.HasSuffix(d, ".") && !strings.HasSuffix(d, "..") {
		d = strings.TrimSuffix(d, ".")
	}
	return matchesBaseDomain(d, "atlassian.net") || matchesBaseDomain(d, "atlassian.com")
}

func matchesBaseDomain(d, base string) bool {
	if d == base {
		return true
	}
	suffix := "." + base
	if !strings.HasSuffix(d, suffix) {
		return false
	}
	prefix := strings.TrimSuffix(d, suffix)
	if prefix == "" {
		return false
	}
	for _, label := range strings.Split(prefix, ".") {
		if label == "" {
			return false
		}
	}
	return true
}

type DeltaResult struct {
	Messages          []MessageSummary
	RemovedIDs        []string
	NextLink          string
	DeltaLink         string
	SelectFingerprint string
}

type MoveResult struct {
	ID      string
	WebLink string
}

type MessagePatch struct {
	IsRead             *bool
	FlagStatus         *string
	ExistingCategories []string
	AddCategories      []string
	RemoveCategories   []string
	ETag               string
}

func DeltaSelectFingerprint() string {
	sum := sha256.Sum256([]byte(DeltaSelectFields))
	return hex.EncodeToString(sum[:8])
}

type deltaWireMessage struct {
	MessageSummary
	Removed json.RawMessage `json:"@removed"`
}

func (m deltaWireMessage) isRemoved() bool {
	trimmed := bytes.TrimSpace(m.Removed)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func (c *Client) DeltaInbox(ctx context.Context, mailboxID, deltaLink string) (DeltaResult, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return DeltaResult{}, err
	}

	nextURL := strings.TrimSpace(deltaLink)
	if nextURL != "" {
		if _, err := c.validateGraphURL(nextURL); err != nil {
			return DeltaResult{}, err
		}
	} else {
		nextURL = c.endpointURL("/v1.0/users/" + escapedMailbox + "/mailFolders/Inbox/messages/delta?$select=" + DeltaSelectFields)
	}

	res := DeltaResult{
		SelectFingerprint: DeltaSelectFingerprint(),
	}
	deltaHeaders := http.Header{
		"Prefer": []string{DeltaMaxPageSizePreferHeader},
	}

	for page := 0; page < deltaPageChunkLimit; page++ {
		var wirePage struct {
			Value     []deltaWireMessage `json:"value"`
			NextLink  string             `json:"@odata.nextLink"`
			DeltaLink string             `json:"@odata.deltaLink"`
		}
		if err := c.doJSONWithHeaders(ctx, mailboxID, http.MethodGet, nextURL, deltaHeaders, nil, &wirePage); err != nil {
			if IsNeedsResync(err) {
				return DeltaResult{}, fmt.Errorf("%w: %w", ErrResyncRequired, err)
			}
			return DeltaResult{}, err
		}

		for _, item := range wirePage.Value {
			if item.isRemoved() {
				if id := strings.TrimSpace(item.ID); id != "" {
					res.RemovedIDs = append(res.RemovedIDs, id)
				}
				continue
			}
			res.Messages = append(res.Messages, item.MessageSummary)
		}

		if nl := strings.TrimSpace(wirePage.NextLink); nl != "" {
			if _, err := c.validateGraphURL(nl); err != nil {
				return DeltaResult{}, err
			}
			nextURL = nl
			if page+1 == deltaPageChunkLimit {
				res.NextLink = nextURL
				return res, nil
			}
			continue
		}

		if dl := strings.TrimSpace(wirePage.DeltaLink); dl != "" {
			if _, err := c.validateGraphURL(dl); err != nil {
				return DeltaResult{}, err
			}
			res.DeltaLink = dl
		}
		return res, nil
	}

	res.NextLink = nextURL
	return res, nil
}

func (c *Client) GetMessage(ctx context.Context, mailboxID, messageID string) (MessageSummary, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return MessageSummary{}, err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return MessageSummary{}, err
	}

	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg + "?$select=" + DeltaSelectFields)
	var msg MessageSummary
	if err := c.doJSON(ctx, mailboxID, http.MethodGet, reqURL, nil, &msg); err != nil {
		return MessageSummary{}, err
	}
	if strings.TrimSpace(msg.ID) == "" {
		return MessageSummary{}, errors.New("graph: GetMessage response missing message id")
	}
	return msg, nil
}

type messageBodyContent struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type messageBodyEnvelope struct {
	ID         string             `json:"id"`
	Body       messageBodyContent `json:"body"`
	UniqueBody messageBodyContent `json:"uniqueBody"`
}

func (c *Client) GetBodyPlainText(ctx context.Context, mailboxID, messageID string) (string, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return "", err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return "", err
	}
	return c.fetchMessageBodyField(ctx, mailboxID, escapedMailbox, escapedMsg, "body", MaxBodyRunes, false)
}

func (c *Client) GetMessageBody(ctx context.Context, mailboxID, messageID string, maxRunes int, uniqueOnly bool) (string, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return "", err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return "", err
	}
	if maxRunes <= 0 {
		maxRunes = MaxBodyRunes
	}

	if uniqueOnly {
		text, err := c.fetchMessageBodyField(ctx, mailboxID, escapedMailbox, escapedMsg, "uniqueBody", maxRunes, true)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(text) != "" {
			return text, nil
		}
	}

	return c.fetchMessageBodyField(ctx, mailboxID, escapedMailbox, escapedMsg, "body", maxRunes, true)
}

func (c *Client) fetchMessageBodyField(ctx context.Context, mailboxID, escapedMailbox, escapedMsg, fieldName string, maxRunes int, preserveParagraphs bool) (string, error) {
	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg + "?$select=id," + fieldName)
	raw, _, err := c.doRaw(ctx, mailboxID, http.MethodGet, reqURL, nil, MaxRawBodyBytes, true)
	if err != nil {
		return "", err
	}

	contentType, content, err := decodeMessageBodyPayload(raw, fieldName)
	if err != nil {
		return "", err
	}

	limitedContent := io.LimitReader(strings.NewReader(content), MaxRawBodyBytes)
	if strings.EqualFold(strings.TrimSpace(contentType), "text") {
		return extractPlainTextFromText(limitedContent, maxRunes), nil
	}
	if preserveParagraphs {
		return ExtractPlainTextPreserveParagraphs(limitedContent, maxRunes), nil
	}
	return ExtractPlainTextFromHTML(limitedContent, maxRunes), nil
}

func decodeMessageBodyPayload(raw []byte, fieldName string) (contentType string, content string, err error) {
	var env messageBodyEnvelope
	if unmarshalErr := json.Unmarshal(raw, &env); unmarshalErr == nil {
		if fieldName == "uniqueBody" {
			return env.UniqueBody.ContentType, env.UniqueBody.Content, nil
		}
		return env.Body.ContentType, env.Body.Content, nil
	} else if int64(len(raw)) < MaxRawBodyBytes {
		return "", "", fmt.Errorf("graph: decode message %s JSON: %w", fieldName, unmarshalErr)
	}

	// Salvage truncated JSON when io.LimitReader(2<<20) cuts a >2 MiB Graph body mid-string.
	ct, salvaged, ok := salvageTruncatedBodyJSON(raw, fieldName)
	if !ok {
		return "", "", fmt.Errorf("graph: decode truncated 2 MiB message %s JSON failed", fieldName)
	}
	return ct, salvaged, nil
}

func salvageTruncatedBodyJSON(raw []byte, fieldNames ...string) (contentType string, content string, ok bool) {
	fieldName := "body"
	if len(fieldNames) > 0 && strings.TrimSpace(fieldNames[0]) != "" {
		fieldName = strings.TrimSpace(fieldNames[0])
	}

	search := raw
	fieldKey := []byte(`"` + fieldName + `"`)
	if fieldIdx := bytes.Index(raw, fieldKey); fieldIdx >= 0 {
		search = raw[fieldIdx+len(fieldKey):]
	}

	cIdx := bytes.Index(search, []byte(`"content"`))
	if cIdx < 0 {
		return "", "", false
	}
	afterContentKey := search[cIdx+len(`"content"`):]
	val, consumed, parsed := parsePartialJSONStringField(afterContentKey)
	if !parsed {
		return "", "", false
	}

	contentType = "html"
	if ctIdx := bytes.Index(search[:cIdx], []byte(`"contentType"`)); ctIdx >= 0 {
		if ct, _, ok := parsePartialJSONStringField(search[ctIdx+len(`"contentType"`) : cIdx]); ok {
			contentType = ct
		}
	} else if after := afterContentKey[consumed:]; len(after) > 0 {
		if ctIdx := bytes.Index(after, []byte(`"contentType"`)); ctIdx >= 0 {
			if ct, _, ok := parsePartialJSONStringField(after[ctIdx+len(`"contentType"`):]); ok {
				contentType = ct
			}
		}
	}

	return contentType, val, true
}

func parsePartialJSONStringField(afterKey []byte) (string, int, bool) {
	i := 0
	for i < len(afterKey) && isJSONSpace(afterKey[i]) {
		i++
	}
	if i >= len(afterKey) || afterKey[i] != ':' {
		return "", 0, false
	}
	i++
	for i < len(afterKey) && isJSONSpace(afterKey[i]) {
		i++
	}
	if i >= len(afterKey) || afterKey[i] != '"' {
		return "", 0, false
	}
	i++

	var b strings.Builder
	for i < len(afterKey) {
		ch := afterKey[i]
		if ch == '"' {
			return b.String(), i + 1, true
		}
		if ch != '\\' {
			r, width := utf8.DecodeRune(afterKey[i:])
			if r == utf8.RuneError && width == 1 {
				break
			}
			b.WriteRune(r)
			i += width
			continue
		}
		if i+1 >= len(afterKey) {
			break
		}
		esc := afterKey[i+1]
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
			i += 2
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		case 'u':
			if i+6 > len(afterKey) {
				return b.String(), i, true
			}
			u1, err := strconv.ParseUint(string(afterKey[i+2:i+6]), 16, 16)
			if err != nil {
				return b.String(), i, true
			}
			r1 := rune(u1)
			i += 6
			if utf16.IsSurrogate(r1) {
				if i+6 <= len(afterKey) && afterKey[i] == '\\' && afterKey[i+1] == 'u' {
					if u2, err2 := strconv.ParseUint(string(afterKey[i+2:i+6]), 16, 16); err2 == nil {
						b.WriteRune(utf16.DecodeRune(r1, rune(u2)))
						i += 6
						continue
					}
				}
			}
			b.WriteRune(r1)
		default:
			b.WriteByte(esc)
			i += 2
		}
	}
	return b.String(), i, true
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func extractPlainTextFromText(r io.Reader, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(r, MaxRawBodyBytes))
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)

	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	return truncateRunes(text, maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

// ExtractPlainTextFromHTML streams HTML tokens from r (capped at 2 MiB), strips <head>,
// <style>, <script>, and <title> subtrees, normalizes whitespace, and stops at maxRunes.
func ExtractPlainTextFromHTML(r io.Reader, maxRunes int) string {
	return extractPlainTextFromHTML(r, maxRunes, false)
}

// ExtractPlainTextPreserveParagraphs streams HTML tokens from r (capped at 2 MiB), strips
// <head>, <style>, <script>, and <title> subtrees, preserves double-newline paragraph breaks
// between block tags, retains https:// anchor URLs, and stops at maxRunes.
func ExtractPlainTextPreserveParagraphs(r io.Reader, maxRunes int) string {
	return extractPlainTextFromHTML(r, maxRunes, true)
}

func extractPlainTextFromHTML(r io.Reader, maxRunes int, preserveParagraphs bool) string {
	if maxRunes <= 0 {
		return ""
	}

	z := html.NewTokenizer(io.LimitReader(r, MaxRawBodyBytes))
	out := runeCappedTextBuilder{
		maxRunes:           maxRunes,
		preserveParagraphs: preserveParagraphs,
	}

	var inHead bool
	var styleDepth, scriptDepth, titleDepth int
	var anchorHref string
	var anchorText strings.Builder

	flushAnchor := func() {
		if anchorHref == "" || out.done {
			anchorHref = ""
			anchorText.Reset()
			return
		}
		href := anchorHref
		text := strings.TrimSpace(anchorText.String())
		anchorHref = ""
		anchorText.Reset()

		if text != "" && strings.Contains(strings.ToLower(text), strings.ToLower(href)) {
			return
		}
		if text != "" {
			if out.pendingBreak > breakSpace {
				out.pendingBreak = breakSpace
			}
			out.writeText(" (" + href + ")")
			return
		}
		if out.hasContent && out.pendingBreak == breakNone {
			out.raiseBreak(breakSpace)
		}
		out.writeText(href)
	}

	for !out.done {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if preserveParagraphs {
				flushAnchor()
			}
			return out.String()

		case html.StartTagToken:
			tn, hasAttr := z.TagName()
			tag := string(tn)
			switch tag {
			case "head":
				if styleDepth+scriptDepth+titleDepth == 0 {
					inHead = true
				}
			case "style":
				styleDepth++
			case "script":
				scriptDepth++
			case "title":
				titleDepth++
			default:
				if styleDepth+scriptDepth+titleDepth == 0 {
					if inHead && !isHeadMetadataTag(tag) {
						inHead = false
					}
					if !inHead {
						if preserveParagraphs && tag == "a" {
							flushAnchor()
							if hasAttr {
								anchorHref = extractAnchorHTTPSHref(z)
							}
						}
						if tag == "pre" {
							out.preDepth++
						}
						out.noteTagBoundary(tag)
					}
				}
			}

		case html.EndTagToken:
			tn, _ := z.TagName()
			tag := string(tn)
			switch tag {
			case "head":
				if styleDepth+scriptDepth+titleDepth == 0 {
					inHead = false
				}
			case "style":
				if styleDepth > 0 {
					styleDepth--
				}
			case "script":
				if scriptDepth > 0 {
					scriptDepth--
				}
			case "title":
				if titleDepth > 0 {
					titleDepth--
				}
			default:
				if !inHead && styleDepth+scriptDepth+titleDepth == 0 {
					if preserveParagraphs && tag == "a" {
						flushAnchor()
					}
					if tag == "pre" && out.preDepth > 0 {
						out.preDepth--
					}
					out.noteTagBoundary(tag)
				}
			}

		case html.SelfClosingTagToken:
			if styleDepth+scriptDepth+titleDepth == 0 {
				tn, _ := z.TagName()
				tag := string(tn)
				if inHead && !isHeadMetadataTag(tag) {
					inHead = false
				}
				if !inHead {
					out.noteTagBoundary(tag)
				}
			}

		case html.TextToken:
			if styleDepth+scriptDepth+titleDepth > 0 {
				continue
			}
			data := z.Token().Data
			if inHead {
				if strings.TrimSpace(data) == "" {
					continue
				}
				inHead = false
			}
			if preserveParagraphs && anchorHref != "" && anchorText.Len() < 4096 {
				anchorText.WriteString(data)
			}
			out.writeText(data)
		}
	}

	return out.String()
}

func extractAnchorHTTPSHref(z *html.Tokenizer) string {
	for {
		key, val, more := z.TagAttr()
		if string(key) == "href" {
			if href := safeHTTPSHref(string(val)); href != "" {
				return href
			}
		}
		if !more {
			return ""
		}
	}
}

func isUnsafeHrefRune(r rune) bool {
	if r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return true
	}
	switch {
	case r == 0x061c,
		r == 0x200e || r == 0x200f,
		r >= 0x202a && r <= 0x202e,
		r >= 0x2066 && r <= 0x2069:
		return true
	default:
		return false
	}
}

func safeHTTPSHref(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 {
		return ""
	}
	for _, r := range trimmed {
		if isUnsafeHrefRune(r) {
			return ""
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Opaque != "" || u.User != nil {
		return ""
	}
	return trimmed
}

func isHeadMetadataTag(tag string) bool {
	switch tag {
	case "base", "basefont", "bgsound", "link", "meta":
		return true
	default:
		return false
	}
}

type textBreakLevel uint8

const (
	breakNone textBreakLevel = iota
	breakSpace
	breakLine
	breakParagraph
)

type runeCappedTextBuilder struct {
	buf                strings.Builder
	runes              int
	maxRunes           int
	pendingBreak       textBreakLevel
	preDepth           int
	preserveParagraphs bool
	hasContent         bool
	done               bool
}

func (b *runeCappedTextBuilder) raiseBreak(lvl textBreakLevel) {
	if lvl > b.pendingBreak {
		b.pendingBreak = lvl
	}
}

func (b *runeCappedTextBuilder) breakString() (string, int) {
	switch b.pendingBreak {
	case breakSpace:
		return " ", 1
	case breakLine:
		return "\n", 1
	case breakParagraph:
		return "\n\n", 2
	default:
		return "", 0
	}
}

func (b *runeCappedTextBuilder) noteTagBoundary(tag string) {
	if !b.hasContent {
		return
	}
	if b.preserveParagraphs {
		switch tag {
		case "p", "div", "ul", "ol", "table", "blockquote", "pre", "hr",
			"h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "header", "footer":
			b.raiseBreak(breakParagraph)
		case "br", "li", "tr":
			b.raiseBreak(breakLine)
		case "td", "th":
			b.raiseBreak(breakSpace)
		}
		return
	}
	switch tag {
	case "br", "p", "div", "li", "tr", "ul", "ol", "table", "blockquote", "pre", "hr",
		"h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "header", "footer":
		b.raiseBreak(breakLine)
	case "td", "th":
		b.raiseBreak(breakSpace)
	}
}

func (b *runeCappedTextBuilder) writeText(text string) {
	for _, r := range text {
		if r == 0 || !utf8.ValidRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !b.hasContent {
				continue
			}
			if (r == '\n' || r == '\r') && (!b.preserveParagraphs || b.preDepth > 0) {
				b.raiseBreak(breakLine)
			} else {
				b.raiseBreak(breakSpace)
			}
			continue
		}

		if b.pendingBreak != breakNone {
			sep, sepRunes := b.breakString()
			if b.runes+sepRunes+1 > b.maxRunes {
				b.done = true
				return
			}
			b.buf.WriteString(sep)
			b.runes += sepRunes
			b.pendingBreak = breakNone
		} else if b.runes >= b.maxRunes {
			b.done = true
			return
		}

		b.buf.WriteRune(r)
		b.runes++
		b.hasContent = true
		if b.runes >= b.maxRunes {
			b.done = true
			return
		}
	}
}

func (b *runeCappedTextBuilder) String() string {
	return b.buf.String()
}

func (c *Client) GetWebLink(ctx context.Context, mailboxID, messageID string) (string, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return "", err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return "", err
	}

	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg + "?$select=id,webLink")
	var resp struct {
		ID      string `json:"id"`
		WebLink string `json:"webLink"`
	}
	if err := c.doJSON(ctx, mailboxID, http.MethodGet, reqURL, nil, &resp); err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.WebLink), nil
}

func (c *Client) FindByInternetMessageID(ctx context.Context, mailboxID, internetMessageID string) ([]MessageSummary, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return nil, err
	}

	trimmedMsgID := strings.TrimSpace(internetMessageID)
	if trimmedMsgID == "" {
		return nil, errors.New("graph: internetMessageID is required")
	}
	for _, r := range trimmedMsgID {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("graph: internetMessageID contains control character")
		}
	}

	// Escape single quotes per OData v4 rules and percent-encode spaces as %20 so Graph never sees literal control/space chars.
	odataEscaped := strings.ReplaceAll(trimmedMsgID, "'", "''")
	filterExpr := "internetMessageId eq '" + odataEscaped + "'"
	encodedFilter := strings.ReplaceAll(url.QueryEscape(filterExpr), "+", "%20")

	nextURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages?$filter=" + encodedFilter + "&$select=" + DeltaSelectFields)
	var matches []MessageSummary

	for page := 0; page < maxPaginationPages; page++ {
		var resp struct {
			Value    []MessageSummary `json:"value"`
			NextLink string           `json:"@odata.nextLink"`
		}
		if err := c.doJSON(ctx, mailboxID, http.MethodGet, nextURL, nil, &resp); err != nil {
			return nil, err
		}
		matches = append(matches, resp.Value...)
		if strings.TrimSpace(resp.NextLink) == "" {
			return matches, nil
		}
		if _, err := c.validateGraphURL(resp.NextLink); err != nil {
			return nil, err
		}
		nextURL = resp.NextLink
	}

	return nil, fmt.Errorf("graph: FindByInternetMessageID exceeded %d pagination pages", maxPaginationPages)
}

func (c *Client) MoveMessage(ctx context.Context, mailboxID, messageID, destinationFolderID string) (MoveResult, error) {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return MoveResult{}, err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return MoveResult{}, err
	}
	dest := strings.TrimSpace(destinationFolderID)
	if dest == "" {
		return MoveResult{}, errors.New("graph: destinationFolderID is required")
	}
	for _, r := range dest {
		if r < 0x20 || r == 0x7f {
			return MoveResult{}, errors.New("graph: destinationFolderID contains control character")
		}
	}

	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg + "/move")
	payload := struct {
		DestinationID string `json:"destinationId"`
	}{
		DestinationID: dest,
	}
	var moved struct {
		ID      string `json:"id"`
		WebLink string `json:"webLink"`
	}
	if err := c.doJSONNoAmbiguousRetry(ctx, mailboxID, http.MethodPost, reqURL, payload, &moved); err != nil {
		return MoveResult{}, err
	}
	newID := strings.TrimSpace(moved.ID)
	if newID == "" {
		return MoveResult{}, errors.New("graph: MoveMessage response missing new message id")
	}
	return MoveResult{ID: newID, WebLink: strings.TrimSpace(moved.WebLink)}, nil
}

type patchMessageWirePayload struct {
	IsRead     *bool         `json:"isRead,omitempty"`
	Flag       *FollowupFlag `json:"flag,omitempty"`
	Categories *[]string     `json:"categories,omitempty"`
}

func (c *Client) PatchMessage(ctx context.Context, mailboxID, messageID string, patch MessagePatch) error {
	escapedMailbox, err := requirePathSegment("mailboxID", mailboxID)
	if err != nil {
		return err
	}
	escapedMsg, err := requirePathSegment("messageID", messageID)
	if err != nil {
		return err
	}

	hasCategoryMutations := len(patch.AddCategories) > 0 || len(patch.RemoveCategories) > 0
	if patch.IsRead == nil && patch.FlagStatus == nil && !hasCategoryMutations {
		return nil
	}

	var baseWire patchMessageWirePayload
	baseWire.IsRead = patch.IsRead

	if patch.FlagStatus != nil {
		fs := strings.TrimSpace(*patch.FlagStatus)
		if fs == "" {
			return errors.New("graph: FlagStatus cannot be empty when set")
		}
		baseWire.Flag = &FollowupFlag{FlagStatus: fs}
	}

	reqURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg)
	if !hasCategoryMutations {
		return c.doJSON(ctx, mailboxID, http.MethodPatch, reqURL, baseWire, nil)
	}

	catURL := c.endpointURL("/v1.0/users/" + escapedMailbox + "/messages/" + escapedMsg + "?$select=id,categories")
	for attempt := 0; attempt <= maxCategoryPatchRetries; attempt++ {
		var base []string
		var etag string
		if attempt == 0 && patch.ExistingCategories != nil {
			base = patch.ExistingCategories
			etag = strings.TrimSpace(patch.ETag)
		} else {
			var current struct {
				ETag       string   `json:"@odata.etag"`
				Categories []string `json:"categories"`
			}
			if err := c.doJSON(ctx, mailboxID, http.MethodGet, catURL, nil, &current); err != nil {
				return err
			}
			base = current.Categories
			etag = strings.TrimSpace(current.ETag)
		}

		wire := baseWire
		merged := MergeCategories(base, patch.AddCategories, patch.RemoveCategories)
		wire.Categories = &merged

		var headers http.Header
		if etag != "" {
			headers = http.Header{"If-Match": []string{etag}}
		}
		err := c.doJSONWithHeaders(ctx, mailboxID, http.MethodPatch, reqURL, headers, wire, nil)
		if err == nil {
			return nil
		}
		if isPreconditionFailed(err) && attempt < maxCategoryPatchRetries {
			continue
		}
		return err
	}

	return nil
}

func isPreconditionFailed(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.Status == http.StatusPreconditionFailed
}

func MergeCategories(existing, add, remove []string) []string {
	removed := make(map[string]bool, len(remove))
	for _, r := range remove {
		k := strings.ToLower(strings.TrimSpace(r))
		if k != "" {
			removed[k] = true
		}
	}

	seen := make(map[string]bool, len(existing)+len(add))
	out := make([]string, 0, len(existing)+len(add))

	for _, c := range existing {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if removed[key] || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}

	for _, c := range add {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if removed[key] || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}

	return out
}
