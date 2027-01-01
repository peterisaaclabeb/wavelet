package core

import "time"

// Chat is a chat in one account.
type Chat struct {
	Account       string     `json:"account"`
	Network       string     `json:"network"`
	JID           string     `json:"jid"`
	Name          string     `json:"name"`
	IsGroup       bool       `json:"is_group"`
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
}

// Message is a stored message. Its JSON is what the API and MCP return.
type Message struct {
	Account     string    `json:"account"`
	Network     string    `json:"network"`
	ChatJID     string    `json:"chat_jid"`
	ID          string    `json:"id"`
	Sender      string    `json:"sender"`
	SenderName  string    `json:"sender_name,omitempty"`
	FromMe      bool      `json:"from_me"`
	Timestamp   time.Time `json:"timestamp"`
	Kind        string    `json:"kind"`
	Text        string    `json:"text,omitempty"`
	MediaType   string    `json:"media_type,omitempty"`
	Mimetype    string    `json:"mimetype,omitempty"`
	FileName    string    `json:"file_name,omitempty"`
	FileLength  int64     `json:"file_length,omitempty"`
	AlbumParent string    `json:"album_parent,omitempty"`
	QuotedID    string    `json:"quoted_id,omitempty"`
	Forwarded   bool      `json:"forwarded,omitempty"`
	Edited      bool      `json:"edited,omitempty"`
	Deleted     bool      `json:"deleted,omitempty"`
	MediaPath   string    `json:"media_path,omitempty"`
	Transcript  string    `json:"transcript,omitempty"` // a voice note's text (see transcribe.go)
	Raw         []byte    `json:"-"`
}

// MessageQuery selects messages ("" fields mean any).
type MessageQuery struct {
	Account string // "" = all accounts
	Network string // "" = all networks
	Chat    string
	After   *time.Time
	Before  *time.Time
	Search  string
	Limit   int
	Newest  bool // newest first (default: oldest first)
}

// ChatQuery selects chats ("" fields mean any).
type ChatQuery struct {
	Account string // "" = every account
	Network string // "" = every network
	Search  string // in the name or chat ID
	Limit   int
}

// AccountStatus is one account as the API shows it.
type AccountStatus struct {
	Account    string `json:"account"`          // its name: the phone number ("new" while linking a WhatsApp QR code; "tg:…" on Telegram)
	Network    string `json:"network"`          // "whatsapp" or "telegram"
	Device     string `json:"device,omitempty"` // this linked device's JID (number:device@s.whatsapp.net)
	PushName   string `json:"push_name,omitempty"`
	Connected  bool   `json:"connected"`
	Linked     bool   `json:"linked"`
	Linking    bool   `json:"linking,omitempty"`
	PairCode   string `json:"pair_code,omitempty"`
	WaitingQR  bool   `json:"waiting_for_qr,omitempty"`
	QR         string `json:"qr,omitempty"`              // while waiting for a QR scan: the text to show as a QR code (renewed every ~20 s)
	PairRetry  string `json:"pair_code_after,omitempty"` // WhatsApp is limiting pairing codes until this time
	PairPaused bool   `json:"pair_paused,omitempty"`     // stopped asking for codes; run `wavelet link` to get one

	// Telegram login
	LoginURL        string `json:"login_url,omitempty"` // tg://login?token=… to show as a QR code (renewed about every 30 s)
	WaitingCode     bool   `json:"waiting_for_code,omitempty"`
	CodeSentVia     string `json:"code_sent_via,omitempty"`
	WaitingPassword bool   `json:"waiting_for_password,omitempty"` // the account has a two-step verification password
	PasswordHint    string `json:"password_hint,omitempty"`
	Error           string `json:"error,omitempty"`   // why the last login failed, or that the account was logged out
	History         string `json:"history,omitempty"` // Telegram: how far fetching older messages has got
}

// Status is the server and every account, as GET /api/status shows it.
type Status struct {
	Connected  bool            `json:"connected"` // every linked account is connected (and at least one is linked)
	Linked     bool            `json:"linked"`    // at least one account is linked
	Accounts   []AccountStatus `json:"accounts"`
	Database   string          `json:"database"`
	ReadOnly   bool            `json:"read_only"` // sending is off
	AutoChats  int             `json:"auto_download_chats"`
	Version    string          `json:"version"`
	ServerTime string          `json:"server_time"`
}

// Settings shows the configuration in effect (never the API token or database password).
type Settings struct {
	Database          string   `json:"database"`
	DeviceName        string   `json:"device_name"`
	ReadOnly          bool     `json:"read_only"` // sending is off
	AutoDownloadChats []string `json:"auto_download_chats"`
	MediaDir          string   `json:"media_dir"`
	TokenRequired     bool     `json:"api_token_required"`
	Telegram          bool     `json:"telegram"`   // TELEGRAM_API_ID and TELEGRAM_API_HASH are set
	Transcribe        string   `json:"transcribe"` // "auto", "on request" or "off"
	// Settings changed over the API (PATCH /api/settings), which replace wavelet.env's until reset.
	Changed []string `json:"changed_over_api,omitempty"`
}

// HistoryResult is what asking for older messages did. WhatsApp sends them from the phone some time later (the phone
// must be online); Telegram answers at once.
type HistoryResult struct {
	Account   string `json:"account"`
	Chat      string `json:"chat"`
	Fetched   int    `json:"fetched"`             // messages stored now
	Requested int    `json:"requested,omitempty"` // messages asked of the phone, which arrive later (WhatsApp)
}

// SettingsChange is a change to the settings that can change while Wavelet runs. What is nil is left as it is.
type SettingsChange struct {
	ReadOnly          *bool     `json:"read_only,omitempty"`
	AutoDownloadChats *[]string `json:"auto_download_chats,omitempty"`
	// The list of chats to send to, which read_only replaced: refused, so nobody believes it still limits sending.
	OldSendAllow any `json:"send_allow,omitempty"`
}
