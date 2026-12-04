package reports

import (
	"time"

	"github.com/google/uuid"
)

// Validation caps. Rune caps count runes after domain.SanitizeNUL and trimming;
// byte caps count UTF-8 bytes after domain.SanitizeNUL.
const (
	// MaxReportHTMLBytes is the 500 KiB report HTML ceiling, in UTF-8 bytes.
	MaxReportHTMLBytes = 512_000
	// MaxReportTitleRunesREST caps titles written through REST and the CLI.
	MaxReportTitleRunesREST = 120
	// MaxReportTitleRunesMCP caps titles written through MCP save_report.
	MaxReportTitleRunesMCP = 160
	// MaxReportDescriptionRunes caps the stored report description.
	MaxReportDescriptionRunes = 2_500
	// MaxMCPSummaryRunes caps the MCP save_report summary mapped into description.
	MaxMCPSummaryRunes = 2_000
	// MaxSkillRunes caps the optional skill slug stored on a report.
	MaxSkillRunes = 64
	// MaxReportsPerProject caps the reports stored per project.
	MaxReportsPerProject = 10_000
	// MaxReportBytesWorkspace caps the summed size_bytes of every report in the workspace.
	MaxReportBytesWorkspace int64 = 5_000_000_000
	// MaxTemplatesPerProject caps project-scoped templates; built-ins do not count.
	MaxTemplatesPerProject = 10
	// ShareTokenBytes is the random length of a share token (192 bits), encoded
	// as 32 base64url characters.
	ShareTokenBytes = 24
	// BuiltinExecutiveTemplateID is the built-in starter whose HTML backs MCP
	// templates saved without their own HTML.
	BuiltinExecutiveTemplateID = "00000000-0000-4000-8000-000000000001"

	// MaxTemplateNameRunesREST caps template names written through REST and the CLI.
	MaxTemplateNameRunesREST = 80
	// MaxTemplateNameRunesMCP caps template names written through MCP.
	MaxTemplateNameRunesMCP = 120
	// MaxTemplateDescriptionRunesREST caps template descriptions written through REST and the CLI.
	MaxTemplateDescriptionRunesREST = 200
	// MaxTemplateDescriptionRunesMCP caps template descriptions written through MCP.
	MaxTemplateDescriptionRunesMCP = 300
	// MaxTemplateInstructionsRunes caps template instructions.
	MaxTemplateInstructionsRunes = 10_000
	// MaxTemplateHTMLRunes caps the template starter HTML.
	MaxTemplateHTMLRunes = 65_536
)

// CreatedBy is the server-stamped author of a report or template. Callers never
// let a model supply it.
type CreatedBy string

const (
	// CreatedByUser stamps REST and CLI writes.
	CreatedByUser CreatedBy = "user"
	// CreatedByAgent stamps writes from a server-identified automated agent caller.
	CreatedByAgent CreatedBy = "agent"
	// CreatedByMCP stamps writes from external MCP clients.
	CreatedByMCP CreatedBy = "mcp"
	// CreatedBySystem marks the seeded built-in templates. It is never accepted on a write.
	CreatedBySystem CreatedBy = "system"
)

func (c CreatedBy) valid() bool {
	switch c {
	case CreatedByUser, CreatedByAgent, CreatedByMCP:
		return true
	default:
		return false
	}
}

// usesMCPCaps reports whether the author writes through MCP, which allows the
// longer title and template caps.
func (c CreatedBy) usesMCPCaps() bool {
	return c == CreatedByMCP || c == CreatedByAgent
}

// Patch distinguishes an omitted field (Set=false), an explicit clear
// (Set=true, Value=nil) and a new value (Set=true, Value!=nil).
type Patch[T any] struct {
	Set   bool
	Value *T
}

// ReportMetadata is the HTML-free view of a stored report. It never carries
// the share token, its hash or its ciphertext.
type ReportMetadata struct {
	ID          uuid.UUID  `json:"id"`
	ProjectID   uuid.UUID  `json:"project_id"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	SizeBytes   int        `json:"size_bytes"`
	Skill       *string    `json:"skill"`
	TemplateID  *uuid.UUID `json:"template_id"`
	CreatedBy   CreatedBy  `json:"created_by"`
	Shared      bool       `json:"shared"`
	SharedAt    *time.Time `json:"shared_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// ReportRecord is a full report write: metadata plus the HTML document.
// SizeBytes always equals len([]byte(HTML)).
type ReportRecord struct {
	ReportMetadata
	HTML string
}

// ReportRow is a repository read. HTML is nil unless requested, and
// ShareTokenEnc is the enc:v1: ciphertext of the active share token, if any.
type ReportRow struct {
	ReportMetadata
	HTML          *string
	ShareTokenEnc *string
}

// ReportDocument is the minimal shape served by the sandboxed /r routes.
type ReportDocument struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
	HTML      string
}

// ReportDetail is a report with its optional HTML and its decrypted active
// share token.
type ReportDetail struct {
	Report     ReportMetadata
	HTML       *string
	ShareToken *string
}

// ShareResult is the outcome of ShareReport.
type ShareResult struct {
	Report        ReportMetadata
	ShareToken    string
	AlreadyShared bool
}

// ShareURL returns the root-relative local loopback share path for the token.
func (r ShareResult) ShareURL() string {
	return "/r/share/" + r.ShareToken
}

// SaveReportInput creates a report (ReportID nil) or overwrites one in place.
// On overwrite an unset Skill or TemplateID keeps the stored value.
type SaveReportInput struct {
	ProjectID   uuid.UUID
	ReportID    *uuid.UUID
	Title       string
	Description string
	HTML        string
	Skill       Patch[string]
	TemplateID  Patch[uuid.UUID]
	CreatedBy   CreatedBy
}

// ReportTemplate is a built-in (ProjectID nil) or project-scoped report template.
type ReportTemplate struct {
	ID           uuid.UUID  `json:"id"`
	ProjectID    *uuid.UUID `json:"project_id"`
	Name         string     `json:"name"`
	Description  string     `json:"description"`
	Instructions string     `json:"instructions"`
	HTMLTemplate string     `json:"html_template"`
	CreatedBy    CreatedBy  `json:"created_by"`
	IsBuiltin    bool       `json:"is_builtin"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// SaveTemplateInput creates a project template (TemplateID nil) or overwrites
// one in place. On overwrite a nil Instructions or HTMLTemplate keeps the
// stored value.
type SaveTemplateInput struct {
	ProjectID    uuid.UUID
	TemplateID   *uuid.UUID
	Name         string
	Description  string
	Instructions *string
	HTMLTemplate *string
	CreatedBy    CreatedBy
}
