package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const fullJSON = "application/vnd.github.full+json"

var (
	githubKey     = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)
	repositoryKey = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	kindQualifier = regexp.MustCompile(`(?i)(^|\s)(is|type):(issue|pr|pull-request)(\s|$)`)
	priorityLabel = regexp.MustCompile(`(?i)^p[0-4]$|^priority(\s*[:=-]|$)`)
)

type apiClient struct {
	token, base string
	http        *http.Client
}

type githubUser struct{ Login string }

type issueRow struct {
	Number        int64
	Title         string
	HTMLURL       string `json:"html_url"`
	State         string
	StateReason   *string `json:"state_reason"`
	UpdatedAt     string  `json:"updated_at"`
	Body          string
	BodyHTML      *string `json:"body_html"`
	User          *githubUser
	Labels        []json.RawMessage
	Comments      int
	PullRequest   json.RawMessage `json:"pull_request"`
	RepositoryURL string          `json:"repository_url"`
	Repository    struct {
		FullName string `json:"full_name"`
	}
}

type commentRow struct {
	ID        json.RawMessage
	User      *githubUser
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	HTMLURL   string `json:"html_url"`
	IssueURL  string `json:"issue_url"`
	Body      string
	BodyHTML  *string `json:"body_html"`
}

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func (client apiClient) get(ctx context.Context, address, accept string, result any) error {
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.base+address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("User-Agent", "helico")
	request.Header.Set("Authorization", "Bearer "+client.token)
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fault("request-failed", "could not connect to GitHub")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return githubFailure(response)
	}
	const responseLimit = 5 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(response.Body, responseLimit+1))
	if err != nil {
		return err
	}
	if len(body) > responseLimit || response.ContentLength > responseLimit {
		return fault("response-too-large", "GitHub response exceeded 5 MiB")
	}
	if json.Unmarshal(body, result) != nil {
		return fault("request-failed", "unexpected reply from GitHub")
	}
	return nil
}

func githubFailure(response *http.Response) error {
	var failure struct{ Message string }
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	_ = json.Unmarshal(body, &failure)
	message := failure.Message
	if message == "" {
		message = fmt.Sprintf("GitHub answered %d", response.StatusCode)
	}
	code := "request-failed"
	switch response.StatusCode {
	case http.StatusUnauthorized:
		code = "auth-failed"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusNotFound:
		code = "not-found"
	case http.StatusUnprocessableEntity:
		code = "bad-query"
	}
	return fault(code, message)
}

func issuePath(key string) (string, string, error) {
	parts := githubKey.FindStringSubmatch(key)
	if parts == nil || parts[1] == "." || parts[1] == ".." || parts[2] == "." || parts[2] == ".." {
		return "", "", fault("not-found", "not a GitHub issue key: "+key)
	}
	repository := parts[1] + "/" + parts[2]
	return repository, "/repos/" + repository + "/issues/" + parts[3], nil
}

func timestamp(raw string) *int64 {
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	value := parsed.UnixMilli()
	return &value
}

func userLogin(user *githubUser) string {
	if user == nil {
		return ""
	}
	return user.Login
}

func (row issueRow) repository() string {
	if row.Repository.FullName != "" {
		return row.Repository.FullName
	}
	parsed, err := url.Parse(row.RepositoryURL)
	if err != nil {
		return ""
	}
	repository, _ := strings.CutPrefix(parsed.Path, "/repos/")
	if repositoryKey.MatchString(repository) {
		return repository
	}
	return ""
}

func (row issueRow) labels() []string {
	var result []string
	for _, raw := range row.Labels {
		var label string
		if json.Unmarshal(raw, &label) != nil {
			var object struct{ Name string }
			if json.Unmarshal(raw, &object) == nil {
				label = object.Name
			}
		}
		if label != "" {
			result = append(result, label)
		}
	}
	return result
}

func (row issueRow) summary(repository string) (source.Issue, bool) {
	if !repositoryKey.MatchString(repository) || row.Number < 1 || row.HTMLURL == "" || row.State != "open" && row.State != "closed" {
		return source.Issue{}, false
	}
	issue := source.Issue{Key: repository + "#" + strconv.FormatInt(row.Number, 10), Title: source.ClipText(row.Title, 200),
		URL: row.HTMLURL, Status: row.State, StatusCategory: "todo", Type: "Issue", UpdatedAt: timestamp(row.UpdatedAt)}
	if row.State == "closed" {
		issue.StatusCategory = "done"
	}
	if row.StateReason != nil {
		issue.Status = *row.StateReason
	}
	if row.PullRequest != nil {
		issue.Type = "Pull Request"
	}
	for _, label := range row.labels() {
		if priorityLabel.MatchString(label) {
			issue.Priority = &label
			break
		}
	}
	return issue, true
}

func updateTime(issue source.Issue) int64 {
	if issue.UpdatedAt != nil {
		return *issue.UpdatedAt
	}
	return 0
}

func (client apiClient) search(ctx context.Context, query string) ([]source.Issue, error) {
	queries := []string{query}
	if !kindQualifier.MatchString(query) {
		queries = []string{query + " is:issue", query + " is:pull-request"}
	}
	issues := []source.Issue{}
	for _, term := range queries {
		begin := len(issues)
		for page := 1; page <= 10 && len(issues)-begin < 200; page++ {
			query := url.Values{"q": {term}, "sort": {"updated"}, "order": {"desc"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
			var results struct{ Items []issueRow }
			if err := client.get(ctx, "/search/issues?"+query.Encode(), "", &results); err != nil {
				return nil, err
			}
			if results.Items == nil {
				return nil, fault("request-failed", "GitHub search did not return an issue list")
			}
			for _, row := range results.Items {
				if issue, ok := row.summary(row.repository()); ok {
					issues = append(issues, issue)
				}
			}
			if len(results.Items) < 100 {
				break
			}
		}
		issues = issues[:min(begin+200, len(issues))]
	}
	slices.SortStableFunc(issues, func(left, right source.Issue) int { return cmp.Compare(updateTime(right), updateTime(left)) })
	return issues[:min(len(issues), 200)], nil
}

func (client apiClient) commentRows(ctx context.Context, address string, page int) ([]commentRow, error) {
	query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
	var rows []commentRow
	err := client.get(ctx, address+"/comments?"+query.Encode(), fullJSON, &rows)
	return rows, err
}
