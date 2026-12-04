package agent

import (
	"context"
	"os"
	"strings"

	"github.com/99apps-id/termixgo/internal/channel"
)

// ChannelSendRequest describes a message and/or file attachment to deliver to a
// messaging channel (Telegram or WhatsApp).
type ChannelSendRequest struct {
	Channel   string
	Account   string
	Recipient string
	Message   string
	FilePath  string
}

type sendChannelTool struct{}

func (t *sendChannelTool) Name() string { return "send_channel" }

func (t *sendChannelTool) Aliases() []string {
	return []string{
		"send_file", "send_document",
		"send_channel_file", "send_channel_message",
		"send_telegram", "send_whatsapp",
		"telegram_send_document", "telegram_send_message",
		"whatsapp_send_document", "whatsapp_send_message",
	}
}

func (t *sendChannelTool) Mutating() bool { return false }

func (t *sendChannelTool) Risk() Risk { return RiskNetwork }

func (t *sendChannelTool) Label(a map[string]any) string {
	ch := strings.TrimSpace(argString(a, "channel"))
	if ch == "" {
		ch = "channel"
	}
	if fp := strings.TrimSpace(argString(a, "file_path")); fp != "" {
		return "Sending " + Shorten(fp, 32) + " to " + ch
	}
	return "Sending message to " + ch
}

func (t *sendChannelTool) DoneLabel(a map[string]any) string {
	ch := strings.TrimSpace(argString(a, "channel"))
	if ch == "" {
		ch = "channel"
	}
	if fp := strings.TrimSpace(argString(a, "file_path")); fp != "" {
		return "Sent " + Shorten(fp, 32) + " to " + ch
	}
	return "Sent message to " + ch
}

func (t *sendChannelTool) Description() string {
	return "Send a file attachment (such as a document or image from the workspace or .termixgo/uploads/) and/or a text message to Telegram or WhatsApp."
}

func (t *sendChannelTool) Schema() map[string]any {
	return object(map[string]any{
		"channel":   strProp("Target messaging channel: 'telegram' or 'whatsapp'. When invoked inside a Telegram or WhatsApp chat, defaults to the current channel."),
		"file_path": strProp("Workspace-relative or absolute file path to send as an attachment (e.g. '.termixgo/uploads/file.pdf' or 'report.xlsx'). Also accepts 'path' or 'file'."),
		"message":   strProp("Optional text message or caption to include with the attachment, or standalone message when file_path is omitted. Also accepts 'caption' or 'text'."),
		"recipient": strProp("Optional target chat ID, phone number, or WhatsApp JID. Defaults to the current chat for guests or the configured owner/admin chat."),
		"account":   strProp("Optional channel account name. Defaults to the current caller account or 'default'."),
	})
}

// channelFilePath reads the attachment path under any of its accepted names.
func channelFilePath(args map[string]any) string {
	for _, key := range []string{"file_path", "path", "file", "document"} {
		if value := strings.TrimSpace(argString(args, key)); value != "" {
			return value
		}
	}
	return ""
}

// NeedsApprovalForCall gates the two sends that can leak data: a file from
// outside the workspace, and a message to a recipient other than the chat the
// request came from. A plain reply to the caller or the owner runs freely.
func (t *sendChannelTool) NeedsApprovalForCall(env *Env, args map[string]any) bool {
	if env == nil {
		return true
	}
	if filePath := channelFilePath(args); filePath != "" {
		if checkWorkspacePath(env, resolvePath(env, filePath)) != nil {
			return true
		}
	}
	if env.Guest {
		// A guest is pinned to their own chat in Run.
		return false
	}
	recipient := channel.CanonicalID(strings.TrimSpace(argString(args, "recipient")))
	return recipient != "" && recipient != channel.CanonicalID(env.CallerChatID)
}

func (t *sendChannelTool) Run(ctx context.Context, env *Env, args map[string]any) (Result, error) {
	if env == nil {
		return Result{Output: "no environment available", IsError: true}, nil
	}
	filePath := channelFilePath(args)
	if env.Guest && filePath != "" {
		if err := checkWorkspacePath(env, resolvePath(env, filePath)); err != nil {
			return Result{Output: "guests may only receive files from the workspace", IsError: true}, nil
		}
	}
	message := strings.TrimSpace(argString(args, "message"))
	if message == "" {
		message = strings.TrimSpace(argString(args, "caption"))
	}
	if message == "" {
		message = strings.TrimSpace(argString(args, "text"))
	}
	req := ChannelSendRequest{
		Channel:   strings.TrimSpace(argString(args, "channel")),
		Account:   strings.TrimSpace(argString(args, "account")),
		Recipient: strings.TrimSpace(argString(args, "recipient")),
		Message:   message,
		FilePath:  filePath,
	}
	if req.Channel == "" && env.CallerChannel != "" {
		req.Channel = strings.ToLower(env.CallerChannel)
	}
	if req.Account == "" && env.CallerAccount != "" {
		req.Account = env.CallerAccount
	}
	if env.Guest {
		if env.CallerChatID == "" || env.CallerChannel == "" || env.CallerAccount == "" {
			return Result{Output: "sending to messaging channels is restricted to the operator", IsError: true}, nil
		}
		cleanRecip := channel.CanonicalID(req.Recipient)
		cleanCaller := channel.CanonicalID(env.CallerChatID)
		if (cleanRecip != "" && cleanRecip != cleanCaller) || !strings.EqualFold(req.Channel, env.CallerChannel) || req.Account != env.CallerAccount {
			return Result{Output: "guests may only receive files in their own chat", IsError: true}, nil
		}
		req.Recipient = env.CallerChatID
		req.Channel = strings.ToLower(env.CallerChannel)
		req.Account = env.CallerAccount
	} else if req.Recipient == "" && env.CallerChatID != "" {
		req.Recipient = env.CallerChatID
	}
	if env.SendChannel == nil {
		return Result{Output: "channel delivery is not available in this environment", IsError: true}, nil
	}
	if req.Channel == "" {
		return Result{Output: "channel is required ('telegram' or 'whatsapp')", IsError: true}, nil
	}
	if req.FilePath == "" && req.Message == "" {
		return Result{Output: "provide at least one of file_path or message", IsError: true}, nil
	}
	summary, err := env.SendChannel(ctx, req)
	if err != nil {
		return Result{Output: err.Error(), IsError: true}, nil
	}
	return Result{Output: summary}, nil
}

type listChannelChatsTool struct{}

func (t *listChannelChatsTool) Name() string { return "list_channel_chats" }

func (t *listChannelChatsTool) Aliases() []string {
	return []string{
		"channel_chats", "list_chats", "list_channel_contacts",
		"whatsapp_chats", "telegram_chats",
	}
}

func (t *listChannelChatsTool) Mutating() bool { return false }

func (t *listChannelChatsTool) Risk() Risk { return RiskEdit }

func (t *listChannelChatsTool) Label(a map[string]any) string {
	if ch := strings.TrimSpace(argString(a, "channel")); ch != "" {
		return "Listing " + ch + " chats"
	}
	return "Listing channel chats"
}

func (t *listChannelChatsTool) DoneLabel(a map[string]any) string {
	if ch := strings.TrimSpace(argString(a, "channel")); ch != "" {
		return "Listed " + ch + " chats"
	}
	return "Listed channel chats"
}

func (t *listChannelChatsTool) Description() string {
	return "List Telegram and WhatsApp chats (admin, guest/other numbers, groups, and pending pairing requests) with phone numbers, sender IDs, alternate IDs, names, session IDs, turn counts, and last message previews."
}

func (t *listChannelChatsTool) Schema() map[string]any {
	return object(map[string]any{
		"channel":    strProp("Optional channel filter: 'telegram' or 'whatsapp'. Omit for all channels."),
		"account":    strProp("Optional channel account name filter (e.g. 'default' or 'sales')."),
		"role":       strProp("Optional role filter: 'all' (default), 'admin', 'guest', or 'pending'."),
		"query":      strProp("Optional search filter matching phone number, sender ID, chat ID, name, username, or message preview."),
		"limit":      intProp("Maximum chats to list, 1 to 200. Defaults to 50."),
		"all_agents": boolProp("When true, scan channel chats across all configured agents instead of only the active agent. Defaults to false."),
	})
}

func (t *listChannelChatsTool) Run(ctx context.Context, env *Env, args map[string]any) (Result, error) {
	if env == nil {
		return Result{Output: "no environment available", IsError: true}, nil
	}
	if env.Guest {
		return Result{Output: "listing other channel chats is restricted to the operator", IsError: true}, nil
	}
	req := ChannelChatListRequest{
		Channel:   strings.TrimSpace(argString(args, "channel")),
		Account:   strings.TrimSpace(argString(args, "account")),
		Role:      strings.TrimSpace(argString(args, "role")),
		Query:     strings.TrimSpace(argString(args, "query", "search", "q")),
		Limit:     argInt(args, "limit", 50, 1, 200),
		AllAgents: argBool(args, "all_agents", false),
	}
	if env.ListChannelChats != nil {
		out, err := env.ListChannelChats(ctx, req)
		if err != nil {
			return Result{Output: err.Error(), IsError: true}, nil
		}
		return Result{Output: out}, nil
	}
	dirs := fallbackAgentSessionsDirs(env)
	pairingPath, _ := channel.DefaultPairingPath()
	out, err := ListChannelChatsInDirs(dirs, pairingPath, req, nil)
	if err != nil {
		return Result{Output: err.Error(), IsError: true}, nil
	}
	return Result{Output: out}, nil
}

type readChannelHistoryTool struct{}

func (t *readChannelHistoryTool) Name() string { return "read_channel_history" }

func (t *readChannelHistoryTool) Aliases() []string {
	return []string{
		"channel_history", "read_chat_history", "get_chat_history",
		"whatsapp_history", "telegram_history",
	}
}

func (t *readChannelHistoryTool) Mutating() bool { return false }

func (t *readChannelHistoryTool) Risk() Risk { return RiskEdit }

func (t *readChannelHistoryTool) Label(a map[string]any) string {
	target := Shorten(argString(a, "target", "session_id", "chat_id", "sender_id", "phone", "number", "id", "query"), 30)
	if target != "" {
		return "Reading chat history " + target
	}
	return "Reading channel chat history"
}

func (t *readChannelHistoryTool) DoneLabel(a map[string]any) string {
	target := Shorten(argString(a, "target", "session_id", "chat_id", "sender_id", "phone", "number", "id", "query"), 30)
	if target != "" {
		return "Read chat history " + target
	}
	return "Read channel chat history"
}

func (t *readChannelHistoryTool) Description() string {
	return "Read the conversation history and peer identification (phone number, sender ID, alternate ID, chat ID, name, participants) of any Telegram or WhatsApp chat (admin, guest/other numbers, or group)."
}

func (t *readChannelHistoryTool) Schema() map[string]any {
	return object(map[string]any{
		"target":        strProp("Peer identifier to look up: session_id from list_channel_chats, phone number (e.g. '08123456789' or '628123456789'), WhatsApp JID, Telegram user/chat ID, or peer name. Also accepts 'session_id', 'chat_id', 'sender_id', 'phone', or 'number'."),
		"channel":       strProp("Optional channel filter: 'telegram' or 'whatsapp'."),
		"account":       strProp("Optional channel account name filter."),
		"search":        strProp("Optional keyword to filter messages inside this chat history."),
		"limit":         intProp("Maximum messages to return, 1 to 200. Defaults to 40 (most recent messages unless offset is provided)."),
		"offset":        intProp("Optional 0-based message offset from the beginning of the conversation."),
		"include_tools": boolProp("Include tool call names and tool outputs in the transcript. Defaults to false."),
		"all_agents":    boolProp("When true, search across all configured agents instead of only the active agent. Defaults to false."),
	})
}

func (t *readChannelHistoryTool) Run(ctx context.Context, env *Env, args map[string]any) (Result, error) {
	if env == nil {
		return Result{Output: "no environment available", IsError: true}, nil
	}
	if env.Guest {
		return Result{Output: "reading other channel chat histories is restricted to the operator", IsError: true}, nil
	}
	target := strings.TrimSpace(argString(args, "target", "session_id", "chat_id", "sender_id", "phone", "number", "id", "query"))
	if target == "" {
		return Result{Output: "target (session_id, phone number, chat_id, sender_id, or name) is required; call list_channel_chats first", IsError: true}, nil
	}
	_, hasOffset := args["offset"]
	req := ChannelHistoryRequest{
		Target:       target,
		Channel:      strings.TrimSpace(argString(args, "channel")),
		Account:      strings.TrimSpace(argString(args, "account")),
		Search:       strings.TrimSpace(argString(args, "search", "keyword")),
		Limit:        argInt(args, "limit", 40, 1, 200),
		Offset:       argInt(args, "offset", 0, 0, 100000),
		HasOffset:    hasOffset,
		IncludeTools: argBool(args, "include_tools", false),
		AllAgents:    argBool(args, "all_agents", false),
	}
	if env.ReadChannelHistory != nil {
		out, err := env.ReadChannelHistory(ctx, req)
		if err != nil {
			return Result{Output: err.Error(), IsError: true}, nil
		}
		return Result{Output: out}, nil
	}
	dirs := fallbackAgentSessionsDirs(env)
	out, err := ReadChannelHistoryInDirs(dirs, req, nil)
	if err != nil {
		return Result{Output: err.Error(), IsError: true}, nil
	}
	return Result{Output: out}, nil
}

func fallbackAgentSessionsDirs(env *Env) []AgentSessionsDir {
	var dirs []AgentSessionsDir
	if env != nil && strings.TrimSpace(env.AgentHome) != "" {
		dirs = append(dirs, AgentSessionsDir{
			Agent: env.AgentName,
			Dir:   strings.TrimSpace(env.AgentHome) + string(os.PathSeparator) + "sessions",
		})
	}
	if shared, err := sessionsDir(""); err == nil && shared != "" {
		dirs = append(dirs, AgentSessionsDir{Agent: "default", Dir: shared})
	}
	return dirs
}
