package configstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/storedtime"
)

const schedulerDefinitionSelectColumns = `SELECT
	s.id, s.short_id, s.project_id, s.id, s.agent_name,
	s.revision, s.enabled, s.trigger_count, s.spec_json, s.last_error,
	s.created_at, s.updated_at,
	p.name, p.short_id, p.source_path, p.source_json, p.current_revision,
	p.spec_hash, p.created_at, p.updated_at, p.removed_at, r.spec_json
	FROM project_scheduler s
	JOIN project p ON p.id = s.project_id
	JOIN project_revision r ON r.project_id = s.project_id AND r.revision = s.revision`

type schedulerDefinitionRow struct {
	scheduler    domain.ProjectSchedulerRecord
	project      domain.ProjectRecord
	revisionJSON string
}

type schedulerSummaryCounts struct {
	triggerCount int
	runCount     int
	eventCount   int
	latestRunAt  time.Time
}

func scanSchedulerDefinitionRow(scanner interface{ Scan(dest ...any) error }) (schedulerDefinitionRow, error) {
	var row schedulerDefinitionRow
	var enabled int
	var schedulerCreated, schedulerUpdated any
	var projectCreated, projectUpdated, projectRemoved any
	if err := scanner.Scan(
		&row.scheduler.ID, &row.scheduler.ShortID, &row.scheduler.ProjectID, &row.scheduler.SchedulerID,
		&row.scheduler.AgentName, &row.scheduler.Revision, &enabled, &row.scheduler.TriggerCount,
		&row.scheduler.SpecJSON, &row.scheduler.LastError, &schedulerCreated, &schedulerUpdated,
		&row.project.Name, &row.project.ShortID, &row.project.SourcePath, &row.project.SourceJSON,
		&row.project.CurrentRevision, &row.project.SpecHash, &projectCreated, &projectUpdated,
		&projectRemoved, &row.revisionJSON,
	); err != nil {
		return schedulerDefinitionRow{}, err
	}
	row.scheduler.Enabled = enabled != 0
	row.scheduler.CreatedAt = storedtime.ParseStoredTime(schedulerCreated)
	row.scheduler.UpdatedAt = storedtime.ParseStoredTime(schedulerUpdated)
	row.project.ID = row.scheduler.ProjectID
	row.project.CreatedAt = storedtime.ParseStoredTime(projectCreated)
	row.project.UpdatedAt = storedtime.ParseStoredTime(projectUpdated)
	row.project.RemovedAt = storedtime.ParseStoredTime(projectRemoved)
	return row, nil
}

func compileSchedulerDefinition(
	row schedulerDefinitionRow,
	spec *compose.NormalizedProjectSpec,
	triggers []domain.SchedulerTrigger,
	counts schedulerSummaryCounts,
) (domain.Scheduler, error) {
	for _, agent := range spec.Agents {
		if agent.Name != row.scheduler.AgentName {
			continue
		}
		if agent.Scheduler == nil {
			return domain.Scheduler{}, fmt.Errorf("scheduler revision %s/%d agent %s has no scheduler", row.scheduler.ProjectID, row.scheduler.Revision, row.scheduler.AgentName)
		}
		definition, err := projects.NewSchedulerDefinition(row.project, row.scheduler, agent, spec.Variables)
		if err != nil {
			return domain.Scheduler{}, fmt.Errorf("compile scheduler %s: %w", row.scheduler.ID, err)
		}
		definition.Summary.CreatedAt = row.scheduler.CreatedAt
		definition.Summary.UpdatedAt = row.scheduler.UpdatedAt
		definition.Summary.LastError = row.scheduler.LastError
		definition.Summary.TriggerCount = counts.triggerCount
		definition.Summary.RunCount = counts.runCount
		definition.Summary.EventCount = counts.eventCount
		definition.Summary.LatestRunAt = counts.latestRunAt
		if triggers == nil {
			triggers = []domain.SchedulerTrigger{}
		}
		definition.Triggers = triggers
		return definition, nil
	}
	return domain.Scheduler{}, fmt.Errorf("scheduler revision %s/%d missing agent %s", row.scheduler.ProjectID, row.scheduler.Revision, row.scheduler.AgentName)
}

func (s *schedulerStore) loadSchedulerDefinition(ctx context.Context, schedulerID string) (domain.Scheduler, error) {
	schedulerID = strings.TrimSpace(schedulerID)
	if schedulerID == "" {
		return domain.Scheduler{}, fmt.Errorf("scheduler id is required")
	}
	items, err := s.loadSchedulerDefinitions(ctx, schedulerID)
	if err != nil {
		return domain.Scheduler{}, err
	}
	if len(items) == 0 {
		return domain.Scheduler{}, domain.ResourceError(domain.ErrNotFound, "scheduler", schedulerID, fmt.Sprintf("scheduler %s not found", schedulerID), nil)
	}
	return items[0], nil
}

func (s *schedulerStore) loadSchedulerDefinitions(ctx context.Context, schedulerID string) ([]domain.Scheduler, error) {
	query := schedulerDefinitionSelectColumns + ` ORDER BY s.updated_at DESC, s.created_at DESC, s.id DESC`
	var args []any
	if schedulerID != "" {
		query = schedulerDefinitionSelectColumns + ` WHERE s.id = ?`
		args = []any{schedulerID}
	}
	// Kept as SQL: joins project_scheduler, project, and project_revision in one
	// consistent read (and batch-loads all schedulers without N+1); ent cannot express this join.
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query schedulers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var defRows []schedulerDefinitionRow
	for rows.Next() {
		row, err := scanSchedulerDefinitionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan scheduler definition: %w", err)
		}
		defRows = append(defRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate scheduler definitions: %w", err)
	}
	if len(defRows) == 0 {
		return []domain.Scheduler{}, nil
	}

	triggersByScheduler, err := s.listSchedulerTriggersMap(ctx, schedulerID)
	if err != nil {
		return nil, err
	}
	countsByScheduler, err := s.loadSchedulerSummaryCounts(ctx, schedulerID)
	if err != nil {
		return nil, err
	}

	type revisionKey struct {
		projectID string
		revision  int64
	}
	specCache := make(map[revisionKey]*compose.NormalizedProjectSpec, len(defRows))
	items := make([]domain.Scheduler, 0, len(defRows))
	for _, row := range defRows {
		key := revisionKey{projectID: row.scheduler.ProjectID, revision: row.scheduler.Revision}
		spec, ok := specCache[key]
		if !ok {
			spec, err = compose.ParseCanonicalJSON([]byte(row.revisionJSON))
			if err != nil {
				return nil, fmt.Errorf("decode scheduler revision %s/%d: %w", row.scheduler.ProjectID, row.scheduler.Revision, err)
			}
			specCache[key] = spec
		}
		item, err := compileSchedulerDefinition(row, spec, triggersByScheduler[row.scheduler.ID], countsByScheduler[row.scheduler.ID])
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}
