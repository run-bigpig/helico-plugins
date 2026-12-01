package plugin

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
)

type CommentImage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Comment struct {
	ID        string         `json:"id"`
	Author    string         `json:"author"`
	CreatedAt int64          `json:"createdAt"`
	UpdatedAt *int64         `json:"updatedAt"`
	URL       string         `json:"url"`
	Markdown  string         `json:"markdown"`
	Truncated bool           `json:"truncated"`
	Images    []CommentImage `json:"images,omitempty"`
}

type CommentCheckpoint struct {
	CreatedAt int64    `json:"createdAt"`
	IDs       []string `json:"ids"`
}

type CommentState struct {
	Comments   []Comment         `json:"comments"`
	Checkpoint CommentCheckpoint `json:"checkpoint"`
}

type CommentPage struct {
	CommentState
	Continuation *string `json:"continuation"`
}

type commentPosition struct {
	CreatedAt int64  `json:"createdAt"`
	ID        string `json:"id"`
}

type commentCursor struct {
	Upper CommentCheckpoint `json:"upper"`
	After commentPosition   `json:"after"`
}

func compareComments(a, b Comment) int {
	return comparePositions(commentPosition{a.CreatedAt, a.ID}, commentPosition{b.CreatedAt, b.ID})
}

func comparePositions(a, b commentPosition) int {
	if a.CreatedAt != b.CreatedAt {
		return cmp.Compare(a.CreatedAt, b.CreatedAt)
	}
	return cmp.Compare(a.ID, b.ID)
}

func orderComments(values []Comment) []Comment {
	distinct := make(map[string]Comment, len(values))
	for _, comment := range values {
		distinct[comment.ID] = comment
	}
	ordered := make([]Comment, 0, len(distinct))
	for _, comment := range distinct {
		ordered = append(ordered, comment)
	}
	slices.SortFunc(ordered, compareComments)
	return ordered
}

func latestCheckpoint(values []Comment, previous CommentCheckpoint) CommentCheckpoint {
	checkpoint := CommentCheckpoint{CreatedAt: previous.CreatedAt, IDs: []string{}}
	if len(values) != 0 {
		checkpoint.CreatedAt = max(checkpoint.CreatedAt, values[len(values)-1].CreatedAt)
	}
	if previous.CreatedAt == checkpoint.CreatedAt {
		checkpoint.IDs = append(checkpoint.IDs, previous.IDs...)
	}
	for _, comment := range values {
		if comment.CreatedAt == checkpoint.CreatedAt {
			checkpoint.IDs = append(checkpoint.IDs, comment.ID)
		}
	}
	slices.Sort(checkpoint.IDs)
	checkpoint.IDs = slices.Compact(checkpoint.IDs)
	return checkpoint
}

func LatestCommentState(values []Comment) CommentState {
	ordered := orderComments(values)
	return CommentState{Comments: ordered[max(0, len(ordered)-20):], Checkpoint: latestCheckpoint(ordered, CommentCheckpoint{})}
}

func PaginateComments(values []Comment, previous CommentCheckpoint, continuation string) (CommentPage, error) {
	if previous.CreatedAt < 0 || len(previous.IDs) > 10_000 {
		return CommentPage{}, errors.New("invalid source comment checkpoint")
	}
	ordered := orderComments(values)
	upper := latestCheckpoint(ordered, previous)
	var cursor *commentCursor
	if continuation != "" {
		if len(continuation) > 200_000 || json.Unmarshal([]byte(continuation), &cursor) != nil || cursor == nil ||
			cursor.After.ID == "" || cursor.After.CreatedAt < 0 || cursor.Upper.CreatedAt < cursor.After.CreatedAt ||
			cursor.Upper.IDs == nil || len(cursor.Upper.IDs) > 10_000 {
			return CommentPage{}, errors.New("invalid source comment continuation")
		}
		upper = cursor.Upper
	}
	previousIDs := make(map[string]bool, len(previous.IDs))
	for _, id := range previous.IDs {
		previousIDs[id] = true
	}
	upperIDs := make(map[string]bool, len(upper.IDs))
	for _, id := range upper.IDs {
		upperIDs[id] = true
	}
	page := CommentPage{CommentState: CommentState{Comments: []Comment{}, Checkpoint: upper}}
	for _, comment := range ordered {
		if comment.CreatedAt < previous.CreatedAt || comment.CreatedAt == previous.CreatedAt && previousIDs[comment.ID] ||
			comment.CreatedAt > upper.CreatedAt || comment.CreatedAt == upper.CreatedAt && !upperIDs[comment.ID] ||
			cursor != nil && comparePositions(commentPosition{comment.CreatedAt, comment.ID}, cursor.After) <= 0 {
			continue
		}
		if len(page.Comments) == 100 {
			last := page.Comments[99]
			cursor := commentCursor{Upper: upper, After: commentPosition{CreatedAt: last.CreatedAt, ID: last.ID}}
			body, err := json.Marshal(cursor)
			if err != nil {
				return CommentPage{}, err
			}
			next := string(body)
			page.Continuation = &next
			break
		}
		page.Comments = append(page.Comments, comment)
	}
	return page, nil
}
