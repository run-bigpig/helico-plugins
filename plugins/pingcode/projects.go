package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

type project struct{ ID, Name, Identifier string }

func (client apiClient) projects(ctx context.Context) ([]project, error) {
	var projects []project
	seen := map[string]bool{}
	err := eachPage(ctx, client, projectsPath, url.Values{}, func(rows []project) error {
		for _, row := range rows {
			row.Name = strings.TrimSpace(row.Name)
			if !itemKey.MatchString(row.ID) || row.Name == "" {
				return fault("request-failed", "PingCode 返回了无效的项目数据")
			}
			if !seen[row.ID] {
				projects = append(projects, row)
				seen[row.ID] = true
			}
		}
		return nil
	})
	if err != nil {
		var problem *plugin.Problem
		if errors.As(err, &problem) && problem.Code == "forbidden" {
			return nil, fault("forbidden", "请授予令牌 pcp:read:pjm:project 作用域并确认有项目查看权限")
		}
		return nil, err
	}
	if len(projects) == 0 {
		return nil, fault("invalid-settings", "此 PingCode 账号没有可同步的项目")
	}
	slices.SortFunc(projects, func(a, b project) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Identifier, b.Identifier), cmp.Compare(a.ID, b.ID))
	})
	return projects, nil
}

type inboxList struct {
	Items    []source.Issue   `json:"items"`
	Projects []source.Project `json:"projects"`
}

func (client apiClient) inboxList(ctx context.Context, items []source.Issue, savedNames string) inboxList {
	names := map[string]string{}
	if json.Unmarshal([]byte(savedNames), &names) != nil || names == nil {
		names = map[string]string{}
	}
	for _, item := range items {
		if project := item.Project; project != nil && project.Name != "" {
			names[project.ID] = project.Name
		}
	}
	if slices.ContainsFunc(client.projectIDs, func(id string) bool { return names[id] == "" }) {
		// Credentials created by older plugins store only IDs. Resolve missing labels without
		// making the work-item refresh depend on the project directory being available.
		lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		projects, _ := client.projects(lookupCtx)
		for _, project := range projects {
			names[project.ID] = project.Name
		}
	}
	result := inboxList{Items: items, Projects: make([]source.Project, 0, len(client.projectIDs))}
	for _, id := range client.projectIDs {
		result.Projects = append(result.Projects, source.Project{ID: id, Name: source.ClipText(names[id], 200)})
	}
	return result
}

func (project project) label() string {
	if project.Identifier == "" {
		return project.Name
	}
	return project.Name + " (" + project.Identifier + ")"
}

func chooseProjects(ctx context.Context, host plugin.Host, projects []project, previous string, supportsMultiSelect bool) ([]project, error) {
	if !supportsMultiSelect {
		return chooseProjectsOneAtATime(ctx, host, projects, previous)
	}
	options := make([]map[string]string, 0, len(projects))
	defaults := []string{}
	for _, project := range projects {
		options = append(options, map[string]string{"value": project.ID, "label": project.label()})
		if project.ID == previous {
			defaults = append(defaults, project.ID)
		}
	}
	form, err := json.Marshal(map[string]any{
		"kind": "multi-select", "label": "选择要同步的 PingCode 项目", "options": options,
		"defaultValues": defaults,
		"translations":  map[string]any{"en": map[string]string{"label": "Choose PingCode projects to sync"}},
	})
	if err != nil {
		return nil, err
	}
	reply, err := host.Prompt(ctx, form)
	if err != nil {
		return nil, err
	}
	var answer []string
	if json.Unmarshal(reply, &answer) != nil {
		return nil, fault("invalid-settings", "请选择项目列表中的 PingCode 项目")
	}
	if answer == nil {
		return nil, fault("login-cancelled", "已取消 PingCode 登录")
	}
	selected := make(map[string]bool, len(answer))
	for _, id := range answer {
		selected[id] = true
	}
	result := make([]project, 0, len(answer))
	for _, project := range projects {
		if selected[project.ID] {
			result = append(result, project)
		}
	}
	if len(result) == 0 || len(result) != len(answer) {
		return nil, fault("invalid-settings", "请选择项目列表中的 PingCode 项目")
	}
	return result, nil
}

func chooseProjectsOneAtATime(ctx context.Context, host plugin.Host, projects []project, previous string) ([]project, error) {
	const done = "_done"
	selected := map[string]bool{}
	byID := make(map[string]project, len(projects))
	for _, project := range projects {
		byID[project.ID] = project
		if project.ID == previous {
			selected[project.ID] = true
		}
	}
	for {
		options := make([]map[string]any, 0, len(projects)+1)
		if len(selected) > 0 {
			options = append(options, map[string]any{
				"value": done, "label": fmt.Sprintf("完成（已选 %d 个项目）", len(selected)),
				"translations": map[string]any{"en": map[string]string{"label": fmt.Sprintf("Done (%d selected)", len(selected))}},
			})
		}
		for _, project := range projects {
			label := project.label()
			if selected[project.ID] {
				label = "✓ " + label
			}
			options = append(options, map[string]any{"value": project.ID, "label": label})
		}
		form, err := json.Marshal(map[string]any{
			"kind": "select", "label": "选择要同步的 PingCode 项目", "options": options,
			"hint": "选中一个项目后点击继续，可添加或移除该项目。选好后选择完成。",
			"translations": map[string]any{"en": map[string]string{
				"label": "Choose PingCode projects to sync", "hint": "Choose a project and continue to add or remove it. Choose Done when finished.",
			}},
		})
		if err != nil {
			return nil, err
		}
		reply, err := host.Prompt(ctx, form)
		if err != nil {
			return nil, err
		}
		var answer *string
		if json.Unmarshal(reply, &answer) != nil || answer == nil {
			return nil, fault("login-cancelled", "已取消 PingCode 登录")
		}
		if *answer == done && len(selected) > 0 {
			result := make([]project, 0, len(selected))
			for _, project := range projects {
				if selected[project.ID] {
					result = append(result, project)
				}
			}
			return result, nil
		}
		if _, exists := byID[*answer]; !exists {
			return nil, fault("invalid-settings", "请选择项目列表中的 PingCode 项目")
		}
		if selected[*answer] {
			delete(selected, *answer)
		} else {
			selected[*answer] = true
		}
	}
}
