package plugin

import "encoding/json"

// Tool declares an Agent tool contributed by a task source.
type Tool struct {
	Source      string          `json:"source"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Access      string          `json:"access"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (tool Tool) FullName() string { return tool.Source + "_" + tool.Name }

// ToolScope is a project, repository or equivalent source-specific boundary.
type ToolScope struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ToolTarget describes the current external work item for a write.
type ToolTarget struct {
	ScopeID string `json:"scopeId"`
	URL     string `json:"url"`
}

// ToolRequest carries arguments separately from the target selected by the host.
// A write handler must verify ScopeID against the current external work item.
type ToolRequest struct {
	SourceRequest
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	ScopeID     string          `json:"scopeId,omitempty"`
	OperationID string          `json:"operationId,omitempty"`
}

// ToolResult reports the external result. A write with an uncertain outcome
// returns Problem with code "write-unknown".
type ToolResult struct {
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}
