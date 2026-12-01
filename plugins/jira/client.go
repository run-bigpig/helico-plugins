package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

const (
	maxResponseBytes   = 5 * 1024 * 1024
	maxErrorBytes      = 64 * 1024
	maxAttachmentBytes = 10 * 1024 * 1024
)

var numericID = regexp.MustCompile(`^[0-9]+$`)

type apiClient struct {
	site, email, token string
	http               *http.Client
	mu                 sync.Mutex
	gateway            string
}

func (c *apiClient) request(ctx context.Context, address, accept string, authorized bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fault("request-failed", "invalid Jira request URL")
	}
	req.Header.Set("Accept", accept)
	if authorized {
		req.SetBasicAuth(c.email, c.token)
	}
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fault("request-failed", err.Error())
	}
	return response, nil
}

func responseBytes(response *http.Response, limit int64) ([]byte, error) {
	defer response.Body.Close()
	if response.ContentLength <= limit {
		body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil {
			return nil, fault("request-failed", err.Error())
		}
		if int64(len(body)) <= limit {
			return body, nil
		}
	}
	return nil, fault("response-too-large", fmt.Sprintf("Jira answered with more than %d bytes", limit))
}

func jiraFailure(response *http.Response) error {
	var detail struct{ ErrorMessages []string }
	if body, err := responseBytes(response, maxErrorBytes); err == nil {
		_ = json.Unmarshal(body, &detail)
	}
	message := strings.Join(detail.ErrorMessages, "; ")
	if message == "" {
		message = fmt.Sprintf("Jira answered %d", response.StatusCode)
	}
	switch response.StatusCode {
	case http.StatusBadRequest:
		return fault("bad-query", message)
	case http.StatusUnauthorized:
		return fault("auth-failed", message)
	case http.StatusForbidden:
		return fault("forbidden", message)
	case http.StatusNotFound:
		return fault("not-found", message)
	default:
		return fault("request-failed", message)
	}
}

func (c *apiClient) findGateway(ctx context.Context) string {
	if !strings.HasPrefix(c.site, "https://") {
		return ""
	}
	response, err := c.request(ctx, c.site+"/_edge/tenant_info", "application/json", false)
	if err != nil {
		return ""
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return ""
	}
	var tenant struct{ CloudID string }
	body, err := responseBytes(response, maxResponseBytes)
	if err != nil || json.Unmarshal(body, &tenant) != nil || tenant.CloudID == "" {
		return ""
	}
	return "https://api.atlassian.com/ex/jira/" + url.PathEscape(tenant.CloudID)
}

func (c *apiClient) send(ctx context.Context, path, accept string) (*http.Response, error) {
	c.mu.Lock()
	gateway := c.gateway
	c.mu.Unlock()
	base := c.site
	if gateway != "" {
		base = gateway
	}
	response, err := c.request(ctx, base+path, accept, true)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusUnauthorized && gateway == "" {
		gateway = c.findGateway(ctx)
		if gateway != "" {
			response.Body.Close()
			response, err = c.request(ctx, gateway+path, accept, true)
			if err != nil {
				return nil, err
			}
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, jiraFailure(response)
	}
	if gateway != "" {
		c.mu.Lock()
		c.gateway = gateway
		c.mu.Unlock()
	}
	return response, nil
}

func (c *apiClient) get(ctx context.Context, path string, result any) error {
	response, err := c.send(ctx, path, "application/json")
	if err != nil {
		return err
	}
	body, err := responseBytes(response, maxResponseBytes)
	if err != nil {
		return err
	}
	if json.Unmarshal(body, result) != nil {
		return fault("request-failed", "Jira did not answer with the expected JSON")
	}
	return nil
}

func (c *apiClient) download(ctx context.Context, id string, limit int64) ([]byte, error) {
	if !numericID.MatchString(id) {
		return nil, fault("request-failed", "not an attachment id: "+id)
	}
	response, err := c.send(ctx, "/rest/api/3/attachment/content/"+id+"?redirect=false", "*/*")
	if err != nil {
		return nil, err
	}
	return responseBytes(response, limit)
}
