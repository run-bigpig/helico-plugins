package main

import (
	"context"
	"net/url"

	"golang.org/x/sync/errgroup"
)

const (
	workItemTypesPath  = "/pjm/workitem/workitem_types"
	workItemStatesPath = "/pjm/workitem/workitem_states"
)

type workItemState struct{ ID, Name, Type string }

func (state workItemState) open() bool {
	return state.Type == "pending" || state.Type == "in_progress"
}

func (client apiClient) eachWorkItemState(ctx context.Context, projectID, typeID string, collect func([]workItemState) error) error {
	query := url.Values{"project_id": {projectID}, "workitem_type_id": {typeID}}
	return eachPage(ctx, client, workItemStatesPath, query, collect)
}

func (client apiClient) openStateIDs(ctx context.Context, projectID, typeID, stateID string) ([]string, error) {
	typeIDs := []string{typeID}
	if typeID == "" {
		typeIDs = nil
		seen := map[string]bool{}
		err := eachPage(ctx, client, workItemTypesPath, url.Values{"project_id": {projectID}}, func(rows []named) error {
			for _, row := range rows {
				if !itemKey.MatchString(row.ID) {
					return fault("request-failed", "PingCode 返回了无效的工作项类型")
				}
				if !seen[row.ID] {
					seen[row.ID] = true
					typeIDs = append(typeIDs, row.ID)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	statesByType := make([][]string, len(typeIDs))
	group, stateContext := errgroup.WithContext(ctx)
	group.SetLimit(concurrentWorkItemPages)
	for index, typeID := range typeIDs {
		group.Go(func() error {
			return client.eachWorkItemState(stateContext, projectID, typeID, func(rows []workItemState) error {
				for _, row := range rows {
					if !row.open() || stateID != "" && row.ID != stateID {
						continue
					}
					if !itemKey.MatchString(row.ID) {
						return fault("request-failed", "PingCode 返回了无效的工作项状态")
					}
					statesByType[index] = append(statesByType[index], row.ID)
				}
				return nil
			})
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var states []string
	for _, ids := range statesByType {
		states = append(states, ids...)
	}
	return states, nil
}
