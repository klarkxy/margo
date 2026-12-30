package assistant

import (
	"encoding/json"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

const (
	BlockText      = "text"
	BlockTool      = "tool"
	BlockReasoning = "reasoning"

	ToolStatusRunning        = "running"
	ToolStatusDone           = "done"
	ToolStatusError          = "error"
	ToolStatusPendingConfirm = "pending_confirm"
	ToolStatusRejected       = "rejected"

	ConfirmActionConfigAutoPost = "config_auto_post"
	ConfirmActionDeletePool     = "delete_pool"
	ConfirmActionPostDraft      = "post_draft"
	ConfirmActionDiscardDraft   = "discard_draft"
	ConfirmActionAcceptInvite   = "accept_invitation"
)

// Snapshot is the public read-only view of the single persisted conversation.
type Snapshot struct {
	Proposal   *Proposal `json:"proposal,omitempty"`
	SessionID  string    `json:"session_id"`
	Model      string    `json:"model,omitempty"`
	Running    bool      `json:"running"`
	StatusText string    `json:"status_text,omitempty"`
	Messages   []Message `json:"messages"`
	UpdatedAt  time.Time `json:"updated_at,omitempty,omitzero"`
	Error      string    `json:"error,omitempty"`
}

// Message is one user or assistant turn in the conversation timeline.
type Message struct {
	Context        *Focus    `json:"context,omitempty"`
	ID             string    `json:"id"`
	Role           string    `json:"role"`
	CreatedAt      time.Time `json:"created_at"`
	Model          string    `json:"model,omitempty"`
	ModelSelection string    `json:"model_selection,omitempty"`
	Blocks         []Block   `json:"blocks"`
	Error          string    `json:"error,omitempty"`
}

// Block is an ordered text, reasoning, or tool-call segment inside a message.
type Block struct {
	Kind        string              `json:"kind"`
	Round       int                 `json:"round,omitempty"`
	SourceModel string              `json:"source_model,omitempty"`
	Text        string              `json:"text,omitempty"`
	TextIndex   int                 `json:"text_index,omitempty"`
	HasIndex    bool                `json:"has_index,omitempty"`
	Phase       string              `json:"phase,omitempty"`
	PhaseModel  string              `json:"phase_model,omitempty"`
	PhaseProto  string              `json:"phase_protocol,omitempty"`
	Tool        *ToolBlock          `json:"tool,omitempty"`
	Reasoning   *llm.ReasoningBlock `json:"reasoning,omitempty"`
}

// ToolBlock describes one tool invocation and its structured outcome.
type ToolBlock struct {
	Index      int              `json:"index,omitempty"`
	Suggestion *QueueSuggestion `json:"suggestion,omitempty"`
	Proposed   bool             `json:"proposed,omitempty"`
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Args       json.RawMessage  `json:"args,omitempty"`
	Status     string           `json:"status"`
	Summary    string           `json:"summary,omitempty"`
	Changes    []FieldChange    `json:"changes,omitempty"`
	Output     string           `json:"output,omitempty"`
	IsError    bool             `json:"is_error,omitempty"`
	Confirm    *ConfirmInfo     `json:"confirm,omitempty"`
}

// FieldChange captures one before -> after setting mutation for UI cards.
type FieldChange struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// ConfirmInfo is the UI-safe representation of a gated high-risk action.
type ConfirmInfo struct {
	ID       string   `json:"id"`
	Action   string   `json:"action"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Details  []string `json:"details,omitempty"`
	Danger   bool     `json:"danger,omitempty"`
	Resolved string   `json:"resolved,omitempty"` // "", "approved", "rejected"
}

// StreamEvent is pushed over SSE to keep connected clients in sync.
type StreamEvent struct {
	Op         string    `json:"op"` // "snapshot", "delta", "done", "error", "cleared"
	MessageID  string    `json:"message_id,omitempty"`
	BlockIndex int       `json:"block_index,omitempty"`
	Text       string    `json:"text,omitempty"`
	Snapshot   *Snapshot `json:"snapshot,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// WatchPreview mirrors api.WatchPreview without coupling packages.
type WatchPreview struct {
	Login                string
	InventoryVersion     string
	Added                []string
	Removed              []string
	UnknownOwners        []string
	UnknownOpenPRs       int
	UnknownCountsKnown   bool
	RequiresConfirmation bool
}

// PreparedPost holds server-verified publication state until user confirmation.
type PreparedPost struct {
	DraftID        string   `json:"draft_id"`
	PR             string   `json:"pr"`
	Drop           []string `json:"drop,omitempty"`
	ExpectedLogin  string   `json:"expected_login"`
	ExpectedHead   string   `json:"expected_head"`
	ExpectedReview string   `json:"expected_review"`
	FindingsCount  int      `json:"findings_count"`
	InlineCount    int      `json:"inline_count"`
	Incomplete     bool     `json:"incomplete,omitempty"`
	BodyPreview    string   `json:"body_preview,omitempty"`
}

// PreparedDiscard holds server-verified draft discard metadata.
type PreparedDiscard struct {
	DraftID string `json:"draft_id"`
	PR      string `json:"pr"`
	Status  string `json:"status"`
}

// PreparedInvitation holds server-verified invitation acceptance metadata.
type PreparedInvitation struct {
	Repo             string `json:"repo"`
	ExpectedLogin    string `json:"expected_login"`
	InventoryVersion string `json:"inventory_version"`
}

// pendingAction stores the server-verified execution payload for a confirmation card.
type pendingAction struct {
	Desktop        bool                `json:"desktop,omitempty"`
	ID             string              `json:"id"`
	MessageID      string              `json:"message_id"`
	ToolID         string              `json:"tool_id"`
	Action         string              `json:"action"`
	Config         *store.Config       `json:"config,omitempty"`
	ConfigRevision string              `json:"config_revision,omitempty"`
	Preview        *WatchPreview       `json:"preview,omitempty"`
	Changes        []FieldChange       `json:"changes,omitempty"`
	Post           *PreparedPost       `json:"post,omitempty"`
	Discard        *PreparedDiscard    `json:"discard,omitempty"`
	Invitation     *PreparedInvitation `json:"invitation,omitempty"`
	PoolName       string              `json:"pool_name,omitempty"`
}

type persistedConversation struct {
	Version            int            `json:"version"`
	SessionID          string         `json:"session_id"`
	Model              string         `json:"model,omitempty"`
	UpdatedAt          time.Time      `json:"updated_at,omitempty,omitzero"`
	Messages           []Message      `json:"messages"`
	TrimStartMessageID string         `json:"trim_start_message_id,omitempty"`
	Pending            *pendingAction `json:"pending,omitempty"`
}
