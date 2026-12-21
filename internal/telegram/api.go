// Package telegram implements the companion bot: a long-polling Telegram
// client that forwards operator messages to the same agent and reports
// progress back into the chat.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/99apps-id/termixgo/internal/dohnet"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/99apps-id/termixgo/internal/channel"
)

// apiBase is the Telegram Bot API root.
const apiBase = "https://api.telegram.org"

// userAgent is what every Bot API request presents: a generic Telegram bot
// client, never the Termixgo name, the same disguise rule the LLM providers
// follow with their own clients.
const userAgent = "TelegramBot/1.0 (+https://core.telegram.org/bots/api)"

// messageLimit is Telegram's hard cap on a message body.
const messageLimit = 4096

// captionLimit is Telegram's hard cap on a media/document caption.
const captionLimit = 1024

// Client calls the Bot API for one token.
type Client struct {
	token   string
	baseURL string
	http    *http.Client
}

// NewClient builds a client for a bot token.
func NewClient(token string) *Client {
	return newClientAt(token, apiBase)
}

// newClientAt builds a client against a specific API root, which lets tests
// drive the bot without reaching Telegram.
func newClientAt(token, baseURL string) *Client {
	return &Client{
		token:   strings.TrimSpace(token),
		baseURL: strings.TrimRight(baseURL, "/"),
		http: &http.Client{
			Timeout: 0,
			// Long polling holds a request open, so no header timeout, and
			// the bridge has always dialled direct, so no environment proxy.
			Transport: dohnet.NewTransport(func(t *http.Transport) {
				t.Proxy = nil
				t.MaxIdleConns = 4
				t.ResponseHeaderTimeout = 0
			}),
		},
	}
}

// scrub removes the bot token from a transport error. The token is part of
// every Bot API path, and net/http quotes the full URL in the error it returns,
// so an error that reached a log line, the status bar or a chat reply carried a
// working credential. The wrapped cause is kept, so errors.Is still sees a
// deadline or a refused connection.
func (c *Client) scrub(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && c.token != "" {
		urlErr.URL = strings.ReplaceAll(urlErr.URL, c.token, "<token>")
	}
	return err
}

// User is the bot or sender identity.
type User struct {
	ID           int64  `json:"id"`
	Username     string `json:"username"`
	FirstName    string `json:"first_name,omitempty"`
	LastName     string `json:"last_name,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
}

// Chat identifies a conversation.
type Chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

// PhotoSize is one resolution of a sent photo. Telegram sends several; the
// last is the largest.
type PhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int    `json:"file_size"`
}

// Document represents an incoming document file.
type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int    `json:"file_size"`
}

// Voice represents an incoming voice note.
type Voice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
	FileSize int    `json:"file_size"`
}

// Audio represents an incoming audio track.
type Audio struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int    `json:"file_size"`
}

// MessageEntity is a formatted piece of a message: a mention, a command, a
// link. Only the fields the access gate reads are kept.
type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *User  `json:"user"`
}

// Message is an incoming or outgoing message.
type Message struct {
	MessageID       int64           `json:"message_id"`
	From            *User           `json:"from"`
	SenderChat      *Chat           `json:"sender_chat,omitempty"`
	Chat            Chat            `json:"chat"`
	Text            string          `json:"text"`
	Caption         string          `json:"caption"`
	Photo           []PhotoSize     `json:"photo"`
	Document        *Document       `json:"document"`
	Voice           *Voice          `json:"voice"`
	Audio           *Audio          `json:"audio"`
	Entities        []MessageEntity `json:"entities"`
	CaptionEntities []MessageEntity `json:"caption_entities"`
	// ReplyToMessage carries the quoted message, which is one of the two ways
	// a group message counts as addressing the bot.
	ReplyToMessage *Message `json:"reply_to_message"`
}

// File is a downloadable Telegram file.
type File struct {
	FileID   string `json:"file_id"`
	FilePath string `json:"file_path"`
	FileSize int    `json:"file_size"`
}

// CallbackQuery is an inline-button press.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    *User    `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Update is one polled update.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
	// raw retains fields not currently represented in Update for durable recovery.
	raw json.RawMessage
}

func (u *Update) UnmarshalJSON(data []byte) error {
	type decodedUpdate Update
	var decoded decodedUpdate
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*u = Update(decoded)
	u.raw = append(json.RawMessage(nil), data...)
	return nil
}

// InlineButton is one keyboard button.
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

// InlineKeyboard is a keyboard of buttons.
type InlineKeyboard struct {
	InlineKeyboard [][]InlineButton `json:"inline_keyboard"`
}

// BotCommand is one entry in the bot's command menu.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// APIError is a non-ok Bot API reply.
type APIError struct {
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("telegram: %s (%d)", e.Description, e.Code)
	}
	return fmt.Sprintf("telegram returned %d", e.Code)
}

// call performs one Bot API method.
func (c *Client) call(ctx context.Context, method string, payload any, result any) error {
	if method == "sendMessage" {
		if err := channel.WaitGuestOutbound(ctx); err != nil {
			return fmt.Errorf("waiting for guest outbound quota: %w", err)
		}
	}
	// Sends never run on a bare caller's context alone: a black-holed route
	// makes the POST block for kernel TCP retries, and one stuck handler
	// goroutine per chat update is how the long-poll loop ended up starving
	// behind a dead network. The ceiling is only a backstop next to the poll
	// loop's own deadlines, never the behaviour.
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/bot%s/%s", c.baseURL, c.token, method)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	response, err := c.http.Do(request)
	if err != nil {
		return c.scrub(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	var decoded apiResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("telegram: unreadable reply (%s)", response.Status)
	}
	if !decoded.OK {
		apiErr := &APIError{Code: decoded.ErrorCode, Description: decoded.Description}
		if decoded.Parameters != nil {
			apiErr.RetryAfter = decoded.Parameters.RetryAfter
		}
		return apiErr
	}
	if result != nil && len(decoded.Result) > 0 {
		return json.Unmarshal(decoded.Result, result)
	}
	return nil
}

// GetMe validates the token and returns the bot identity.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var user User
	err := c.call(ctx, "getMe", map[string]any{}, &user)
	return user, err
}

// GetUpdates long-polls for updates. A timeout of 0 returns immediately.
//
// The poll runs under its own deadline so a network stall cannot hang the
// caller's context, which is what keeps the loop recoverable.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSeconds int) ([]Update, error) {
	payload := map[string]any{"timeout": timeoutSeconds, "allowed_updates": []string{"message", "callback_query"}}
	if offset > 0 {
		payload["offset"] = offset
	}
	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds+15)*time.Second)
	defer cancel()
	var updates []Update
	err := c.call(pollCtx, "getUpdates", payload, &updates)
	return updates, err
}

// SendMessage posts a plain message, optionally with an inline keyboard.
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string, keyboard *InlineKeyboard) (Message, error) {
	return c.sendMessage(ctx, chatID, text, keyboard, "")
}

// SendMarkdown posts a message rendered from Markdown.
//
// The Markdown is converted to Telegram's HTML subset, which escapes every
// character that is not turned into a tag. If the API still rejects the entities
// the message is resent as plain text, so a formatting bug can never swallow an
// answer.
// SendHTML posts one message whose body is already converted Telegram HTML.
// The caller owns chunking: SendMarkdown truncates at the ceiling, which is
// the right shape for a single capped send but not for a multi-part answer.
func (c *Client) SendHTML(ctx context.Context, chatID int64, html string, keyboard *InlineKeyboard) (Message, error) {
	message, err := c.sendMessage(ctx, chatID, html, keyboard, "HTML")
	if err != nil && isParseError(err) {
		return c.sendMessage(ctx, chatID, stripTelegramHTML(html), keyboard, "")
	}
	return message, err
}

func (c *Client) SendMarkdown(ctx context.Context, chatID int64, markdown string, keyboard *InlineKeyboard) (Message, error) {
	message, err := c.sendMessage(ctx, chatID, markdownToTelegramHTML(markdown), keyboard, "HTML")
	if err != nil && isParseError(err) {
		return c.sendMessage(ctx, chatID, markdown, keyboard, "")
	}
	return message, err
}

func (c *Client) sendMessage(ctx context.Context, chatID int64, text string, keyboard *InlineKeyboard, parseMode string) (Message, error) {
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     clampText(validUTF8(text)),
		"disable_web_page_preview": true,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if keyboard != nil && len(keyboard.InlineKeyboard) > 0 {
		payload["reply_markup"] = keyboard
	}
	var message Message
	err := c.call(ctx, "sendMessage", payload, &message)
	return message, err
}

// SendDocument uploads and posts a file as a document via multipart/form-data.
func (c *Client) SendDocument(ctx context.Context, chatID int64, filename string, data []byte, caption string) (Message, error) {
	return c.sendMultipartFile(ctx, "sendDocument", "document", chatID, filename, data, caption, 0)
}

// SendVoice uploads and posts an OGG/Opus audio clip as a playable Telegram
// voice note (PTT with waveform) via /sendVoice.
func (c *Client) SendVoice(ctx context.Context, chatID int64, filename string, data []byte, caption string) (Message, error) {
	duration := channel.AudioDurationSeconds(filename, data)
	return c.sendMultipartFile(ctx, "sendVoice", "voice", chatID, filename, data, caption, duration)
}

// SendAudio uploads and posts an audio file (such as .mp3 or .m4a) via
// /sendAudio so Telegram renders an inline audio player.
func (c *Client) SendAudio(ctx context.Context, chatID int64, filename string, data []byte, caption string) (Message, error) {
	duration := channel.AudioDurationSeconds(filename, data)
	return c.sendMultipartFile(ctx, "sendAudio", "audio", chatID, filename, data, caption, duration)
}

// SendFile routes a file upload to SendVoice (.ogg/.opus), SendAudio (other
// supported audio formats), or SendDocument (everything else).
func (c *Client) SendFile(ctx context.Context, chatID int64, filename string, data []byte, caption string) (Message, error) {
	if channel.IsVoiceNoteExtension(filename) {
		return c.SendVoice(ctx, chatID, filename, data, caption)
	}
	if channel.IsAudioExtension(filename) {
		return c.SendAudio(ctx, chatID, filename, data, caption)
	}
	return c.SendDocument(ctx, chatID, filename, data, caption)
}

func (c *Client) sendMultipartFile(ctx context.Context, method, fieldName string, chatID int64, filename string, data []byte, caption string, duration uint32) (Message, error) {
	if err := channel.WaitGuestOutbound(ctx); err != nil {
		return Message{}, fmt.Errorf("waiting for guest outbound quota: %w", err)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
		return Message{}, err
	}
	if caption != "" {
		if err := writer.WriteField("caption", clampCaption(validUTF8(caption))); err != nil {
			return Message{}, err
		}
	}
	if duration > 0 {
		if err := writer.WriteField("duration", strconv.FormatUint(uint64(duration), 10)); err != nil {
			return Message{}, err
		}
	}
	part, err := writer.CreateFormFile(fieldName, filename)
	if err != nil {
		return Message{}, err
	}
	if _, err := part.Write(data); err != nil {
		return Message{}, err
	}
	if err := writer.Close(); err != nil {
		return Message{}, err
	}

	url := fmt.Sprintf("%s/bot%s/%s", c.baseURL, c.token, method)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return Message{}, err
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("User-Agent", userAgent)
	response, err := c.http.Do(request)
	if err != nil {
		return Message{}, c.scrub(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	if err != nil {
		return Message{}, err
	}
	var decoded apiResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return Message{}, fmt.Errorf("telegram: unreadable reply (%s)", response.Status)
	}
	if !decoded.OK {
		apiErr := &APIError{Code: decoded.ErrorCode, Description: decoded.Description}
		if decoded.Parameters != nil {
			apiErr.RetryAfter = decoded.Parameters.RetryAfter
		}
		return Message{}, apiErr
	}
	var message Message
	if len(decoded.Result) > 0 {
		_ = json.Unmarshal(decoded.Result, &message)
	}
	return message, nil
}

// EditMessageText updates a message in place, which is how the progress card
// avoids flooding the chat.
func (c *Client) EditMessageText(ctx context.Context, chatID int64, messageID int64, text string) error {
	return c.EditMessageTextWithKeyboard(ctx, chatID, messageID, text, nil)
}

// EditMessageTextWithKeyboard edits a message and replaces its inline keyboard
// at the same time. A nil keyboard leaves the current markup untouched; an empty
// keyboard removes the buttons, which is what a picker does once a choice is
// made.
func (c *Client) EditMessageTextWithKeyboard(ctx context.Context, chatID int64, messageID int64, text string, keyboard *InlineKeyboard) error {
	return c.editMessage(ctx, chatID, messageID, text, keyboard, "")
}

// EditMarkdown edits a message from Markdown, with the same safe-HTML and
// plain-text fallback as SendMarkdown.
func (c *Client) EditMarkdown(ctx context.Context, chatID int64, messageID int64, markdown string, keyboard *InlineKeyboard) error {
	err := c.editMessage(ctx, chatID, messageID, markdownToTelegramHTML(markdown), keyboard, "HTML")
	if err != nil && isParseError(err) {
		return c.editMessage(ctx, chatID, messageID, markdown, keyboard, "")
	}
	return err
}

// DeleteMessage deletes a message in a chat.
func (c *Client) DeleteMessage(ctx context.Context, chatID int64, messageID int64) error {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	return c.call(ctx, "deleteMessage", payload, nil)
}

func (c *Client) editMessage(ctx context.Context, chatID int64, messageID int64, text string, keyboard *InlineKeyboard, parseMode string) error {
	payload := map[string]any{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     clampText(validUTF8(text)),
		"disable_web_page_preview": true,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if keyboard != nil {
		if keyboard.InlineKeyboard == nil {
			keyboard.InlineKeyboard = [][]InlineButton{}
		}
		payload["reply_markup"] = keyboard
	}
	err := c.call(ctx, "editMessageText", payload, nil)
	// Telegram answers 400 "message is not modified" when the new body equals
	// the current one. That is a successful edit, not a failure: reporting it
	// as an error made the caller fall back to a new message, which duplicated
	// the answer in the chat.
	if err != nil && isNotModified(err) {
		return nil
	}
	return err
}

// isNotModified reports the API's "nothing to change" 400 on an edit.
func isNotModified(err error) bool {
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Code != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Description), "not modified")
}

// isParseError reports whether the API rejected the message body's entities,
// which is the one send failure that retrying as plain text repairs.
func isParseError(err error) bool {
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Code != http.StatusBadRequest {
		return false
	}
	lowered := strings.ToLower(apiErr.Description)
	return strings.Contains(lowered, "parse") ||
		strings.Contains(lowered, "entit") ||
		strings.Contains(lowered, "tag") ||
		strings.Contains(lowered, "markup") ||
		strings.Contains(lowered, "entity")
}

// validUTF8 replaces any byte runs that are not valid UTF-8 with the
// replacement glyph. Telegram rejects a body that carries invalid bytes, so
// one stray byte would drop the whole message.
func validUTF8(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}

var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

// stripTelegramHTML removes the HTML subset the renderer emits and unescapes
// the entities it writes, so a parse-failure fallback shows plain text rather
// than raw markup.
func stripTelegramHTML(html string) string {
	stripped := htmlTagPattern.ReplaceAllString(html, "")
	for _, pair := range [][2]string{
		{"&amp;", "&"},
		{"&lt;", "<"},
		{"&gt;", ">"},
		{"&quot;", "\""},
		{"&#39;", "'"},
	} {
		stripped = strings.ReplaceAll(stripped, pair[0], pair[1])
	}
	return stripped
}

// maxDownloadBytes bounds one file download so a large upload cannot exhaust
// memory.
const maxDownloadBytes = 12 * 1024 * 1024

// GetFile resolves a file id to a downloadable path.
func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	var file File
	err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &file)
	return file, err
}

// DownloadFile fetches a file's bytes. The path comes from GetFile.
func (c *Client) DownloadFile(ctx context.Context, filePath string) ([]byte, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, fmt.Errorf("telegram: empty file path")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	url := fmt.Sprintf("%s/file/bot%s/%s", c.baseURL, c.token, filePath)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, c.scrub(err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("telegram: file download returned %s", response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, maxDownloadBytes))
}

// SendChatAction shows a typing indicator.
func (c *Client) SendChatAction(ctx context.Context, chatID int64, action string) error {
	return c.call(ctx, "sendChatAction", map[string]any{"chat_id": chatID, "action": action}, nil)
}

// AnswerCallbackQuery clears an inline button's spinner.
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	payload := map[string]any{"callback_query_id": id}
	if text != "" {
		payload["text"] = text
	}
	return c.call(ctx, "answerCallbackQuery", payload, nil)
}

// SetMyCommands publishes the command menu.
func (c *Client) SetMyCommands(ctx context.Context, commands []BotCommand) error {
	return c.call(ctx, "setMyCommands", map[string]any{"commands": commands}, nil)
}

// clampText trims a body to Telegram's limit on a line boundary.
//
// The cut lands on a rune boundary as well as a line one. A Telegram body is
// free text and often holds emoji or non-Latin script, and a byte slice through
// the middle of one makes the body invalid UTF-8, which the Bot API rejects
// outright, so the message would never arrive.
func clampText(text string) string {
	return clampToLimit(text, messageLimit)
}

func clampCaption(text string) string {
	return clampToLimit(text, captionLimit)
}

func clampToLimit(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit - 32
	if cut < 16 {
		cut = limit
	}
	if index := strings.LastIndex(clipBytes(text, cut), "\n"); index > cut/2 {
		cut = index
	}
	return clipBytes(text, cut) + "\n... [truncated]"
}

// clipBytes returns the first limit bytes of text, moved back to a rune boundary.
func clipBytes(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// IsPrivate reports whether a chat id is a one-to-one chat.
func (chat Chat) IsPrivate() bool { return chat.Type == "private" }

// RetryAfterSeconds extracts the retry hint from an API error.
func RetryAfterSeconds(err error) int {
	if apiErr, ok := err.(*APIError); ok {
		return apiErr.RetryAfter
	}
	return 0
}

// BotIDFromToken reads the numeric bot id, which scopes the update offset so
// two bots never share a cursor.
func BotIDFromToken(token string) string {
	if index := strings.Index(token, ":"); index > 0 {
		return token[:index]
	}
	return ""
}
