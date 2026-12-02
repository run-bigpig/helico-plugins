package plugin

type SourceCredential struct {
	Kind    string            `json:"kind"`
	Payload map[string]string `json:"payload"`
}

func TokenCredential(token string) SourceCredential {
	return SourceCredential{Kind: "token", Payload: map[string]string{"token": token}}
}

type SourceRequest struct {
	Source       string            `json:"source"`
	Settings     map[string]string `json:"settings"`
	Credential   SourceCredential  `json:"credential"`
	Key          string            `json:"key"`
	ID           string            `json:"id"`
	Images       *bool             `json:"images"`
	Checkpoint   CommentCheckpoint `json:"checkpoint"`
	Continuation string            `json:"continuation"`

	// Only login requests can opt in to the multi-select prompt and its array reply.
	SupportsMultiSelect bool `json:"supportsMultiSelect,omitempty"`
	// List requests can opt in to an object with items and the configured projects.
	SupportsListProjects bool `json:"supportsListProjects,omitempty"`
}
