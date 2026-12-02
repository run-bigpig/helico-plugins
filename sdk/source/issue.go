// Package source defines the work-item contract shared by Helico and its source plugins.
package source

import (
	"encoding/json"
	"net/url"
	"regexp"
)

// IssueKey matches work-item identifiers accepted by Helico.
var IssueKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/#-]{0,159}$`)

// Assignee identifies the work item's owner. An empty record means it is unassigned.
type Assignee struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type Project struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Issue describes a work item from a source plugin.
type Issue struct {
	Key               string          `json:"key"`
	Title             string          `json:"title"`
	URL               string          `json:"url"`
	Status            string          `json:"status"`
	StatusCategory    string          `json:"statusCategory"`
	Type              string          `json:"type"`
	Priority          *string         `json:"priority"`
	Project           *Project        `json:"project,omitempty"`
	Assignee          *Assignee       `json:"assignee,omitempty"`
	DueAt             *int64          `json:"dueAt,omitempty"`
	UpdatedAt         *int64          `json:"updatedAt"`
	ConversationID    *string         `json:"conversationId,omitempty"`
	AutoInvestigation json.RawMessage `json:"autoInvestigation,omitempty"`
}

// Valid reports whether the issue satisfies the source wire contract.
func (issue Issue) Valid() bool {
	switch issue.StatusCategory {
	case "todo", "doing", "done", "unknown":
	default:
		return false
	}
	return IssueKey.MatchString(issue.Key) && WebURL(issue.URL, 2000) && ClipText(issue.Title, 200) == issue.Title &&
		ClipText(issue.Status, 100) == issue.Status && ClipText(issue.Type, 100) == issue.Type &&
		(issue.Priority == nil || ClipText(*issue.Priority, 100) == *issue.Priority) &&
		(issue.Project == nil || issue.Project.ID != "" && ClipText(issue.Project.ID, 160) == issue.Project.ID &&
			ClipText(issue.Project.Name, 200) == issue.Project.Name) &&
		(issue.Assignee == nil || ClipText(issue.Assignee.ID, 160) == issue.Assignee.ID && ClipText(issue.Assignee.Name, 100) == issue.Assignee.Name)
}

// WebURL reports whether value is an HTTP(S) URL within the supplied UTF-16 limit.
func WebURL(value string, limit int) bool {
	address, err := url.Parse(value)
	return err == nil && address.Host != "" && (address.Scheme == "https" || address.Scheme == "http") && ClipText(value, limit) == value
}

// ClipText truncates text to the supplied number of UTF-16 code units.
func ClipText(value string, limit int) string {
	units := 0
	for index, character := range value {
		units++
		if character >= 0x10000 {
			units++
		}
		if units > limit {
			return value[:index]
		}
	}
	return value
}
